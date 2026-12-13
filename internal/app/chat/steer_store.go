// steer_store.go — steering 队列的共享存储实现（issue #1）：
//   - guide/queued 待投递输入：Redis ZSET（score = INCR 序号，member = JSON），
//     任意副本可入队，执行副本的 runLoop 在模型请求边界消费；
//   - force 接管信箱：SET/GETDEL——本副本无在途轮时写入，执行副本在轮边界
//     轮询消费（kernel/steer 的协作中止 ctx 信号无法跨进程，信箱补齐跨副本语义）。
//
// 语义保持 promptx/steering.Queue 口径：
//   - DrainGuides 摘走的条目登记 in-flight（宿主进程内——只有执行副本会
//     drain/commit/demote），CommitGuides 确认消费；DemoteGuidesToQueued 把
//     未确认的按**原位次**归队（score 不变 → ZADD 原位插回，先 Steer 后
//     Enqueue 的顺序在降级后保持）；
//   - 进程崩溃时 in-flight 丢失 = 与 v1 内存队列同级（不劣），队列本体已持久。
package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/oagentkit/promptx/steering"
	"github.com/redis/go-redis/v9"
)

// steerQueueTTL 队列键空闲 TTL（写操作续期）：执行副本死亡后遗留的待投递
// 输入至多存活一个 TTL，不给死会话永久占键。
const (
	steerQueueTTL    = 24 * time.Hour
	steerTakeoverTTL = 10 * time.Minute
)

func steerQueueKey(sessionID string) string    { return "ai:steer:" + sessionID }
func steerSeqKey(sessionID string) string      { return "ai:steer_seq:" + sessionID }
func steerTakeoverKey(sessionID string) string { return "ai:steer_takeover:" + sessionID }

// NewSteerStore 构造 steering 存储：有 Redis 客户端时用 Redis，否则内存
// （内存实现 = steering.go 的 steerQueues，包 promptx/steering.Queue）。
func NewSteerStore(client *redis.Client) SteerStore {
	if client != nil {
		return &redisSteerStore{rdb: client, inflight: map[string][]steerInflight{}}
	}
	return newSteerQueues()
}

// steerEntry 队列条目。Seq 进 member 保证 member 唯一（ZSET 同文本两条输入
// 不互相覆盖；score 决定 FIFO 位次），Score 复用 Seq。
type steerEntry struct {
	Seq      int64             `json:"q"`
	Text     string            `json:"t"`
	Delivery steering.Delivery `json:"d"`
}

// steerInflight 已被本进程 DrainGuides 摘走、未确认消费的条目（demote 时按
// 原 score/seq 归队）。只有执行副本 drain/commit/demote，进程内集合即可。
type steerInflight struct {
	score  float64
	member string
	entry  steerEntry
}

// redisSteerStore Redis 实现。
type redisSteerStore struct {
	rdb *redis.Client

	mu       sync.Mutex
	inflight map[string][]steerInflight // sessionID → in-flight 条目
}

func marshalSteerEntry(e steerEntry) (string, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return "", fmt.Errorf("marshal steer entry: %w", err)
	}
	return string(raw), nil
}

// parseSteerEntry 反序列化失败视为脏数据跳过（不入消费流，不中断 drain）。
func parseSteerEntry(member string) (steerEntry, bool) {
	var e steerEntry
	if err := json.Unmarshal([]byte(member), &e); err != nil {
		return steerEntry{}, false
	}
	return e, true
}

// PushGuide 投递 guide 输入（跨副本可入队）。INCR 序号定 FIFO 位次；
// 序号键与队列键都带空闲 TTL（写时续期）。
func (s *redisSteerStore) PushGuide(sessionID, text string) error {
	seq, err := s.rdb.Incr(context.Background(), steerSeqKey(sessionID)).Result()
	if err != nil {
		return fmt.Errorf("steer push %s: incr seq: %w", sessionID, err)
	}
	member, err := marshalSteerEntry(steerEntry{Seq: seq, Text: text, Delivery: steering.Guide})
	if err != nil {
		return err
	}
	if err := s.rdb.ZAdd(context.Background(), steerQueueKey(sessionID),
		redis.Z{Score: float64(seq), Member: member}).Err(); err != nil {
		return fmt.Errorf("steer push %s: zadd: %w", sessionID, err)
	}
	pipe := s.rdb.Pipeline()
	pipe.Expire(context.Background(), steerQueueKey(sessionID), steerQueueTTL)
	pipe.Expire(context.Background(), steerSeqKey(sessionID), steerQueueTTL)
	if _, err := pipe.Exec(context.Background()); err != nil {
		return fmt.Errorf("steer push %s: expire: %w", sessionID, err)
	}
	return nil
}

// DrainGuides 取走全部 guide（模型请求边界调用）；摘走的登记本进程 in-flight。
// 先 ZREM 成功再登记 in-flight：ZREM 失败时条目仍在队列（下次边界重试），不双投。
func (s *redisSteerStore) DrainGuides(sessionID string) ([]steering.Input, error) {
	zs, err := s.rdb.ZRangeWithScores(context.Background(), steerQueueKey(sessionID), 0, -1).Result()
	if err != nil {
		return nil, fmt.Errorf("steer drain %s: zrange: %w", sessionID, err)
	}
	var guides []steering.Input
	var claims []steerInflight
	var members []any
	for _, z := range zs {
		member, ok := z.Member.(string)
		if !ok {
			continue
		}
		e, ok := parseSteerEntry(member)
		if !ok || e.Delivery != steering.Guide {
			continue
		}
		guides = append(guides, steering.Input{Text: e.Text, Delivery: steering.Guide})
		claims = append(claims, steerInflight{score: z.Score, member: member, entry: e})
		members = append(members, member)
	}
	if len(members) == 0 {
		return nil, nil
	}
	if err := s.rdb.ZRem(context.Background(), steerQueueKey(sessionID), members...).Err(); err != nil {
		return nil, fmt.Errorf("steer drain %s: zrem: %w", sessionID, err)
	}
	s.mu.Lock()
	s.inflight[sessionID] = append(s.inflight[sessionID], claims...)
	s.mu.Unlock()
	return guides, nil
}

// CommitGuides 确认消费：清空本进程 in-flight 集合。
func (s *redisSteerStore) CommitGuides(sessionID string) {
	s.mu.Lock()
	delete(s.inflight, sessionID)
	s.mu.Unlock()
}

// DemoteGuides 未确认消费的 guide 降级为 queued（模型调用失败/取消时调用，
// 输入不丢）：
//  1. 本进程 in-flight 按原 score 归队（TxPipeline 原子改写，先 Steer 后
//     Enqueue 的位次在降级后保持）；
//  2. 仍在队列里的 guide 同样降级（模型执行窗口已关闭，走下一轮 queue 消费）。
func (s *redisSteerStore) DemoteGuides(sessionID string) error {
	s.mu.Lock()
	entries := s.inflight[sessionID]
	delete(s.inflight, sessionID)
	s.mu.Unlock()

	pipe, ctx := s.rdb.TxPipeline(), context.Background()
	for _, e := range entries {
		member, err := marshalSteerEntry(steerEntry{Seq: e.entry.Seq, Text: e.entry.Text, Delivery: steering.Queued})
		if err != nil {
			return err
		}
		pipe.ZRem(ctx, steerQueueKey(sessionID), e.member)
		pipe.ZAdd(ctx, steerQueueKey(sessionID), redis.Z{Score: e.score, Member: member})
	}
	zs, err := s.rdb.ZRangeWithScores(ctx, steerQueueKey(sessionID), 0, -1).Result()
	if err != nil {
		return fmt.Errorf("steer demote %s: zrange: %w", sessionID, err)
	}
	for _, z := range zs {
		member, ok := z.Member.(string)
		if !ok {
			continue
		}
		e, ok := parseSteerEntry(member)
		if !ok || e.Delivery != steering.Guide {
			continue
		}
		newMember, err := marshalSteerEntry(steerEntry{Seq: e.Seq, Text: e.Text, Delivery: steering.Queued})
		if err != nil {
			return err
		}
		pipe.ZRem(ctx, steerQueueKey(sessionID), member)
		pipe.ZAdd(ctx, steerQueueKey(sessionID), redis.Z{Score: z.Score, Member: newMember})
	}
	pipe.Expire(ctx, steerQueueKey(sessionID), steerQueueTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("steer demote %s: exec: %w", sessionID, err)
	}
	return nil
}

// DequeueQueued 取一条 queued 输入（FIFO，score 序）。队列空返回 ok=false。
func (s *redisSteerStore) DequeueQueued(sessionID string) (string, bool, error) {
	zs, err := s.rdb.ZRangeWithScores(context.Background(), steerQueueKey(sessionID), 0, -1).Result()
	if err != nil {
		return "", false, fmt.Errorf("steer dequeue %s: zrange: %w", sessionID, err)
	}
	for _, z := range zs {
		member, ok := z.Member.(string)
		if !ok {
			continue
		}
		e, ok := parseSteerEntry(member)
		if !ok || e.Delivery != steering.Queued {
			continue
		}
		if err := s.rdb.ZRem(context.Background(), steerQueueKey(sessionID), member).Err(); err != nil {
			return "", false, fmt.Errorf("steer dequeue %s: zrem: %w", sessionID, err)
		}
		return e.Text, true, nil
	}
	return "", false, nil
}

// SetTakeover 写入 force 接管新输入（跨副本可见；TTL 防死会话永久占键）。
func (s *redisSteerStore) SetTakeover(sessionID, text string) error {
	if err := s.rdb.Set(context.Background(), steerTakeoverKey(sessionID), text, steerTakeoverTTL).Err(); err != nil {
		return fmt.Errorf("steer takeover %s: set: %w", sessionID, err)
	}
	return nil
}

// TakeTakeover 原子取走接管新输入（GETDEL，消费一次即清）。
func (s *redisSteerStore) TakeTakeover(sessionID string) (string, bool, error) {
	raw, err := s.rdb.GetDel(context.Background(), steerTakeoverKey(sessionID)).Result()
	if err == redis.Nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("steer takeover %s: getdel: %w", sessionID, err)
	}
	return raw, true, nil
}

// ClearTakeover 清理接管信箱残留（轮终止注销登记成功后调用——同
// removeTurn「同轮才清」口径：没有在途轮就没有下一轮消费，留着只会跨轮泄漏）。
func (s *redisSteerStore) ClearTakeover(sessionID string) {
	_ = s.rdb.Del(context.Background(), steerTakeoverKey(sessionID)).Err()
}
