// steering.go — 运行中转向（promptx/steering 队列原语 + kernel/steer 接管）。
//
// 两种投递语义（对标 ZCode steering.ts pendingInputs）：
//   - guide（缺省）：下一个模型请求边界前注入——**不打断当前工具执行**
//     （用户补充指令时工具继续跑完，指令在下一轮可见）；
//   - force（POST /chat/steer force=true）：协作中止当前轮（kernel/steer
//     语义，保产摘要 + 新输入续跑）——与 /chat/cancel 的区别是接管不落失败。
//
// guide 不丢（steering 库内可执行）：模型执行窗口关闭时 DrainGuides 摘走的
// 条目登记 in-flight，CommitGuides 确认消费；DemoteGuidesToQueued 把未确认的
// 按原位次归队（先 Steer 后 Enqueue 的顺序在降级后保持）。
//
// 队列与接管信箱均落 SteerStore 后端：无 Redis 时本文件内存实现（单实例
// = v1 口径）；Redis 装配后任意副本可入队，由执行副本的 runLoop 消费
// （Redis 实现见 steer_store.go，issue #1）。
package chat

import (
	"context"
	"sync"

	"github.com/oagentkit/promptx/steering"
	"github.com/oekit/logx"
)

// SteerStore 转向队列 + force 接管信箱存储后端。
type SteerStore interface {
	// PushGuide 投递 guide 输入（下一模型请求边界注入）。
	PushGuide(sessionID, text string) error
	// DrainGuides 取走全部 guide（模型请求边界）；in-flight 由宿主进程登记。
	DrainGuides(sessionID string) ([]steering.Input, error)
	// CommitGuides 确认最近一次 drain 的 guide 已全部消费。
	CommitGuides(sessionID string)
	// DemoteGuides 未确认的 guide 降级归队（不丢输入，原位次保持）。
	DemoteGuides(sessionID string) error
	// DequeueQueued 取一条 queued 输入（FIFO；turn 结束后投递的下一轮输入）。
	DequeueQueued(sessionID string) (string, bool, error)
	// SetTakeover / TakeTakeover / ClearTakeover force 接管新输入信箱
	//（写入方任意副本，消费方=执行副本 runLoop，一次取走即清）。
	SetTakeover(sessionID, text string) error
	TakeTakeover(sessionID string) (string, bool, error)
	ClearTakeover(sessionID string)
}

// steerQueues per-session 转向队列内存实现（多会话并发各一条；包
// promptx/steering.Queue，guide in-flight 语义库内可执行）。takeovers 为
// force 接管信箱（与队列同锁互斥——Steer 来自 HTTP handler goroutine，
// 与 runLoop 的消费方并发）。
type steerQueues struct {
	mu        sync.Mutex
	qs        map[string]*steering.Queue
	takeovers map[string]string // sessionID → 接管新输入（steer 事件后由下一轮消费）
}

func newSteerQueues() *steerQueues {
	return &steerQueues{qs: map[string]*steering.Queue{}, takeovers: map[string]string{}}
}

// get 懒创建会话队列。
func (sq *steerQueues) get(sessionID string) *steering.Queue {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	q, ok := sq.qs[sessionID]
	if !ok {
		q = &steering.Queue{}
		sq.qs[sessionID] = q
	}
	return q
}

func (sq *steerQueues) PushGuide(sessionID, text string) error {
	sq.get(sessionID).Steer(text)
	return nil
}

func (sq *steerQueues) DrainGuides(sessionID string) ([]steering.Input, error) {
	return sq.get(sessionID).DrainGuides(), nil
}

func (sq *steerQueues) CommitGuides(sessionID string) {
	sq.get(sessionID).CommitGuides()
}

func (sq *steerQueues) DemoteGuides(sessionID string) error {
	sq.get(sessionID).DemoteGuidesToQueued()
	return nil
}

func (sq *steerQueues) DequeueQueued(sessionID string) (string, bool, error) {
	in, ok := sq.get(sessionID).DequeueQueued()
	if !ok {
		return "", false, nil
	}
	return in.Text, true, nil
}

func (sq *steerQueues) SetTakeover(sessionID, text string) error {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	sq.takeovers[sessionID] = text
	return nil
}

func (sq *steerQueues) TakeTakeover(sessionID string) (string, bool, error) {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	input, ok := sq.takeovers[sessionID]
	if ok {
		delete(sq.takeovers, sessionID)
	}
	return input, ok, nil
}

func (sq *steerQueues) ClearTakeover(sessionID string) {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	delete(sq.takeovers, sessionID)
}

// Steer 运行中转向：force=true 协作中止当前轮（kernel/steer 接管语义，
// 新输入由下一轮消费）；缺省 guide——下一模型请求边界注入，不打断工具执行。
// 返回 (是否找到在途轮/已入队, err)。
//
// 跨副本：force 时本副本无在途轮则查共享注册表（TurnBackend），其他副本
// 正在执行则写接管信箱——执行副本在轮边界轮询消费，协作接管不落失败。
func (s *Service) Steer(ctx context.Context, sessionID, input string, force bool) (bool, error) {
	if input == "" {
		return false, nil
	}
	if force {
		if t, ok := s.turns.get(sessionID); ok {
			_ = s.steers.SetTakeover(sessionID, input)
			if t.steerFn != nil {
				t.steerFn()
			}
			return true, nil
		}
		// 本副本无在途轮：跨副本接管（共享注册表可观测执行副本）。
		if s.turnStore != nil {
			if rec, err := s.turnStore.Get(sessionID); err == nil && rec != nil {
				_ = s.steers.SetTakeover(sessionID, input)
				return true, nil
			}
		}
		return false, nil
	}
	// guide：入会话队列（共享存储时任意副本可入队），runLoop 在下一次
	// 模型请求边界消费。
	if err := s.steers.PushGuide(sessionID, input); err != nil {
		return false, err
	}
	return true, nil
}

// drainGuides 模型请求边界：取走全部 guide（in-flight 登记在后端进程内）。
// 读失败按无 guide 处理（条目仍在队列，下一边界重试——不丢输入）。
func (s *Service) drainGuides(sessionID string) []steering.Input {
	guides, err := s.steers.DrainGuides(sessionID)
	if err != nil {
		logx.Default().Warn("drain guides failed, retry next boundary",
			"session_id", sessionID, logx.ErrKey, err)
		return nil
	}
	return guides
}

// commitGuides 模型调用成功后确认消费 guide。
func (s *Service) commitGuides(sessionID string) {
	s.steers.CommitGuides(sessionID)
}

// demoteGuides 模型调用失败/取消：未确认的 guide 按原位次归队（不丢输入）。
func (s *Service) demoteGuides(sessionID string) {
	_ = s.steers.DemoteGuides(sessionID)
}

// dequeueQueued 会话空闲时取 queue 输入（本 turn 结束后投递的下一轮输入）。
func (s *Service) dequeueQueued(sessionID string) (string, bool) {
	in, ok, err := s.steers.DequeueQueued(sessionID)
	if err != nil {
		logx.Default().Warn("dequeue queued input failed",
			"session_id", sessionID, logx.ErrKey, err)
		return "", false
	}
	return in, ok
}

// takeSteerInput 取走（并清除）该会话的接管新输入（本副本写入或跨副本
// 经共享信箱投递——单一消费口）。
func (s *Service) takeSteerInput(sessionID string) (string, bool) {
	in, ok, err := s.steers.TakeTakeover(sessionID)
	if err != nil {
		logx.Default().Warn("take steer input failed",
			"session_id", sessionID, logx.ErrKey, err)
		return "", false
	}
	return in, ok
}
