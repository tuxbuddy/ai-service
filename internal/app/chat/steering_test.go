package chat

import (
	"context"
	"testing"
)

// TestSteerGuideDoesNotAbort：guide 投递不打断在途轮（不触发 steer 中止），
// 入会话队列待下一模型请求边界消费。
func TestSteerGuideDoesNotAbort(t *testing.T) {
	svc := &Service{turns: newTurnRegistry(), steerQs: newSteerQueues()}

	// 无在途轮时 guide 也入队（下一轮消费）——返回 true（已入队）。
	ok, err := svc.Steer(context.Background(), "s1", "补充指令", false)
	if err != nil || !ok {
		t.Fatalf("guide steer: %v %v", ok, err)
	}
	// drain 消费。
	guides := svc.drainGuides("s1")
	if len(guides) != 1 || guides[0].Text != "补充指令" {
		t.Fatalf("guides: %+v", guides)
	}
	// Commit 后无剩余。
	svc.commitGuides("s1")
	if got := svc.drainGuides("s1"); len(got) != 0 {
		t.Fatalf("after commit should be empty: %+v", got)
	}
}

// TestSteerGuideDemoteOnFailure：模型调用失败时未确认 guide 归队
// （不丢输入，按原位次——steering 库内可执行语义）。
func TestSteerGuideDemoteOnFailure(t *testing.T) {
	svc := &Service{turns: newTurnRegistry(), steerQs: newSteerQueues()}
	if _, err := svc.Steer(context.Background(), "s1", "第一条", false); err != nil {
		t.Fatal(err)
	}
	// drain 后不 commit（模拟 Chat 失败）→ demote 归队。
	guides := svc.drainGuides("s1")
	if len(guides) != 1 {
		t.Fatalf("drain: %+v", guides)
	}
	svc.demoteGuides("s1")
	// 归队后经 queue 路径可取回（下一轮 DequeueQueued 消费）。
	text, ok := svc.dequeueQueued("s1")
	if !ok || text != "第一条" {
		t.Fatalf("demoted guide should be re-queueable, got %q %v", text, ok)
	}
}

// TestSteerForceKeepsTakeoverSemantics：force=true 保留 kernel/steer
// 协作中止语义（在途轮被取消，新输入由下一轮消费）。
func TestSteerForceKeepsTakeoverSemantics(t *testing.T) {
	svc := &Service{turns: newTurnRegistry(), steerQs: newSteerQueues()}
	turn := &activeTurn{cancel: func() {}, steerFn: func() {}}
	svc.turns.add("s1", turn)

	ok, err := svc.Steer(context.Background(), "s1", "改查磁盘", true)
	if err != nil || !ok {
		t.Fatalf("force steer: %v %v", ok, err)
	}
	// 强制接管走 turnRegistry（takeSteerInput），不入 steering 队列。
	if text, has := svc.turns.takeSteerInput("s1"); !has || text != "改查磁盘" {
		t.Fatalf("force input should land in turnRegistry: %q %v", text, has)
	}
	if got := svc.drainGuides("s1"); len(got) != 0 {
		t.Fatalf("force must not enter guide queue: %+v", got)
	}
}
