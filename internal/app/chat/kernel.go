// kernel.go — goagent-kernel 机制面接入：
//   - drain.SessionTurns：在途轮注册表（停机排水/会话级强杀）；
//   - deadline 会话墙钟锚点（首轮认领写锚点，续跑沿用余量，timed_out deny-by-default）；
//   - steer 运行中接管（协作中止 + 保产摘要 + 新输入入队续跑）。
//
// 判据归 kernel，本文件只做宿主接线（内核纪律：判定与处置分离）。
package chat

import (
	"context"
	"sync"
	"time"

	"github.com/yi-nology/goagent-kernel/deadline"
	"github.com/yi-nology/goagent-kernel/drain"
	"github.com/yi-nology/goagent-kernel/steer"
)

// activeTurn 一个在途对话轮。cancel 为强杀（deadline 到点时 ctx 自身已带
// ErrSessionDeadline cause——WithCause 装饰）；steerFn 触发协作中止。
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

// turnRegistry 活跃轮注册表：实现 drain.SessionTurns。
type turnRegistry struct {
	mu     sync.RWMutex
	turns  map[string]*activeTurn
	steers map[string]string // sessionID → 接管新输入（steer 事件后由下一轮消费）
}

func newTurnRegistry() *turnRegistry {
	return &turnRegistry{
		turns:  map[string]*activeTurn{},
		steers: map[string]string{},
	}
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
// 导致 steer / cancel 对在途轮失灵。轮终止即清该会话的 steer 残留——
// 没有在途轮就没有「下一轮消费」，留着只会跨轮泄漏。
func (r *turnRegistry) removeTurn(sessionID string, t *activeTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.turns[sessionID]; ok && cur == t {
		delete(r.turns, sessionID)
		delete(r.steers, sessionID)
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

// ActiveOf 指定会话的在途轮数（无该会话返回 0）。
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

// takeSteerInput 取出（并清除）该会话的接管新输入。
func (r *turnRegistry) takeSteerInput(sessionID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	input, ok := r.steers[sessionID]
	if ok {
		delete(r.steers, sessionID)
	}
	return input, ok
}

// setSteer 入队接管新输入（与 takeSteerInput/removeTurn 同锁互斥——
// Steer 来自 HTTP handler goroutine，与 runLoop 的消费方并发）。
func (r *turnRegistry) setSteer(sessionID, input string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steers[sessionID] = input
}

// Turns 注册表自身即 drain.Turns。
func (r *turnRegistry) Turns() drain.Turns { return r }

// deadline.ErrSessionDeadline 是会话墙钟专属 cause（kernel 单源）。
var ErrSessionDeadline = deadline.ErrSessionDeadline

// DeadlineAnchor 会话墙钟锚点（deadline 语义：首轮认领写锚点、续跑沿用余量、
// 过期锚点 deny-by-default）。单进程内存态——重启即重置（v1 口径，见 README）。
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

// Steer 运行中接管：对在途轮注入新输入——协作中止（steer cause），
// 新输入入队由下一轮 /chat 消费（kernel steer 语义：接管不落失败终态）。
// 无在途轮返回 false。
func (s *Service) Steer(ctx context.Context, sessionID, input string) (bool, error) {
	t, ok := s.turns.get(sessionID)
	if !ok {
		return false, nil
	}
	s.turns.setSteer(sessionID, input)
	if t.steerFn != nil {
		t.steerFn()
	}
	return true, nil
}

// DrainActive 停机排水：预算内等在途轮收敛，超时强杀（kernel/drain）。
func (s *Service) DrainActive(ctx context.Context, budget time.Duration) {
	drain.DrainSession(ctx, s.turns, "", drain.DrainBudget(budget))
}
