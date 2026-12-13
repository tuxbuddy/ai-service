// kernel.go — goagent-kernel 机制面接入：
//   - drain.SessionTurns：在途轮注册表（停机排水/会话级强杀）；
//   - deadline 会话墙钟锚点（首轮认领写锚点，续跑沿用余量，timed_out deny-by-default；
//     存储后端见 runstore.go——Redis 装配后跨副本共享，内存实现兜底单实例）；
//   - steer 运行中接管（协作中止 + 保产摘要 + 新输入入队续跑）。
//
// 判据归 kernel，本文件只做宿主接线（内核纪律：判定与处置分离）。
package chat

import (
	"context"
	"sync"
	"time"

	"github.com/oekit/concurrency/drain"
	"github.com/yi-nology/goagent-kernel/deadline"
	"github.com/yi-nology/goagent-kernel/steer"
)

// activeTurn 一个在途对话轮。cancel 为强杀（deadline 到点时 ctx 自身已带
// ErrSessionDeadline cause——WithCause 装饰）；steerFn 触发协作中止。
// 这些是**本进程的执行句柄**：跨副本可观测的「在途事实」另登记在
// TurnBackend（runstore.go），两者同生命周期增删。
type activeTurn struct {
	cancel  context.CancelFunc
	steerFn context.CancelFunc
	// stepsMu 保护 steps（runLoop 工具回合追加 / steer 保产摘要读取）。
	stepsMu sync.Mutex
	steps   []steer.DoneStep
}

// addStep 追加一个已完成工具回合（保产摘要素材）。
func (t *activeTurn) addStep(slug, summary string) {
	t.stepsMu.Lock()
	defer t.stepsMu.Unlock()
	t.steps = append(t.steps, steer.DoneStep{Slug: slug, Summary: summary, Status: "done"})
}

// Steps 快照已完成环节。
func (t *activeTurn) Steps() []steer.DoneStep {
	t.stepsMu.Lock()
	defer t.stepsMu.Unlock()
	out := make([]steer.DoneStep, len(t.steps))
	copy(out, t.steps)
	return out
}

// turnRegistry 活跃轮注册表（进程内）：实现 drain.SessionTurns。
// force 接管的新输入信箱已移至 SteerStore（steering.go/steer_store.go）——
// 跨副本接管输入也要有地方落，进程内 map 无法承载。
type turnRegistry struct {
	mu    sync.RWMutex
	turns map[string]*activeTurn
}

func newTurnRegistry() *turnRegistry {
	return &turnRegistry{turns: map[string]*activeTurn{}}
}

func (r *turnRegistry) add(sessionID string, t *activeTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turns[sessionID] = t
}

func (r *turnRegistry) remove(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.turns, sessionID)
}

// removeTurn 仅在该会话当前登记的仍是这一轮时才注销。同会话并发两轮时，
// 先完成的一轮若按 sessionID 无条件删除，会把后一轮的在途登记一并摘掉，
// 导致 steer / cancel 对在途轮失灵（共享注册表 TurnBackend.Deregister 的
// turnID 条件注销与此同口径）。
func (r *turnRegistry) removeTurn(sessionID string, t *activeTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.turns[sessionID]; ok && cur == t {
		delete(r.turns, sessionID)
	}
}

func (r *turnRegistry) get(sessionID string) (*activeTurn, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.turns[sessionID]
	return t, ok
}

// Active 在途轮数（drain.Turns）。
func (r *turnRegistry) Active() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.turns)
}

// CancelAll 强杀全部在途轮（drain 纪律：快照后逐个取消，不持锁回调）。
func (r *turnRegistry) CancelAll(cause error) {
	r.mu.Lock()
	snapshot := make([]*activeTurn, 0, len(r.turns))
	for _, t := range r.turns {
		snapshot = append(snapshot, t)
	}
	r.mu.Unlock()
	for _, t := range snapshot {
		t.cancel()
	}
}

// ActiveOf 指定会话的本副本在途轮数（无该会话返回 0）。
func (r *turnRegistry) ActiveOf(sessionID string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.turns[sessionID]; ok {
		return 1
	}
	return 0
}

// CancelOf 取消指定会话的在途轮（cause 传 ErrDeadline 口径）；
// 无在途轮必须无操作——不得广播给其他会话。
func (r *turnRegistry) CancelOf(sessionID string, cause error) {
	_ = cause
	if t, ok := r.get(sessionID); ok {
		r.remove(sessionID)
		if t.cancel != nil {
			t.cancel()
		}
	}
}

// Turns 注册表自身即 drain.Turns。
func (r *turnRegistry) Turns() drain.Turns { return r }

// deadline.ErrSessionDeadline 是会话墙钟专属 cause（kernel 单源）。
var ErrSessionDeadline = deadline.ErrSessionDeadline

// deadlineAnchors 会话墙钟锚点内存实现（AnchorBackend，runstore.go）：
// 首轮认领写锚点、续跑沿用余量、过期 deny-by-default。无 Redis 时兜底
// （单实例部署语义不变）；Redis 装配后由 redisAnchors 承担跨副本共享——
// 重启/换副本不再丢锚点。
type deadlineAnchors struct {
	mu      sync.Mutex
	anchors map[string]time.Time // sessionID → deadline_at
}

func newDeadlineAnchors() *deadlineAnchors {
	return &deadlineAnchors{anchors: map[string]time.Time{}}
}

// Remaining 返回会话余量；锚点不存在则写锚点（首轮认领）并返回全额；
// 余量耗尽返回 0（调用方按 timed_out 收敛，不进编排）。
func (a *deadlineAnchors) Remaining(sessionID string, timeout time.Duration) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.anchors[sessionID]
	if !ok {
		at = time.Now().Add(timeout)
		a.anchors[sessionID] = at
	}
	rem := time.Until(at)
	if rem < 0 {
		return 0
	}
	return rem
}

// DrainActive 停机排水：预算内等在途轮收敛，超时强杀（kernel/drain）。
// 排水只针对**本副本**的在途轮——其他副本的轮由其自身停机流程排水。
func (s *Service) DrainActive(ctx context.Context, budget time.Duration) {
	drain.DrainSession(ctx, s.turns, "", drain.DrainBudget(budget))
}
