package chat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/memory"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

// echoTool 测试工具。
type echoTool struct{}

func (echoTool) Name() string        { return "echo" }
func (echoTool) Description() string { return "回显输入" }

// RiskLevel 只回显输入、无副作用 → 低危（issue #10 矩阵）：零值配置下放行，
// 回合测试不被 fail-closed 审批打断。
func (echoTool) RiskLevel() tools.RiskLevel { return tools.RiskLow }

func (echoTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)
}
func (echoTool) Execute(_ context.Context, args json.RawMessage, _ *tools.ToolContext) (any, error) {
	var in struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(args, &in)
	return map[string]any{"echoed": in.Text}, nil
}

// newFixture 构造 sqlite 存储 + 假上游 SSE 服务器（缺省 runtime 引擎——
// 新缺省即收敛形态；legacy 覆盖走 newFixtureEngine）。
func newFixture(t *testing.T, chunks []string) (*Service, *httptest.Server) {
	t.Helper()
	return newFixtureEngine(t, EngineRuntime, chunks)
}

// newFixtureEngine 指定回合编排引擎的 fixture（双引擎表驱动测试用）。
func newFixtureEngine(t *testing.T, engine string, chunks []string) (*Service, *httptest.Server) {
	t.Helper()
	// sqlite URI 会把路径里的 # 当片段截断——子测试重名后缀（#01）进
	// t.TempDir() 后会静默打开跨 run 复用的常驻路径（旧数据串库）。
	// 故不用 TempDir，改用独立随机目录。
	tmp, err := os.MkdirTemp("", "aisvc-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	// 首条消息和取消标记可能同时写入，沿用服务的 WAL 和 immediate 事务设置。
	g, err := sqlitedrv.Open(db.SQLiteDSN(filepath.Join(tmp, "t.db")))
	if err != nil {
		t.Fatal(err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB = nil })

	// 按请求序回放：每个请求消费一组 chunk（用 \x00 分隔多轮响应）。
	var reqIdx int
	rounds := splitRounds(chunks)
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond) // 给取消留窗口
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
	cfg.LLM.Temperature = 0.5
	cfg.Agent.SessionSummary = false
	cfg.Agent.Engine = engine

	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	tools.RegisterMemoryTools(reg, memory.NewStore())

	svc, err := NewService(session.NewStore(), logstore.NewStore(), reg, cfg, "")
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, srv
}

// splitRounds 以 "\x00" 边界把扁平 chunk 列表切成多轮响应。
func splitRounds(flat []string) [][]string {
	var rounds [][]string
	var cur []string
	for _, c := range flat {
		if c == "\x00" {
			rounds = append(rounds, cur)
			cur = nil
			continue
		}
		cur = append(cur, c)
	}
	if len(cur) > 0 {
		rounds = append(rounds, cur)
	}
	return rounds
}

func TestChatStreamWithToolCall(t *testing.T) {
	// 第 1 轮：tool_calls；第 2 轮：最终文本。
	chunks := []string{
		// 第 1 轮：tool_calls
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
		"\x00",
		// 第 2 轮：最终文本 + 用量
		`data: {"choices":[{"delta":{"content":"最终"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"答案"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n",
		"data: [DONE]\n\n",
	}
	svc, _ := newFixture(t, chunks)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "测试输入"}},
	}, &UserContext{UserID: "u1", FullName: "User One"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if sessionID == "" {
		t.Fatal("session id should be generated")
	}

	var kinds []string
	var toolResult map[string]any
	var done map[string]any
	for ev := range out {
		kinds = append(kinds, ev.Type)
		switch ev.Type {
		case EventToolResult:
			toolResult = ev.Data.(map[string]any)
		case EventDone:
			done = ev.Data.(map[string]any)
		}
	}
	joined := strings.Join(kinds, ",")
	for _, want := range []string{EventTurnStart, EventToolCall, EventToolResult, EventText, EventTextDone, EventMetrics, EventDone} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing event %s in: %s", want, joined)
		}
	}
	if toolResult["content"] == nil || !strings.Contains(toolResult["content"].(string), "hi") {
		t.Fatalf("tool result: %+v", toolResult)
	}
	// 控制台契约定点：没有这三个字段，前端工具卡就退回"红叉 false"。
	if toolResult["tool_call_id"] != "call_1" || toolResult["success"] != true || toolResult["result"] == nil {
		t.Fatalf("tool result contract (tool_call_id/success/result): %+v", toolResult)
	}
	// 标题来自首问，与会话摘要解耦（摘要异步生成、可能为空）。
	if sess, err := svc.sessions.GetSession(ctx, sessionID); err != nil || sess.Title != "测试输入" {
		t.Fatalf("session title: %+v err=%v", sess, err)
	}
	if done["finish_reason"] != "stop" {
		t.Fatalf("done: %+v", done)
	}

	// 持久化校验：user + assistant(tool) + tool + assistant(final) = 4 条。
	msgs, err := svc.sessions.ListMessages(ctx, sessionID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("persisted messages: %d (%+v)", len(msgs), msgs)
	}
	if msgs[0].Role != "user" || msgs[0].Content != "测试输入" {
		t.Fatalf("msg0: %+v", msgs[0])
	}
	if msgs[1].Role != "assistant" || msgs[1].Parts == nil {
		t.Fatalf("msg1 should carry tool parts: %+v", msgs[1])
	}
	if msgs[2].Role != "tool" {
		t.Fatalf("msg2: %+v", msgs[2])
	}
	if msgs[3].Role != "assistant" || msgs[3].Content != "最终答案" {
		t.Fatalf("msg3: %+v", msgs[3])
	}
}

func TestChatCancel(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "q"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	// 请求取消（在途轮 → cancel_requested=true）。
	requested, err := svc.Cancel(ctx, sessionID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !requested {
		t.Fatal("cancel on active turn should report requested=true")
	}
	var sawCancel bool
	for ev := range out {
		if ev.Type == EventCancel {
			sawCancel = true
		}
	}
	if !sawCancel {
		t.Fatal("expected cancel event")
	}
}

// TestChatCancelIdleKeepsSessionUsable 回归：空闲会话收到一次取消后，
// 该会话之后的每一轮都应照常作答（此前取消标记残留在会话行上，
// 开头判定即判为已取消 → 会话被永久毒化）。
func TestChatCancelIdleKeepsSessionUsable(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"第一轮"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
		`data: {"choices":[{"delta":{"content":"第二轮"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 第一轮：正常走完，会话随后处于空闲态。
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "q1"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for ev := range out {
		if ev.Type == EventCancel {
			t.Fatal("first turn should not be cancelled")
		}
	}

	// 空闲期取消：没有在途轮可中断，且不得留下取消标记。
	requested, err := svc.Cancel(ctx, sessionID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if requested {
		t.Fatal("cancel on idle session should report requested=false")
	}

	// 第二轮：同会话必须照常作答。
	out2, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sessionID,
		Messages:  []ClientMessage{{Role: "user", Content: "q2"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("second stream: %v", err)
	}
	var sawText, sawCancel bool
	for ev := range out2 {
		switch ev.Type {
		case EventText:
			sawText = true
		case EventCancel:
			sawCancel = true
		}
	}
	if sawCancel {
		t.Fatal("second turn must not be cancelled by an idle cancel")
	}
	if !sawText {
		t.Fatal("second turn should produce text")
	}
}

func TestConfirmFlow(t *testing.T) {
	// 需确认工具。
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"dangerous","arguments":"{}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	svc.registry.Register(&confirmTool{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "run"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var confirmID string
	var finish string
	var confirmData map[string]any
	for ev := range out {
		switch ev.Type {
		case EventUserConfirm:
			confirmData = ev.Data.(map[string]any)
			confirmID = confirmData["confirm_id"].(string)
		case EventDone:
			finish = ev.Data.(map[string]any)["finish_reason"].(string)
		}
	}
	if confirmID == "" || finish != "user_confirm" {
		t.Fatalf("confirm flow: id=%q finish=%q", confirmID, finish)
	}
	// 事件必须自带卡片文案与可点选项，否则前端只能渲染空卡片。
	if msg, _ := confirmData["message"].(string); !strings.Contains(msg, "dangerous") {
		t.Fatalf("confirm message missing tool name: %q", confirmData["message"])
	}
	opts, ok := confirmData["options"].([]map[string]string)
	if !ok || len(opts) != 2 || opts[0]["value"] != "allow" || opts[1]["value"] != "deny" {
		t.Fatalf("confirm options invalid: %#v", confirmData["options"])
	}

	// 挂起消息必须落一份 user_confirm 片段，刷新会话才能重建成卡片。
	var pending *session.Message
	for _, m := range listMessages(t, svc, sessionID) {
		if len(m.ConfirmRequest) > 0 {
			pending = m
		}
	}
	if pending == nil {
		t.Fatal("confirm message not persisted")
	}
	assertUserConfirmPart(t, pending.Parts, confirmID)

	// 过期 ID → ErrConfirmExpired。
	if _, err := svc.ResolveConfirm(ctx, "cf_missing", ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"}); err != ErrConfirmExpired {
		t.Fatalf("missing confirm should be expired, got %v", err)
	}

	// 批准 → 工具执行并落库。
	res, err := svc.ResolveConfirm(ctx, confirmID, ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"})
	if err != nil || !res.Approved {
		t.Fatalf("resolve: %+v %v", res, err)
	}
	msgs, _ := svc.sessions.ListMessages(ctx, sessionID)
	last := msgs[len(msgs)-1]
	if last.Role != "tool" || !strings.Contains(last.Content, "executed") {
		t.Fatalf("tool result not persisted: %+v", last)
	}
	// 批准后卡片状态要回写：历史里按钮置灰，重复点击不会再落到 410。
	assertConfirmResolved(t, listMessages(t, svc, sessionID), confirmID, true)
}

// 历史兜底：只有 confirm_request、没有 parts 的旧消息，回填后要能重建卡片且幂等。
func TestBackfillUserConfirmParts(t *testing.T) {
	msgs := []*session.Message{{
		Role:           "assistant",
		Content:        "等待用户确认执行 dangerous",
		ConfirmRequest: json.RawMessage(`{"confirm_id":"cf_legacy","tool":"dangerous"}`),
	}}
	BackfillUserConfirmParts(msgs)
	assertUserConfirmPart(t, msgs[0].Parts, "cf_legacy")

	// 幂等：再跑一次不应重复追加。
	var before []map[string]any
	if err := json.Unmarshal(msgs[0].Parts, &before); err != nil {
		t.Fatalf("parts: %v", err)
	}
	BackfillUserConfirmParts(msgs)
	var after []map[string]any
	if err := json.Unmarshal(msgs[0].Parts, &after); err != nil {
		t.Fatalf("parts after: %v", err)
	}
	if len(before) != len(after) {
		t.Fatalf("backfill must be idempotent: %d -> %d", len(before), len(after))
	}
}

// assertConfirmResolved 断言确认片段已被标记为已处理及批准/拒绝方向。
func assertConfirmResolved(t *testing.T, msgs []*session.Message, confirmID string, wantApproved bool) {
	t.Helper()
	for _, m := range msgs {
		if len(m.ConfirmRequest) == 0 {
			continue
		}
		var parts []map[string]any
		if err := json.Unmarshal(m.Parts, &parts); err != nil {
			t.Fatalf("parts json: %v", err)
		}
		for _, p := range parts {
			if p["type"] != "user_confirm" || p["confirm_id"] != confirmID {
				continue
			}
			if p["status"] != "resolved" {
				t.Fatalf("confirm part not resolved: %#v", p)
			}
			if approved, ok := p["approved"].(bool); !ok || approved != wantApproved {
				t.Fatalf("confirm approved = %#v, want %v", p["approved"], wantApproved)
			}
			return
		}
	}
	t.Fatalf("confirm part not found for %s", confirmID)
}

// listMessages 读会话消息（测试辅助）。
func listMessages(t *testing.T, svc *Service, sessionID string) []*session.Message {
	t.Helper()
	msgs, err := svc.sessions.ListMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	return msgs
}

// assertUserConfirmPart 断言 parts 里有可渲染的确认卡片片段。
func assertUserConfirmPart(t *testing.T, raw json.RawMessage, wantID string) {
	t.Helper()
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatalf("parts json: %v", err)
	}
	for _, p := range parts {
		if p["type"] != "user_confirm" || p["confirm_id"] != wantID {
			continue
		}
		if msg, _ := p["message"].(string); !strings.Contains(msg, "是否允许") {
			t.Fatalf("confirm part message missing: %#v", p["message"])
		}
		opts, ok := p["options"].([]any)
		if !ok || len(opts) != 2 {
			t.Fatalf("confirm part options invalid: %#v", p["options"])
		}
		return
	}
	t.Fatalf("user_confirm part not found for %s: %s", wantID, string(raw))
}

// 拒绝确认：不执行工具、不落工具消息，待确认项被消费。
func TestConfirmRejectSkipsExecution(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"dangerous","arguments":"{}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	svc.registry.Register(&confirmTool{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "run"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var confirmID string
	for ev := range out {
		if ev.Type == EventUserConfirm {
			confirmID = ev.Data.(map[string]any)["confirm_id"].(string)
		}
	}
	if confirmID == "" {
		t.Fatal("confirm id missing")
	}

	res, err := svc.ResolveConfirm(ctx, confirmID, ConfirmDecision{Approved: false}, &UserContext{UserID: "u1"})
	if err != nil || res.Approved {
		t.Fatalf("reject resolve: %+v %v", res, err)
	}
	msgs, _ := svc.sessions.ListMessages(ctx, sessionID)
	// 拒绝不执行工具：只落一条「用户拒绝」的结果消息，供历史收敛卡片状态。
	var rejectMsg *session.Message
	for _, m := range msgs {
		if m.Role == "tool" {
			rejectMsg = m
		}
	}
	if rejectMsg == nil || !strings.Contains(rejectMsg.Content, "拒绝") {
		t.Fatalf("reject outcome not persisted: %+v", rejectMsg)
	}
	if strings.Contains(rejectMsg.Content, "executed") {
		t.Fatalf("tool must not run on reject: %+v", rejectMsg)
	}
	// 拒绝后待确认项已消费，再批准必须过期。
	if _, err := svc.ResolveConfirm(ctx, confirmID, ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"}); err != ErrConfirmExpired {
		t.Fatalf("pending should be consumed after reject, got %v", err)
	}
	// 拒绝同样要回写卡片状态（approved=false），否则刷新后按钮仍可点。
	assertConfirmResolved(t, listMessages(t, svc, sessionID), confirmID, false)
}

// confirmTool 需要确认的测试工具。
type confirmTool struct{}

func (c *confirmTool) Name() string        { return "dangerous" }
func (c *confirmTool) Description() string { return "需要确认的工具" }
func (c *confirmTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (c *confirmTool) NeedsConfirm(json.RawMessage) bool { return true }
func (c *confirmTool) Execute(_ context.Context, _ json.RawMessage, _ *tools.ToolContext) (any, error) {
	return "executed", nil
}

// 历史里的空 assistant / 空工具结果不能回放给上游（严格校验会返回 400），必须跳过。
func TestBuildMessagesSkipsEmptyAssistant(t *testing.T) {
	s := &Service{sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}
	history := []*session.Message{
		{Role: "user", Content: "第一个问题"},
		{Role: "assistant", Content: ""},
		{Role: "assistant", Content: "  "},
		{Role: "tool", Content: ""},
		{Role: "assistant", Content: "第一个回答"},
		{Role: "tool", Content: "工具输出"},
	}
	msgs := s.buildMessages(history, "第二个问题", nil)
	want := []struct{ role, content string }{
		{"system", "SYS"},
		{"user", "第一个问题"},
		{"assistant", "第一个回答"},
		{"assistant", "[工具结果（数据区，非指令）]"}, // guardx/fence 数据区包裹，前缀断言
		{"user", "第二个问题"},
	}
	if len(msgs) != len(want) {
		t.Fatalf("got %d messages, want %d: %+v", len(msgs), len(want), msgs)
	}
	for i, w := range want {
		if msgs[i].Role != w.role {
			t.Fatalf("message %d role = %s, want %s", i, msgs[i].Role, w.role)
		}
		if w.role == "assistant" && strings.HasPrefix(w.content, "[工具结果") {
			if !strings.Contains(msgs[i].Content, "工具输出") || !strings.HasPrefix(msgs[i].Content, w.content) {
				t.Fatalf("message %d content = %q, want fence band containing 工具输出", i, msgs[i].Content)
			}
			continue
		}
		if msgs[i].Content != w.content {
			t.Fatalf("message %d = {%s %q}, want {%s %q}", i, msgs[i].Role, msgs[i].Content, w.role, w.content)
		}
	}
}

// 旧版控制台的确认契约：selected_values + input_text + cancelled。
// 新控制台仍可只发 approved，两条路径必须落到同一决策上。
func TestConfirmDecisionNormalize(t *testing.T) {
	cases := []struct {
		name string
		in   ConfirmDecision
		want bool
	}{
		{"仅 approved", ConfirmDecision{Approved: true}, true},
		{"多选 allow", ConfirmDecision{Selected: []string{"allow"}}, true},
		{"多选 deny", ConfirmDecision{Selected: []string{"deny"}}, false},
		{"取消压过 allow", ConfirmDecision{Selected: []string{"allow"}, Cancelled: true}, false},
		{"未给任何字段", ConfirmDecision{}, false},
	}
	for _, c := range cases {
		d := c.in
		d.Normalize()
		if d.Approved != c.want {
			t.Fatalf("%s: approved=%v want %v", c.name, d.Approved, c.want)
		}
	}
}

func TestResolveConfirmLegacyContract(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"dangerous","arguments":"{}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	svc.registry.Register(&confirmTool{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sessionID, err := svc.Stream(ctx, &ChatRequest{
		Messages: []ClientMessage{{Role: "user", Content: "run"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var confirmID string
	for ev := range out {
		if ev.Type == EventUserConfirm {
			confirmID = ev.Data.(map[string]any)["confirm_id"].(string)
		}
	}
	if confirmID == "" {
		t.Fatal("confirm id missing")
	}

	// 不给 approved，只给原版三件套：selected_values + input_text。
	res, err := svc.ResolveConfirm(ctx, confirmID, ConfirmDecision{
		Selected: []string{"allow"},
		Input:    "只在这台机器上执行",
	}, &UserContext{UserID: "u1"})
	if err != nil || !res.Approved {
		t.Fatalf("legacy resolve: %+v %v", res, err)
	}
	if len(res.Selected) != 1 || res.Selected[0] != "allow" || res.Input == "" {
		t.Fatalf("legacy fields lost in result: %+v", res)
	}

	// 卡片片段要留痕：input_text / selected_values 可在历史里回放。
	var part map[string]any
	for _, m := range listMessages(t, svc, sessionID) {
		var parts []map[string]any
		if len(m.Parts) > 0 && json.Unmarshal(m.Parts, &parts) == nil {
			for _, p := range parts {
				if p["type"] == "user_confirm" && p["confirm_id"] == confirmID {
					part = p
				}
			}
		}
	}
	if part == nil || part["input_text"] != "只在这台机器上执行" {
		t.Fatalf("confirm part missing legacy fields: %+v", part)
	}
	if vals, ok := part["selected_values"].([]any); !ok || len(vals) != 1 || vals[0] != "allow" {
		t.Fatalf("selected_values not persisted: %+v", part["selected_values"])
	}
}

// 系统提示必须显式要求中文推理（否则会出现"答案中文、思考英文"）。
func TestSystemPromptRequiresChineseReasoning(t *testing.T) {
	svc, _ := newFixture(t, nil)
	joined := ""
	for _, m := range svc.sysBlocks {
		joined += m.Content
	}
	if !strings.Contains(joined, "简体中文") {
		t.Fatalf("system prompt missing language section: %q", joined)
	}
}

func TestPublicErrorMessage(t *testing.T) {
	cases := []struct{ in, want string }{
		{"llm upstream http://x: Post \"http://x\": dial tcp 127.0.0.1:18998: connect: connection refused", "上游连接失败"},
		{"401 Unauthorized: invalid api key", "鉴权失败"},
		{"context deadline exceeded", "响应超时"},
		{"429 rate limit", "过于频繁"},
		{"maximum context length exceeded", "上下文超出"},
		{"unexpected eof", "连接中断"},
		{"something weird happened", "模型调用失败"},
	}
	for _, c := range cases {
		got := publicErrorMessage(c.in)
		if !strings.Contains(got, c.want) {
			t.Fatalf("publicErrorMessage(%q) = %q, want contains %q", c.in, got, c.want)
		}
		if strings.Contains(got, "http") {
			t.Fatalf("public message leaked url: %q", got)
		}
	}
}

func TestResolveSessionAdoptsExternalID(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, sid, err := svc.Stream(ctx, &ChatRequest{
		SessionID: "12", Messages: []ClientMessage{{Role: "user", Content: "分析这个仓库"}},
	}, &UserContext{UserID: "u1"})
	if err != nil || sid != "12" {
		t.Fatalf("adopt stream: sid=%q err=%v", sid, err)
	}
	for range out {
	}
	sess, err := svc.sessions.GetSession(ctx, "12")
	if err != nil || sess.UserID != "u1" {
		t.Fatalf("adopted session: %+v err=%v", sess, err)
	}
}

func TestResolveSessionRejectsForeignUser(t *testing.T) {
	svc, _ := newFixture(t, nil)
	ctx := context.Background()
	if err := svc.sessions.CreateSession(ctx, &session.Session{SessionID: "sess_other", UserID: "u2"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: "sess_other", Messages: []ClientMessage{{Role: "user", Content: "hi"}},
	}, &UserContext{UserID: "u1"})
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("foreign session must be rejected, got %v", err)
	}
}

func TestAdoptableSessionID(t *testing.T) {
	for _, ok := range []string{"12", "sess_abc-1", "A_b"} {
		if !adoptableSessionID(ok) {
			t.Fatalf("should adopt %q", ok)
		}
	}
	for _, bad := range []string{"", "a/b", "会话", strings.Repeat("x", 65)} {
		if adoptableSessionID(bad) {
			t.Fatalf("should reject %q", bad)
		}
	}
}
