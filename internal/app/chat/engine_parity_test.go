// engine_parity_test.go — 双引擎回归与对等测试（issue #3 验收）：
//   - 同一份脚本化模型 + 同一组工具，legacy 与 runtime 两引擎跑出相同的
//     终态与持久化形态（对等）；
//   - 回合语义回归：预算截断 / tool_calls 批量合并 / 取消传播 / force 接管。
package chat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/memory"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

// forEachEngine 对两种引擎各跑一遍子测试（表驱动；runtime 是缺省，legacy
// 是回退面——两边都必须绿）。
func forEachEngine(t *testing.T, fn func(t *testing.T, engine string)) {
	t.Helper()
	for _, eng := range []string{EngineRuntime, EngineLegacy} {
		t.Run(eng, func(t *testing.T) { fn(t, eng) })
	}
}

// newCountingFixture 同 newFixture，但记录上游模型请求次数（预算截断回归
// 用：模型调用必须被额度封顶，不允许无限循环）。
func newCountingFixture(t *testing.T, engine string, chunks []string) (*Service, *atomic.Int64) {
	t.Helper()
	// 与 newFixtureEngine 同口径：避开 t.TempDir 的子测试 # 后缀（sqlite URI 片段截断）。
	tmp, err := os.MkdirTemp("", "aisvc-counting-")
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

	var calls atomic.Int64
	rounds := splitRounds(chunks)
	var reqIdx int
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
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
	cfg.Agent.Engine = engine

	reg := tools.NewRegistry()
	reg.Register(echoTool{})
	tools.RegisterMemoryTools(reg, memory.NewStore())
	svc, err := NewService(session.NewStore(), logstore.NewStore(), reg, cfg, "")
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, &calls
}

// collectEvents 排空 SSE 通道并按类型归档。
func collectEvents(out <-chan Event) (kinds []string, byType map[string][]map[string]any) {
	byType = map[string][]map[string]any{}
	for ev := range out {
		kinds = append(kinds, ev.Type)
		if m, ok := ev.Data.(map[string]any); ok {
			byType[ev.Type] = append(byType[ev.Type], m)
		}
	}
	return kinds, byType
}

func doneReason(byType map[string][]map[string]any) string {
	if ds := byType[EventDone]; len(ds) > 0 {
		reason, _ := ds[len(ds)-1]["finish_reason"].(string)
		return reason
	}
	return ""
}

// toolRoundScript 两轮脚本：第 1 轮单个 tool_calls（echo），第 2 轮终答。
func toolRoundScript() []string {
	return []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
		"\x00",
		`data: {"choices":[{"delta":{"content":"最终"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"答案"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n",
		"data: [DONE]\n\n",
	}
}

// TestEngineParityToolRoundTrip 对等：同一脚本 + 同一工具，两引擎的事件
// 面与持久化形态一致（终态 stop、四条消息、工具卡契约字段齐全）。
func TestEngineParityToolRoundTrip(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, toolRoundScript())
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "测试输入"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		kinds, byType := collectEvents(out)

		joined := strings.Join(kinds, ",")
		for _, want := range []string{EventTurnStart, EventToolCall, EventToolResult, EventText, EventTextDone, EventMetrics, EventDone} {
			if !strings.Contains(joined, want) {
				t.Fatalf("[%s] missing event %s in: %s", engine, want, joined)
			}
		}
		if got := doneReason(byType); got != "stop" {
			t.Fatalf("[%s] finish_reason = %q, want stop", engine, got)
		}
		// 工具卡契约（控制台渲染面）。
		tr := byType[EventToolResult][0]
		if tr["tool_call_id"] != "call_1" || tr["success"] != true || tr["result"] == nil {
			t.Fatalf("[%s] tool_result contract: %+v", engine, tr)
		}
		// 持久化形态：user + assistant(parts) + tool + assistant(final)。
		msgs := listMessages(t, svc, sid)
		if len(msgs) != 4 {
			t.Fatalf("[%s] persisted %d messages, want 4: %+v", engine, len(msgs), msgs)
		}
		if msgs[0].Role != "user" || msgs[0].Content != "测试输入" ||
			msgs[1].Role != "assistant" || len(msgs[1].Parts) == 0 ||
			msgs[2].Role != "tool" ||
			msgs[3].Role != "assistant" || msgs[3].Content != "最终答案" {
			t.Fatalf("[%s] persisted shape: %+v", engine, msgs)
		}
	})
}

// TestEngineParityConfirmFlow 对等：NeedsConfirm 工具在两引擎都挂起确认
// （user_confirm 终态 + 卡片落库），批准后执行并落工具结果。
func TestEngineParityConfirmFlow(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"dangerous","arguments":"{}"}}]}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
			"data: [DONE]\n\n",
		})
		svc.registry.Register(&confirmTool{})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "run"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		var confirmID string
		_, byType := collectEvents(out)
		if got := doneReason(byType); got != "user_confirm" {
			t.Fatalf("[%s] finish_reason = %q, want user_confirm", engine, got)
		}
		if len(byType[EventUserConfirm]) == 0 {
			t.Fatalf("[%s] missing user_confirm event", engine)
		}
		confirmID, _ = byType[EventUserConfirm][0]["confirm_id"].(string)
		if confirmID == "" {
			t.Fatalf("[%s] empty confirm_id", engine)
		}
		// 挂起卡片必须落库（刷新会话能重建卡片）。
		var pending *session.Message
		for _, m := range listMessages(t, svc, sid) {
			if len(m.ConfirmRequest) > 0 {
				pending = m
			}
		}
		if pending == nil {
			t.Fatalf("[%s] confirm card not persisted", engine)
		}
		// 批准 → 执行并落工具结果（/confirm 路径两引擎共用）。
		res, err := svc.ResolveConfirm(ctx, confirmID, ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"})
		if err != nil || !res.Approved {
			t.Fatalf("[%s] resolve: %+v %v", engine, res, err)
		}
		msgs := listMessages(t, svc, sid)
		last := msgs[len(msgs)-1]
		if last.Role != "tool" || !strings.Contains(last.Content, "executed") {
			t.Fatalf("[%s] approved tool result: %+v", engine, last)
		}
	})
}

// TestEngineParityCancel 对等：模型在途时落取消标记，两引擎都以 cancel
// 收敛并发出 cancel 事件。
func TestEngineParityCancel(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, []string{
			`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "q"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		requested, err := svc.Cancel(ctx, sid)
		if err != nil || !requested {
			t.Fatalf("[%s] cancel: requested=%v err=%v", engine, requested, err)
		}
		_, byType := collectEvents(out)
		if len(byType[EventCancel]) == 0 {
			t.Fatalf("[%s] missing cancel event", engine)
		}
		if got := doneReason(byType); got != "cancel" {
			t.Fatalf("[%s] finish_reason = %q, want cancel", engine, got)
		}
	})
}

// TestEngineParityForceSteer 对等：模型在途时的 force steer → 两引擎都走
// 协作接管收口（steered 终态 + steered 事件，不落 error 失败终态）。
// 接管输入的消费时机两引擎同语义：轮边界（含轮首）消费并落库的路径由
// TestCrossInstanceSteer 覆盖；在途 steer 落在模型错误窗口内，输入随轮
// 终清理（releaseTurn 同源行为，见 docs/round-ownership.md）。
func TestEngineParityForceSteer(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, toolRoundScript())
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "查主机"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		// 等模型请求进入在途（fixture 上游 300ms 窗口），再发起接管。
		time.Sleep(120 * time.Millisecond)
		if ok, err := svc.Steer(ctx, sid, "改查磁盘", true); err != nil || !ok {
			t.Fatalf("[%s] force steer: ok=%v err=%v", engine, ok, err)
		}
		_, byType := collectEvents(out)
		if got := doneReason(byType); got != "steered" {
			t.Fatalf("[%s] finish_reason = %q, want steered", engine, got)
		}
		if len(byType[EventSteered]) == 0 {
			t.Fatalf("[%s] missing steered event", engine)
		}
		if len(byType[EventError]) != 0 {
			t.Fatalf("[%s] steer must not fall into error terminal: %+v", engine, byType[EventError])
		}
	})
}

// TestEngineToolCallsBatchMerge 回归：单回合批量 tool_calls（合并）——
// 两个调用都执行、都落库、都出工具卡，随后终答收敛。
func TestEngineToolCallsBatchMerge(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"echo","arguments":"{\"text\":\"A\"}"}}]}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"echo","arguments":"{\"text\":\"B\"}"}}]}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
			"data: [DONE]\n\n",
			"\x00",
			`data: {"choices":[{"delta":{"content":"done"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "batch"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		_, byType := collectEvents(out)
		if got := doneReason(byType); got != "stop" {
			t.Fatalf("[%s] finish_reason = %q, want stop", engine, got)
		}
		if len(byType[EventToolCall]) != 2 || len(byType[EventToolResult]) != 2 {
			t.Fatalf("[%s] tool events: call=%d result=%d, want 2/2",
				engine, len(byType[EventToolCall]), len(byType[EventToolResult]))
		}
		msgs := listMessages(t, svc, sid)
		// user + assistant(parts 含 2 调用) + tool×2 + assistant(final) = 5
		//（批量调用共享一条 assistant 消息，两引擎同形）。
		if len(msgs) != 5 {
			t.Fatalf("[%s] persisted %d messages, want 5: %+v", engine, len(msgs), msgs)
		}
		toolCount := 0
		for _, m := range msgs {
			if m.Role == "tool" {
				toolCount++
			}
		}
		if toolCount != 2 {
			t.Fatalf("[%s] tool messages = %d, want 2", engine, toolCount)
		}
	})
}

// TestEngineBudgetTruncation 回归：回合预算截断——模型无限索要工具时，
// 两引擎都必须在额度内收敛（不悬死、模型调用次数有界），且终态是预算类
// 终态而非静默成功。
func TestEngineBudgetTruncation(t *testing.T) {
	alwaysTools := []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"echo","arguments":"{\"text\":\"loop\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, calls := newCountingFixture(t, engine, alwaysTools)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, _, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "loop"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		_, byType := collectEvents(out)
		reason := doneReason(byType)
		// 预算类终态（两引擎的强制收尾路径都收敛到 budget_exhausted——
		// legacy 走 roundguard Decide 默认分支，runtime 走 StatusTimedOut）。
		if reason != "budget_exhausted" && reason != "forced_final" {
			t.Fatalf("[%s] budget terminal = %q, want budget_exhausted/forced_final", engine, reason)
		}
		// 模型调用有界：回合额度（4）+ 强制收尾轮（≤2 余量）。
		if n := calls.Load(); n > 8 {
			t.Fatalf("[%s] model calls = %d, budget did not truncate", engine, n)
		}
	})
}

// TestEngineParityMultiTurnHistory 对等：第二轮必须携带第一轮历史（持久化
// 面连续增长、终态一致）——重建/投影接线的端到端回归。
func TestEngineParityMultiTurnHistory(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, []string{
			`data: {"choices":[{"delta":{"content":"第一答"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
			"\x00",
			`data: {"choices":[{"delta":{"content":"第二答"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out1, sid, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "问题一"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream1: %v", err)
		}
		_, byType1 := collectEvents(out1)
		if got := doneReason(byType1); got != "stop" {
			t.Fatalf("[%s] turn1 = %q", engine, got)
		}
		out2, _, err := svc.Stream(ctx, &ChatRequest{
			SessionID: sid,
			Messages:  []ClientMessage{{Role: "user", Content: "问题二"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream2: %v", err)
		}
		_, byType2 := collectEvents(out2)
		if got := doneReason(byType2); got != "stop" {
			t.Fatalf("[%s] turn2 = %q", engine, got)
		}
		msgs := listMessages(t, svc, sid)
		// 两轮 = user/assistant × 2 = 4 条（不多不少——投影不得重复落库）。
		if len(msgs) != 4 {
			t.Fatalf("[%s] persisted %d messages, want 4: %+v", engine, len(msgs), msgs)
		}
		if msgs[2].Content != "问题二" || msgs[3].Content != "第二答" {
			t.Fatalf("[%s] turn2 messages: %+v", engine, msgs[2:])
		}
	})
}

// TestEngineUsageParity 对等：用量指标在两引擎都从上游 usage 上报
// （last-wins 单源，metrics 事件不为 0）。
func TestEngineUsageParity(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, []string{
			`data: {"choices":[{"delta":{"content":"答"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n",
			"data: [DONE]\n\n",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, _, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "q"}},
		}, &UserContext{UserID: "u1"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		_, byType := collectEvents(out)
		metrics := byType[EventMetrics]
		if len(metrics) == 0 {
			t.Fatalf("[%s] missing metrics", engine)
		}
		if got := metrics[len(metrics)-1]["total_tokens"]; fmt.Sprint(got) != "10" {
			t.Fatalf("[%s] total_tokens = %v, want 10", engine, got)
		}
		if usages := byType[EventTokenUsage]; len(usages) == 0 {
			t.Fatalf("[%s] missing token_usage event", engine)
		}
	})
}
