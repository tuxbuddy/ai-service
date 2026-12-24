// journal.go — SSE 断线续传（issue #47）：逐轮事件日志（ring + 订阅扇出）
// + 进程内续传注册表。
//
// 协议：每个 SSE 事件带 id 帧（"{turnID}:{seq}"，seq 从 1 单调递增）；
// 客户端断线重连时携带 Last-Event-ID 头，服务端按 id 找到轮次日志，
// 重放缺失事件后无缝接上在途事件（找不到/已过期/跨实例 → 行为显式，
// 响应头 X-SSE-Resume: miss，回落全新一轮——不静默吞噬）。
//
// 轮执行与 HTTP 请求解耦（Stream 里 context.WithoutCancel）：SSE 写出端
// 断开不再取消生成——这正是续传的前提（否则重连时轮已死，只能重放残
// 尾）。轮的自然终点仍是模型收尾 / 会话墙钟 / 显式 Cancel / steer 接管；
// broker 泵持续排空事件通道，也顺带消除了「下游断开 → emit 永久阻塞」
// 的旧泄漏面。日志仅进程内存（单实例口径；跨实例续传需要共享存储，显
// 式 miss 回落，不做半吊子跨副本猜谜）。
package chat

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 续传日志边界：ring 容量 / 注册表轮数上限 / 终态日志保留时长。
// 溢出语义：ring 淘汰最旧事件（客户端 id 早于 ring 起点 → miss 回落）；
// 注册表淘汰最旧终态轮。event ID 带 turnID 前缀，重放定位只认进程内
// 存在的轮——实例重启/跨实例天然 miss，行为显式。
const (
	journalRingCap   = 512
	journalMaxTurns  = 128
	journalClosedTTL = 15 * time.Minute
)

// journaled 日志条目：序号 + 事件（Event.ID 已回填为 id 帧形态）。
type journaled struct {
	seq int64
	ev  Event
}

// turnJournal 单轮事件日志：broker 泵唯一写者；订阅者只读回放 + 扇出。
// 慢订阅者溢出即被摘除（客户端按 Last-Event-ID 重连重放，日志兜底不丢）。
type turnJournal struct {
	turnID    string
	sessionID string

	mu       sync.Mutex
	seq      int64       // 已分配的最大事件序号
	events   []journaled // ring：[startSeq+1 .. seq]
	startSeq int64       // events[0] 之前一个序号（ring 淘汰后 > 0）
	subs     map[int64]chan Event
	nextSub  int64
	closed   bool      // 轮终态：out 关闭，事件不再增加
	closedAt time.Time // 终态时刻（TTL 淘汰基准）
}

func newTurnJournal(turnID, sessionID string) *turnJournal {
	return &turnJournal{
		turnID:    turnID,
		sessionID: sessionID,
		subs:      map[int64]chan Event{},
	}
}

// append 记录事件并回填 id 帧（broker 泵唯一调用点；轮终态事件同样入志）。
func (j *turnJournal) append(ev Event) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seq++
	ev.ID = EventID(j.turnID, j.seq)
	if len(j.events) >= journalRingCap {
		j.events = j.events[1:]
		j.startSeq++
	}
	j.events = append(j.events, journaled{seq: j.seq, ev: ev})
	for id, ch := range j.subs {
		select {
		case ch <- ev:
		default:
			// 慢订阅者：摘除（close 让写出端退出），日志兜底重连重放。
			delete(j.subs, id)
			close(ch)
		}
	}
}

// turnSubscription 一次续传订阅：Replay 是断点之后的全部历史缺失事件
// （锁内快照，不缓冲限流——512 条 ring 全量重放也不 miss）；Live 是在途
// 扇出通道（轮终态时立即关闭——订阅者读到自然 EOF）。写出端先泵 Replay
// 再泵 Live，序号全局单调，无重复无缺口。
type turnSubscription struct {
	Replay []Event
	Live   <-chan Event
}

// subscribe 订阅 afterSeq 之后的事件。
// 第二返回值表示能否完整满足：轮不在 / 请求重放起点早于 ring 最早保留
// 事件（必有缺口）→ false。
func (j *turnJournal) subscribe(afterSeq int64) (*turnSubscription, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if afterSeq < j.startSeq {
		return nil, false
	}
	sub := &turnSubscription{}
	if j.closed {
		// 终态轮：重放到尾即 EOF（Live 关闭），没有在途流可接。
		for _, e := range j.events {
			if e.seq > afterSeq {
				sub.Replay = append(sub.Replay, e.ev)
			}
		}
		live := make(chan Event)
		close(live)
		sub.Live = live
		return sub, true
	}
	live := make(chan Event, journalSubBuffer)
	j.nextSub++
	j.subs[j.nextSub] = live
	sub.Live = live
	for _, e := range j.events {
		if e.seq > afterSeq {
			sub.Replay = append(sub.Replay, e.ev)
		}
	}
	return sub, true
}

// close 标记轮终态并关闭全部订阅通道（已缓冲事件仍可读完）。
func (j *turnJournal) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	j.closed = true
	j.closedAt = time.Now()
	for id, ch := range j.subs {
		delete(j.subs, id)
		close(ch)
	}
}

// journalSubBuffer 单订阅者缓冲：与 Stream 事件通道同量级。
const journalSubBuffer = 128

// EventID 拼事件 id 帧："{turnID}:{seq}"。
func EventID(turnID string, seq int64) string {
	return fmt.Sprintf("%s:%d", turnID, seq)
}

// ParseEventID 解析事件 id：最后一个 ':' 之后是序号。
// turnID 形如 turn_<uuid>（不含 ':'），解析无歧义。
func ParseEventID(id string) (string, int64, bool) {
	i := strings.LastIndexByte(id, ':')
	if i <= 0 || i == len(id)-1 {
		return "", 0, false
	}
	seq, err := strconv.ParseInt(id[i+1:], 10, 64)
	if err != nil || seq <= 0 {
		return "", 0, false
	}
	return id[:i], seq, true
}

// turnJournalRegistry 进程内续传注册表：创建时惰性清扫过期终态轮。
type turnJournalRegistry struct {
	mu   sync.Mutex
	byID map[string]*turnJournal
}

func newTurnJournalRegistry() *turnJournalRegistry {
	return &turnJournalRegistry{byID: map[string]*turnJournal{}}
}

// create 登记新轮日志；顺带清扫过期终态轮与超量旧轮（终态优先淘汰）。
func (r *turnJournalRegistry) create(turnID, sessionID string) *turnJournal {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	// 清扫：终态超 TTL 淘汰。
	for id, j := range r.byID {
		j.mu.Lock()
		expired := j.closed && now.Sub(j.closedAt) > journalClosedTTL
		j.mu.Unlock()
		if expired {
			delete(r.byID, id)
		}
	}
	// 超量：按终态时刻从旧到新淘汰终态轮；在途轮不动。
	for len(r.byID) >= journalMaxTurns {
		var oldestID string
		var oldest time.Time
		for id, j := range r.byID {
			j.mu.Lock()
			closed, at := j.closed, j.closedAt
			j.mu.Unlock()
			if !closed {
				continue
			}
			if oldestID == "" || at.Before(oldest) {
				oldestID, oldest = id, at
			}
		}
		if oldestID == "" {
			break // 全是在途轮：不再挤占（上限被活跃轮数自然约束）。
		}
		delete(r.byID, oldestID)
	}
	j := newTurnJournal(turnID, sessionID)
	r.byID[turnID] = j
	return j
}

// lookup 按 turnID 取轮日志。
func (r *turnJournalRegistry) lookup(turnID string) (*turnJournal, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.byID[turnID]
	return j, ok
}
