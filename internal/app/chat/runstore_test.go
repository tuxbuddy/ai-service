// runstore_test.go — 执行态共享存储后端契约（issue #1）：
//   - TurnBackend / AnchorBackend / SteerStore 内存与 Redis（miniredis）两种
//     实现走同一契约（对齐 confirm_store_test 的契约测试惯用法）；
//   - 跨实例场景：两个 Service 实例共享一个 Redis——副本 B 对副本 A 在途轮
//     的取消 / force 接管 / guide 注入生效（请求落在非执行副本也能路由）。
package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/oekit/gormx/sqlitedrv"
	"github.com/redis/go-redis/v9"

	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/memory"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

// assertTurnBackendContract 两种实现的登记/续期/条件注销契约：
//   - 登记 → Get 可见（Agent/TurnID 一致）；同会话重复登记 = 覆盖；
//   - 心跳续命（过期线被推后），错误 turnID 续不了；
//   - 条件注销：错误 turnID 不摘登记，正确 turnID 摘掉后 Get 为空；
//   - TTL 到期 → Get 为空（其他副本判定自然收敛为无在途轮）。
//
// expire 由各实现触发自己的过期机制（内存回拨 expiresAt；Redis 快进 TTL），
// 语义 = 虚拟时钟前进 expireStep。
func assertTurnBackendContract(t *testing.T, b TurnBackend, expire func()) {
	t.Helper()
	const (
		ttl        = 200 * time.Millisecond
		expireStep = 100 * time.Millisecond
	)

	if err := b.Register(ActiveTurnRecord{SessionID: "s1", Agent: "pod-a", TurnID: "t1", Status: "running"}, ttl); err != nil {
		t.Fatalf("register: %v", err)
	}
	got, err := b.Get("s1")
	if err != nil || got == nil || got.TurnID != "t1" || got.Agent != "pod-a" {
		t.Fatalf("get after register: %+v %v", got, err)
	}

	// 覆盖登记：新一轮 t2 接管注册表，t1 的续期/注销不得误伤。
	if err := b.Register(ActiveTurnRecord{SessionID: "s1", Agent: "pod-a", TurnID: "t2", Status: "running"}, ttl); err != nil {
		t.Fatalf("register override: %v", err)
	}
	if err := b.Heartbeat("s1", "t1", ttl); err != nil {
		t.Fatalf("heartbeat wrong turn must be silent no-op: %v", err)
	}
	removed, err := b.Deregister("s1", "t1")
	if err != nil || removed {
		t.Fatalf("deregister wrong turn must not remove: %v %v", removed, err)
	}
	if got, _ := b.Get("s1"); got == nil || got.TurnID != "t2" {
		t.Fatalf("override registration must survive old-turn ops: %+v", got)
	}

	// 正确 turnID：注销成功。
	removed, err = b.Deregister("s1", "t2")
	if err != nil || !removed {
		t.Fatalf("deregister own turn: %v %v", removed, err)
	}
	if got, _ := b.Get("s1"); got != nil {
		t.Fatalf("after deregister must be empty: %+v", got)
	}

	// TTL 过期与心跳续期：先流逝 150ms（未续期只剩 50ms），心跳再活满 200ms
	// → expire 一次（+100ms）仍在；再 expire（累计 +400ms > 200ms+100ms）消失。
	if err := b.Register(ActiveTurnRecord{SessionID: "s2", Agent: "pod-a", TurnID: "t3", Status: "running"}, ttl); err != nil {
		t.Fatalf("register ttl: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := b.Heartbeat("s2", "t3", ttl); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	expire()
	if got, _ := b.Get("s2"); got == nil || got.TurnID != "t3" {
		t.Fatalf("heartbeat must extend ttl: %+v", got)
	}
	expire()
	expire()
	if got, _ := b.Get("s2"); got != nil {
		t.Fatalf("expired turn must be gone: %+v", got)
	}
}

// TestTurnBackendContract 内存与 Redis 两种实现共用同一契约。
func TestTurnBackendContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		mb := newMemoryTurnBackend()
		defer mb.Stop()
		assertTurnBackendContract(t, mb, func() {
			// 模拟时间流逝：全部登记的过期线回拨 100ms。
			mb.mu.Lock()
			for sid, e := range mb.entries {
				e.expiresAt = e.expiresAt.Add(-100 * time.Millisecond)
				mb.entries[sid] = e
			}
			mb.mu.Unlock()
		})
	})
	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		b := &redisTurnBackend{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
		assertTurnBackendContract(t, b, func() { mr.FastForward(100 * time.Millisecond) })
	})
}

// TestTurnBackendCrossInstance 跨副本可观测：副本 A 登记 → 副本 B 查得到
// （据此把取消/接管路由到 A）；B 无法用错误 turnID 摘掉 A 的登记。
func TestTurnBackendCrossInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	podA := &redisTurnBackend{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	podB := &redisTurnBackend{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}

	if err := podA.Register(ActiveTurnRecord{SessionID: "s1", Agent: "pod-a", TurnID: "t-a", Status: "running"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	rec, err := podB.Get("s1")
	if err != nil || rec == nil || rec.Agent != "pod-a" || rec.TurnID != "t-a" {
		t.Fatalf("pod B must observe pod A's turn: %+v %v", rec, err)
	}
	if removed, _ := podB.Deregister("s1", "pod-b-turn"); removed {
		t.Fatal("pod B must not deregister pod A's turn with own turn id")
	}
	if rec, _ := podB.Get("s1"); rec == nil {
		t.Fatal("pod A's registration must survive foreign deregister")
	}
}

// assertAnchorBackendContract 锚点契约：首轮认领拿全额、续跑沿用（不重置）、
// 过期 deny-by-default（0）。
func assertAnchorBackendContract(t *testing.T, a AnchorBackend, expirePast func()) {
	t.Helper()
	rem1 := a.Remaining("s", 50*time.Millisecond)
	if rem1 <= 0 || rem1 > 50*time.Millisecond {
		t.Fatalf("first claim should get full budget, got %v", rem1)
	}
	if rem := a.Remaining("s", time.Hour); rem > 50*time.Millisecond {
		t.Fatalf("second call must reuse anchor (not reset), got %v", rem)
	}
	expirePast()
	if rem := a.Remaining("s", 50*time.Millisecond); rem != 0 {
		t.Fatalf("expired anchor should report 0, got %v", rem)
	}
}

// TestAnchorBackendContract 内存与 Redis 两种实现共用同一契约。
func TestAnchorBackendContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		a := newDeadlineAnchors()
		assertAnchorBackendContract(t, a, func() {
			a.mu.Lock()
			for sid, at := range a.anchors {
				a.anchors[sid] = at.Add(-time.Second)
			}
			a.mu.Unlock()
		})
	})
	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		a := &redisAnchors{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
		// 锚点值是真实时钟时间戳：deny-by-default 由值比对驱动（真实睡眠
		// 越过 deadline），miniredis 的虚拟时钟只负责键 TTL（GC 断言见
		// TestRedisAnchorGraceReclaim）。
		assertAnchorBackendContract(t, a, func() { time.Sleep(60 * time.Millisecond) })
	})
}

// TestRedisAnchorGraceReclaim Redis 锚点在 timeout+grace 后被 GC：deny 窗口
// 内始终拒绝；GC 后迟到的轮次重新认领全额预算（与 v1 重启重置同级，文档化
// 取舍）。
func TestRedisAnchorGraceReclaim(t *testing.T) {
	mr := miniredis.RunT(t)
	a := &redisAnchors{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	if rem := a.Remaining("s", 10*time.Millisecond); rem <= 0 {
		t.Fatalf("first claim: %v", rem)
	}
	// 真实时钟越过 deadline（键 TTL = timeout+grace 仍在）→ 0。
	time.Sleep(15 * time.Millisecond)
	if rem := a.Remaining("s", 10*time.Millisecond); rem != 0 {
		t.Fatalf("within deny window must report 0, got %v", rem)
	}
	// 快进过 grace → 锚点键 GC，重新认领全额。
	mr.FastForward(anchorGrace + time.Minute)
	if rem := a.Remaining("s", 10*time.Millisecond); rem <= 0 {
		t.Fatalf("after grace reclaim should get fresh budget, got %v", rem)
	}
}

// assertSteerStoreContract 队列契约（guide/queued/in-flight/接管信箱）：
//   - guide 投递 → drain 全量取走（FIFO 位次），已摘走再 drain 为空；
//   - commit 确认消费后 demote 不归还；
//   - drain 后不 commit（模型调用失败）→ demote 按**原位次**归队；
//   - 队列内未 drain 的 guide 同样可被 demote 降级（走下一轮 queue 消费）；
//   - 接管信箱：set → take 一次取走即清；clear 清残留。
func assertSteerStoreContract(t *testing.T, s SteerStore) {
	t.Helper()
	push := func(sid, text string) {
		t.Helper()
		if err := s.PushGuide(sid, text); err != nil {
			t.Fatalf("push %q: %v", text, err)
		}
	}

	push("s1", "第一条")
	push("s1", "第二条")
	guides, err := s.DrainGuides("s1")
	if err != nil || len(guides) != 2 || guides[0].Text != "第一条" || guides[1].Text != "第二条" {
		t.Fatalf("drain order: %+v %v", guides, err)
	}
	// 已摘走：再 drain 为空（in-flight 在宿主登记）。
	if got, _ := s.DrainGuides("s1"); len(got) != 0 {
		t.Fatalf("drained guides must be removed from queue: %+v", got)
	}
	// commit 确认消费：demote 不再归还。
	s.CommitGuides("s1")
	if err := s.DemoteGuides("s1"); err != nil {
		t.Fatalf("demote after commit: %v", err)
	}
	if _, ok, _ := s.DequeueQueued("s1"); ok {
		t.Fatal("committed guides must not come back")
	}

	// drain 后不 commit → demote 原位次归队，dequeue 按序取回（不丢输入）。
	push("s1", "第一条")
	push("s1", "第二条")
	if _, err := s.DrainGuides("s1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DemoteGuides("s1"); err != nil {
		t.Fatalf("demote: %v", err)
	}
	for _, want := range []string{"第一条", "第二条"} {
		text, ok, err := s.DequeueQueued("s1")
		if err != nil || !ok || text != want {
			t.Fatalf("demoted in-flight order: want %q got %q %v %v", want, text, ok, err)
		}
	}

	// 队列内未 drain 的 guide 也能降级（执行窗口关闭，转下一轮 queue 消费）。
	push("s2", "排队转正")
	if err := s.DemoteGuides("s2"); err != nil {
		t.Fatalf("demote pending: %v", err)
	}
	if text, ok, _ := s.DequeueQueued("s2"); !ok || text != "排队转正" {
		t.Fatalf("pending guide must demote to queue: %q %v", text, ok)
	}
	if _, ok, _ := s.DequeueQueued("s2"); ok {
		t.Fatal("queue must be empty after dequeue")
	}

	// 接管信箱：一次取走即清。
	if err := s.SetTakeover("s3", "改查磁盘"); err != nil {
		t.Fatalf("set takeover: %v", err)
	}
	if text, ok, _ := s.TakeTakeover("s3"); !ok || text != "改查磁盘" {
		t.Fatalf("take takeover: %q %v", text, ok)
	}
	if _, ok, _ := s.TakeTakeover("s3"); ok {
		t.Fatal("takeover must be consumed once")
	}
	if err := s.SetTakeover("s3", "残留"); err != nil {
		t.Fatal(err)
	}
	s.ClearTakeover("s3")
	if _, ok, _ := s.TakeTakeover("s3"); ok {
		t.Fatal("clear takeover must drop residue")
	}
}

// TestSteerStoreContract 内存与 Redis 两种实现共用同一契约。
func TestSteerStoreContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		assertSteerStoreContract(t, newSteerQueues())
	})
	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		assertSteerStoreContract(t, NewSteerStore(redis.NewClient(&redis.Options{Addr: mr.Addr()})))
	})
}

// TestSteerStoreCrossInstance 跨副本投递：副本 A 入队的 guide / 接管输入，
// 副本 B（同一 Redis）可消费——guide 队列与接管信箱的跨副本读路径。
func TestSteerStoreCrossInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	podA, podB := NewSteerStore(rdb), NewSteerStore(rdb)

	// guide：A 入队 → B 消费。
	if err := podA.PushGuide("s1", "来自副本A的补充"); err != nil {
		t.Fatal(err)
	}
	guides, err := podB.DrainGuides("s1")
	if err != nil || len(guides) != 1 || guides[0].Text != "来自副本A的补充" {
		t.Fatalf("cross instance guide: %+v %v", guides, err)
	}
	podB.CommitGuides("s1")

	// 接管信箱：A 写 → B 原子取走。
	if err := podA.SetTakeover("s1", "来自副本A的接管"); err != nil {
		t.Fatal(err)
	}
	if text, ok, _ := podB.TakeTakeover("s1"); !ok || text != "来自副本A的接管" {
		t.Fatalf("cross instance takeover: %q %v", text, ok)
	}
}

// newSharedRedisFixture 双副本夹具（issue #1 跨实例验收）：同一 sqlite 库 +
// 同一 miniredis，两个 Service 实例即两个「副本」。假上游每个请求先睡
// 300ms 再按请求序回放 round（复用 newFixture 的 \x00 切分 + 尾轮循环），
// 给副本 B 留出取消/接管的时间窗。upstreamEntered 在模型请求真正抵达假上游
// 时收到信号——此时在途轮的初始写（用户消息落库）已完成，sqlite 单写者
// 不会再与副本 B 的写（取消标记）相撞（生产是共享 RDBMS，无此约束）。
func newSharedRedisFixture(t *testing.T, chunks []string) (podA, podB *Service, upstreamEntered <-chan struct{}) {
	t.Helper()
	// 避开 t.TempDir 的子测试 # 后缀（sqlite URI 片段截断，见 newFixtureEngine）。
	tmp, err := os.MkdirTemp("", "aisvc-shared-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	g, err := sqlitedrv.Open("file:" + filepath.Join(tmp, "t.db") + "?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB = nil })

	// 按请求序回放：每个请求消费一组 chunk（用 \x00 分隔多轮响应），
	// 超出预设轮次时循环最后一轮（与 newFixture 同口径）。
	var reqIdx int
	rounds := splitRounds(chunks)
	entered := make(chan struct{}, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		time.Sleep(300 * time.Millisecond) // 给取消/接管留窗口
		w.Header().Set("Content-Type", "text/event-stream")
		idx := reqIdx
		reqIdx++
		if idx >= len(rounds) {
			idx = len(rounds) - 1
		}
		for _, c := range rounds[idx] {
			_, _ = w.Write([]byte(c))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &conf.Config{}
	cfg.LLM.BaseURL = srv.URL
	cfg.LLM.Model = "test-model"
	cfg.LLM.MaxToolHops = 4
	cfg.Agent.SessionSummary = false
	cfg.Agent.Engine = EngineRuntime

	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	tools.RegisterMemoryTools(reg, memory.NewStore())

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	mustNew := func() *Service {
		svc, err := NewService(session.NewStore(), logstore.NewStore(), reg, cfg, "")
		if err != nil {
			t.Fatalf("new service: %v", err)
		}
		svc.SetTurnBackend(NewTurnBackend(rdb))
		svc.SetAnchorBackend(NewAnchorBackend(rdb))
		svc.SetSteerStore(NewSteerStore(rdb))
		return svc
	}
	return mustNew(), mustNew(), entered
}

// steerRounds 两轮响应：第 1 轮 tool_calls（echo），第 2 轮最终文本。
// force steer / guide 的消费点都在轮边界——单文本轮不会回到轮顶路由，
// 必须给在途轮留出第二边界。
func steerRounds() []string {
	return []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
		"\x00",
		`data: {"choices":[{"delta":{"content":"最终"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}
}

// TestCrossInstanceSteer 跨实例场景（issue #1 验收）：副本 B 对副本 A 在途
// 轮发起 force steer——接管输入经共享信箱中转，A 的 runLoop 在轮边界轮询
// 消费，走同一协作接管出口（保产摘要 + 接管输入落库，不落失败终态）。
func TestCrossInstanceSteer(t *testing.T) {
	podA, podB, _ := newSharedRedisFixture(t, steerRounds())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, sessionID, err := podA.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "查一下主机"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	// 副本 B 查共享注册表能看到 A 的在途轮（Agent 指向执行副本）。
	rec, err := podB.turnStore.Get(sessionID)
	if err != nil || rec == nil || rec.Agent != podA.agentID {
		t.Fatalf("pod B must observe pod A's active turn: %+v %v", rec, err)
	}

	// 副本 B force steer：本副本无在途轮，经共享注册表 + 接管信箱路由。
	ok, err := podB.Steer(ctx, sessionID, "改查磁盘", true)
	if err != nil || !ok {
		t.Fatalf("cross instance steer: %v %v", ok, err)
	}

	var sawSteered, sawTerminal bool
	for ev := range out {
		switch ev.Type {
		case EventSteered:
			sawSteered = true
		case EventDone:
			if data, ok := ev.Data.(map[string]any); ok {
				if reason, _ := data["finish_reason"].(string); reason == "steered" {
					sawTerminal = true
				}
			}
		}
	}
	if !sawSteered || !sawTerminal {
		t.Fatalf("expected steered events, got steered=%v terminal=%v", sawSteered, sawTerminal)
	}
	// 接管输入落库（下一轮 user 消息——接管不落失败终态）。
	msgs, err := podA.sessions.ListMessages(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var sawInput bool
	for _, m := range msgs {
		if m.Role == "user" && m.Content == "改查磁盘" {
			sawInput = true
		}
	}
	if !sawInput {
		t.Fatal("takeover input must be persisted as next user message")
	}
	// 轮终止：共享注册表注销、接管信箱清残留。
	if rec, _ := podB.turnStore.Get(sessionID); rec != nil {
		t.Fatal("active turn must be deregistered after finish")
	}

	// 副本 B 对空闲会话 steer：无在途轮 → false。
	if ok, _ := podB.Steer(ctx, sessionID, "再来", true); ok {
		t.Fatal("steer on idle session must return false")
	}
}

// TestCrossInstanceCancel 跨实例取消（issue #1 验收）：取消请求落到副本 B，
// B 经共享注册表发现副本 A 的在途轮 → 落取消标记（DB 共享）→ A 的 runLoop
// cancelled() 轮询消费——取消不再依赖「请求落在执行 Pod」。
func TestCrossInstanceCancel(t *testing.T) {
	podA, podB, entered := newSharedRedisFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := podA.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "q"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	// 等模型请求真正抵达假上游：此刻在途轮的初始写已完成，副本 B 的取消
	// 标记（sqlite 写）不再与执行副本的初始写相撞（sqlite 单写者）。
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("model request never reached upstream")
	}

	// 副本 B：本副本注册表为空，共享注册表命中 → 取消生效。
	requested, err := podB.Cancel(ctx, sessionID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !requested {
		t.Fatal("cancel on other replica's active turn should report requested=true")
	}

	var sawCancel bool
	var terminal string
	var errMsg string
	for ev := range out {
		switch ev.Type {
		case EventCancel:
			sawCancel = true
		case EventError:
			if data, ok := ev.Data.(map[string]any); ok {
				errMsg, _ = data["message"].(string)
			}
		case EventDone:
			if data, ok := ev.Data.(map[string]any); ok {
				terminal, _ = data["finish_reason"].(string)
			}
		}
	}
	if !sawCancel {
		t.Fatalf("expected cancel event on executing replica, got terminal=%q error=%q", terminal, errMsg)
	}

	// 轮已收敛：空闲会话再取消 → false（不毒化会话，既有回归语义）。
	if requested, _ := podB.Cancel(ctx, sessionID); requested {
		t.Fatal("cancel on finished session must report false")
	}
}

// TestCrossInstanceGuide 跨实例 guide：副本 B 入队的补充指令由副本 A 的
// runLoop 在下一模型请求边界注入（guide 不打断工具执行的投递时机不变，
// 成功消费后落库为 delivery=guide 的 user 消息）。
func TestCrossInstanceGuide(t *testing.T) {
	podA, podB, _ := newSharedRedisFixture(t, steerRounds())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, sessionID, err := podA.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "查一下"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	// B 入队 guide（guide 语义不查在途轮：无在途轮也入队，下一边界消费）。
	if ok, err := podB.Steer(ctx, sessionID, "顺带看磁盘", false); err != nil || !ok {
		t.Fatalf("cross instance guide: %v %v", ok, err)
	}

	for ev := range out {
		_ = ev
	}
	msgs, err := podA.sessions.ListMessages(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var sawInjected bool
	for _, m := range msgs {
		if m.Role == "user" && m.Content == "[运行中补充] 顺带看磁盘" {
			sawInjected = true
		}
	}
	if !sawInjected {
		t.Fatal("cross instance guide must be injected at model request boundary")
	}
}
