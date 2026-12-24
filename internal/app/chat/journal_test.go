// journal_test.go — SSE 断线续传（issue #47）：事件 id、重放不重复、
// 终态后重放、ring 淘汰、慢订阅者摘除、注册表清扫，以及 service 级
// 「断开不停轮 + 重连续传 + 不重复起轮」回归。
package chat

import (
	"strings"
	"testing"
	"time"
)

// TestParseEventID id 帧解析：合法形态与垃圾输入。
func TestParseEventID(t *testing.T) {
	if id, seq, ok := ParseEventID("turn_abc-1:42"); !ok || id != "turn_abc-1" || seq != 42 {
		t.Fatalf("ParseEventID=%q %d %v", id, seq, ok)
	}
	for _, bad := range []string{"", "turn_x", ":5", "turn_x:", "turn_x:abc", "turn_x:0", "turn_x:-1"} {
		if _, _, ok := ParseEventID(bad); ok {
			t.Fatalf("非法 id %q 不应解析成功", bad)
		}
	}
	// 多冒号：LastIndex 取末段（当前 turnID 无冒号；此语义留作前向容错）。
	if id, seq, ok := ParseEventID("a:b:3"); !ok || id != "a:b" || seq != 3 {
		t.Fatalf("多冒号应按 LastIndex 解析: %q %d %v", id, seq, ok)
	}
}

// TestTurnJournalAppendSubscribeReplay 追加回填 id、按序号重放不重复、
// 终态后重放到尾自然关闭。
func TestTurnJournalAppendSubscribeReplay(t *testing.T) {
	j := newTurnJournal("turn_j1", "sess-1")
	var ids []string
	for i := 0; i < 3; i++ {
		j.append(Event{Type: EventText, Data: map[string]any{"i": i}})
	}
	j.mu.Lock()
	for _, e := range j.events {
		ids = append(ids, e.ev.ID)
	}
	j.mu.Unlock()
	wantIDs := []string{"turn_j1:1", "turn_j1:2", "turn_j1:3"}
	for i := range wantIDs {
		if ids[i] != wantIDs[i] {
			t.Fatalf("ids=%v want %v", ids, wantIDs)
		}
	}

	// 终态后订阅 after=1：重放 2、3，Live 立即关闭（无在途流可接）。
	j.close()
	sub, ok := j.subscribe(1)
	if !ok {
		t.Fatal("subscribe(1) 应成功")
	}
	got := []string{}
	for _, ev := range sub.Replay {
		got = append(got, ev.ID)
	}
	if len(got) != 2 || got[0] != "turn_j1:2" || got[1] != "turn_j1:3" {
		t.Fatalf("replay=%v want [turn_j1:2 turn_j1:3]", got)
	}
	for range sub.Live {
		t.Fatal("终态轮 Live 不应有事件")
	}

	// 终态后订阅 after=3：无可重放事件。
	sub, ok = j.subscribe(3)
	if !ok {
		t.Fatal("终态后 subscribe(3) 应成功（空流）")
	}
	if len(sub.Replay) != 0 {
		t.Fatalf("after=3 不应重放: %+v", sub.Replay)
	}

	// 终态后订阅 after=0：全量重放。
	sub, ok = j.subscribe(0)
	if !ok {
		t.Fatal("终态后 subscribe(0) 应成功")
	}
	if len(sub.Replay) != 3 {
		t.Fatalf("全量重放 %d 条 want 3", len(sub.Replay))
	}
	for _, ev := range sub.Replay {
		if ev.ID == "" {
			t.Fatalf("重放事件缺 id: %+v", ev)
		}
	}
}

// TestTurnJournalRingEvictionAndGap ring 淘汰最旧事件；请求被淘汰段 → 明确 miss。
func TestTurnJournalRingEvictionAndGap(t *testing.T) {
	j := newTurnJournal("turn_ring", "sess")
	for i := 0; i < journalRingCap+2; i++ {
		j.append(Event{Type: EventText})
	}
	j.close()
	// ring 只留最后 journalRingCap 条（seq 3..514）。
	if _, ok := j.subscribe(1); ok {
		t.Fatal("请求早于 ring 起点（seq1）应 miss（有缺口）")
	}
	sub, ok := j.subscribe(2)
	if !ok {
		t.Fatal("subscribe(2) 应重放 ring 覆盖段")
	}
	if len(sub.Replay) != journalRingCap {
		t.Fatalf("重放 %d 条 want %d", len(sub.Replay), journalRingCap)
	}
	for _, ev := range sub.Replay {
		_, seq, _ := ParseEventID(ev.ID)
		if seq <= 2 {
			t.Fatalf("重放了已淘汰事件: %s", ev.ID)
		}
	}
}

// TestTurnJournalSlowSubscriberDropped 慢订阅者（不消费）被摘除，写者不阻塞。
func TestTurnJournalSlowSubscriberDropped(t *testing.T) {
	j := newTurnJournal("turn_slow", "sess")
	sub, ok := j.subscribe(0)
	if !ok || len(sub.Replay) != 0 {
		t.Fatalf("subscribe 应成功且无重放: %+v %v", sub, ok)
	}
	ch := sub.Live
	// 超过缓冲量追加且订阅者不读 → 订阅者被摘除、append 不阻塞。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < journalSubBuffer+10; i++ {
			j.append(Event{Type: EventText})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("append 被慢订阅者阻塞")
	}
	// 摘除后通道关闭。
	for range ch {
	}
	if _, open := <-ch; open {
		t.Fatal("被摘除订阅者的通道应已关闭")
	}
}

// TestTurnJournalRegistry 扫描过期/超量淘汰与 lookup。
func TestTurnJournalRegistry(t *testing.T) {
	r := newTurnJournalRegistry()
	j1 := r.create("turn_a", "s1")
	if _, ok := r.lookup("turn_a"); !ok {
		t.Fatal("create 后应可 lookup")
	}
	j1.close()
	// TTL 淘汰：把终态时刻拨到过去。
	j1.mu.Lock()
	j1.closedAt = time.Now().Add(-2 * journalClosedTTL)
	j1.mu.Unlock()
	r.create("turn_b", "s2")
	if _, ok := r.lookup("turn_a"); ok {
		t.Fatal("过期终态轮应被清扫")
	}
	if _, ok := r.lookup("turn_b"); !ok {
		t.Fatal("新轮不应被误清")
	}
}

// TestStreamEventIDsFreshTurn 逐事件 id 帧单调且形如 turn_x:N；终态事件在册。
func TestStreamEventIDsFreshTurn(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"你"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"好"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}` + "\n\n",
		"data: [DONE]\n\n",
	})
	out, _, err := svc.Stream(t.Context(), &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "测试"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var lastID string
	n := 0
	sawDone := false
	for ev := range out {
		n++
		if ev.ID == "" {
			t.Fatalf("事件 %q 缺 id 帧", ev.Type)
		}
		turnID, seq, ok := ParseEventID(ev.ID)
		if !ok || !strings.HasPrefix(turnID, "turn_") {
			t.Fatalf("事件 id 非法: %q", ev.ID)
		}
		if seq != int64(n) {
			t.Fatalf("序号不单调: %q（第 %d 个事件）", ev.ID, n)
		}
		lastID = ev.ID
		if ev.Type == EventDone {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatal("缺 done 终态事件")
	}
	if lastID == "" {
		t.Fatal("无事件")
	}

	// 终态后按最后一个 id 续传：无重放、Live 立即关闭。
	replay, live, _, ok := svc.ResumeTurn(lastID)
	if !ok {
		t.Fatal("终态轮按最后 id 续传应成功")
	}
	if len(replay) != 0 {
		t.Fatalf("按最后 id 续传不应有重放: %+v", replay)
	}
	for ev := range live {
		t.Fatalf("按最后 id 续传不应有在途事件: %+v", ev)
	}
	// 按第一个事件 id 续传：重放其余全部（含 done），不重复起轮。
	replay, live, _, ok = svc.ResumeTurn(EventID(mustTurnID(t, lastID), 1))
	if !ok {
		t.Fatal("按 seq1 续传应成功")
	}
	replayDone := false
	for _, ev := range replay {
		if ev.Type == EventDone {
			replayDone = true
		}
	}
	if !replayDone || len(replay) < 2 {
		t.Fatalf("重放不完整: n=%d done=%v", len(replay), replayDone)
	}
	for ev := range live {
		t.Fatalf("终态轮续传不应有在途事件: %+v", ev)
	}
	// 未知轮/垃圾 id → 显式 miss。
	if _, _, _, ok := svc.ResumeTurn("turn_nope:1"); ok {
		t.Fatal("未知轮应 miss")
	}
	if _, _, _, ok := svc.ResumeTurn("garbage"); ok {
		t.Fatal("垃圾 id 应 miss")
	}
}

// TestStreamResumeWithoutDuplicateTurn 断开（停止读主通道）后轮继续执行到
// 终态；重连按 Last-Event-ID 续传拿到缺失事件（含 done）。
// 「不重复起轮」口径：续传重放的全部事件与断开前同轮（turnID 一致、序号
// 单调递增且都大于断开点）——ResumeTurn 只读原轮日志，不会产生新一轮事件。
func TestStreamResumeWithoutDuplicateTurn(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"续传片段A"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"续传片段B"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}` + "\n\n",
		"data: [DONE]\n\n",
	})
	out, _, err := svc.Stream(t.Context(), &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "测试"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	// 只读第一个事件即「断开」：之后不再消费主通道（模拟写出端消失）。
	first, ok := <-out
	if !ok || first.ID == "" {
		t.Fatalf("首事件异常: %+v", first)
	}
	turnID, firstSeq, _ := ParseEventID(first.ID)

	// 轮应继续跑到终态（事件通道由 broker 排空）：轮询续传日志直到 done。
	deadline := time.Now().Add(10 * time.Second)
	sawDone := false
	var replayed []string
	for time.Now().Before(deadline) {
		missed, live, _, ok := svc.ResumeTurn(first.ID)
		if !ok {
			t.Fatalf("续传失败: %s", first.ID)
		}
		replayed = replayed[:0]
		sawDone = false
		prevSeq := firstSeq
		pump := func(ev Event) bool {
			evTurn, evSeq, ok := ParseEventID(ev.ID)
			if !ok || evTurn != turnID {
				t.Fatalf("重放事件跨轮: %q want turn %q", ev.ID, turnID)
				return false
			}
			if evSeq <= prevSeq {
				t.Fatalf("重放事件重复/乱序: %q（前一条 seq=%d）", ev.ID, prevSeq)
				return false
			}
			prevSeq = evSeq
			replayed = append(replayed, ev.Type)
			if ev.Type == EventDone {
				sawDone = true
			}
			return true
		}
		for _, ev := range missed {
			if !pump(ev) {
				return
			}
		}
		for ev := range live {
			if !pump(ev) {
				return
			}
		}
		if sawDone {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawDone {
		t.Fatalf("断开后轮未跑到终态: %v", replayed)
	}
}

// mustTurnID 取 id 帧的 turnID 段。
func mustTurnID(t *testing.T, id string) string {
	t.Helper()
	turnID, _, ok := ParseEventID(id)
	if !ok {
		t.Fatalf("非法 id: %q", id)
	}
	return turnID
}
