package chat

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oekit/concurrency/drain"
	"github.com/yi-nology/goagent-kernel/deadline"
	"github.com/yi-nology/goagent-kernel/steer"
)

// TestTurnRegistryDrain：注册表实现 drain.SessionTurns 的计数/批量取消/会话级寻址。
func TestTurnRegistryDrain(t *testing.T) {
	r := newTurnRegistry()
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	t1 := &activeTurn{cancel: cancel1}
	t2 := &activeTurn{cancel: cancel2}
	r.add("s1", t1)
	r.add("s2", t2)

	if r.Active() != 2 || r.ActiveOf("s1") != 1 || r.ActiveOf("nope") != 0 {
		t.Fatalf("active counts wrong: %d %d %d", r.Active(), r.ActiveOf("s1"), r.ActiveOf("nope"))
	}

	// 会话级取消不广播。
	r.CancelOf("s1", nil)
	<-ctx1.Done()
	select {
	case <-ctx2.Done():
		t.Fatal("CancelOf must not cancel other sessions")
	default:
	}

	// 全量排水。
	var reg drain.SessionTurns = r
	var turns drain.Turns = reg
	if turns.Active() != 1 {
		t.Fatalf("active after cancel: %d", turns.Active())
	}
	turns.CancelAll(context.Canceled)
	<-ctx2.Done()
	r.remove("s1")
	r.remove("s2")
}

// TestRemoveTurnKeepsConcurrentTurn：同会话并发两轮时，先完成的一轮注销
// 不得把后一轮的在途登记摘掉（否则 steer / cancel 对在途轮失灵）。
func TestRemoveTurnKeepsConcurrentTurn(t *testing.T) {
	r := newTurnRegistry()
	first := &activeTurn{cancel: func() {}}
	second := &activeTurn{cancel: func() {}}
	r.add("s1", first)
	r.add("s1", second)
	r.removeTurn("s1", first)
	if r.ActiveOf("s1") != 1 {
		t.Fatalf("second turn must stay registered, got %d", r.ActiveOf("s1"))
	}
	r.removeTurn("s1", second)
	if r.ActiveOf("s1") != 0 {
		t.Fatalf("turn must be unregistered after its own removal, got %d", r.ActiveOf("s1"))
	}
}

// TestSessionDeadlineAnchors：首轮认领写锚点、续跑沿用余量、过期 deny-by-default。
func TestSessionDeadlineAnchors(t *testing.T) {
	a := newDeadlineAnchors()
	rem1 := a.Remaining("s", 50*time.Millisecond)
	if rem1 <= 0 || rem1 > 50*time.Millisecond {
		t.Fatalf("first claim should get full budget, got %v", rem1)
	}
	time.Sleep(60 * time.Millisecond)
	if rem := a.Remaining("s", 50*time.Millisecond); rem != 0 {
		t.Fatalf("expired anchor should report 0, got %v", rem)
	}
	// 锚点只写一次：新超时值不重置。
	a2 := newDeadlineAnchors()
	_ = a2.Remaining("s", time.Hour)
	rem := a2.Remaining("s", time.Millisecond)
	if rem <= time.Hour-time.Minute {
		t.Fatalf("second call must reuse anchor (not reset), got %v", rem)
	}
}

// TestDeadlineCauseRouting：WithCause 装饰的 ctx 到点后 Cause=ErrSessionDeadline，
// 与普通 cancel（停机/用户取消）可区分——五路收尾路由的判定前提。
func TestDeadlineCauseRouting(t *testing.T) {
	ctx, cancel := deadline.WithCause(context.Background(), 30*time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("deadline ctx should expire")
	}
	if !errors.Is(context.Cause(ctx), ErrSessionDeadline) {
		t.Fatalf("cause should be ErrSessionDeadline, got %v", context.Cause(ctx))
	}
	plain, plainCancel := context.WithCancel(context.Background())
	plainCancel()
	if errors.Is(context.Cause(plain), ErrSessionDeadline) {
		t.Fatal("plain cancel must not be classified as session deadline")
	}
}

// TestSteerTakeover：Steer 对在途轮注入新输入 → 协作中止 → 新输入入队待下一轮。
func TestSteerTakeover(t *testing.T) {
	svc := &Service{turns: newTurnRegistry(), steers: newSteerQueues()}
	ctx, cancel := steer.Signal(context.Background())
	turn := &activeTurn{cancel: func() {}, steerFn: cancel}
	svc.turns.add("sess-1", turn)
	turn.addStep("tool-1", "查询了主机列表")

	ok, err := svc.Steer(context.Background(), "sess-1", "改查磁盘", true)
	if err != nil || !ok {
		t.Fatalf("steer: %v %v", ok, err)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("steer should cancel the turn ctx")
	}
	if !steer.IsSteered(ctx) {
		t.Fatal("cause should classify as steered")
	}
	input, ok := svc.takeSteerInput("sess-1")
	if !ok || input != "改查磁盘" {
		t.Fatalf("steer input: %q %v", input, ok)
	}
	steps := steerSteps(turn)
	if len(steps) != 1 || steps[0].Slug != "tool-1" {
		t.Fatalf("steps: %+v", steps)
	}
	summary := steer.BuildSummary(steps, steer.Caps{})
	if summary == "" {
		t.Fatal("保产摘要不应为空")
	}
	// 无在途轮：Steer 返回 false。
	if ok, _ := svc.Steer(context.Background(), "sess-2", "x", true); ok {
		t.Fatal("steer on unknown session should return false")
	}
}
