// steering.go — 运行中转向的细粒度投递（promptx/steering 队列原语）。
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
package chat

import (
	"context"
	"sync"

	"github.com/oagentkit/promptx/steering"
)

// steerQueues per-session 转向队列（多会话并发各一条）。
type steerQueues struct {
	mu sync.Mutex
	qs map[string]*steering.Queue
}

func newSteerQueues() *steerQueues {
	return &steerQueues{qs: map[string]*steering.Queue{}}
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

// drop 会话删除时清理队列。
func (sq *steerQueues) drop(sessionID string) {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	delete(sq.qs, sessionID)
}

// Steer 运行中转向：force=true 协作中止当前轮（kernel/steer 接管语义，
// 新输入由下一轮消费）；缺省 guide——下一模型请求边界注入，不打断工具执行。
// 返回 (是否找到在途轮/已入队, err)。
func (s *Service) Steer(ctx context.Context, sessionID, input string, force bool) (bool, error) {
	if input == "" {
		return false, nil
	}
	if force {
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
	// guide：入会话队列，runLoop 在下一次模型请求边界消费。
	s.steerQs.get(sessionID).Steer(input)
	return true, nil
}

// drainGuides 模型请求边界：取走全部 guide（in-flight 登记在 steering 库内）。
func (s *Service) drainGuides(sessionID string) []steering.Input {
	return s.steerQs.get(sessionID).DrainGuides()
}

// commitGuides 模型调用成功后确认消费 guide。
func (s *Service) commitGuides(sessionID string) {
	s.steerQs.get(sessionID).CommitGuides()
}

// demoteGuides 模型调用失败/取消：未确认的 guide 按原位次归队（不丢输入）。
func (s *Service) demoteGuides(sessionID string) {
	s.steerQs.get(sessionID).DemoteGuidesToQueued()
}

// dequeueQueued 会话空闲时取 queue 输入（本 turn 结束后投递的下一轮输入）。
func (s *Service) dequeueQueued(sessionID string) (string, bool) {
	in, ok := s.steerQs.get(sessionID).DequeueQueued()
	if !ok {
		return "", false
	}
	return in.Text, true
}
