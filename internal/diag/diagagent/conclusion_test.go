package diagagent

// conclusion_test.go 结构化诊断结论端到端（ai-service #8）：
// 强制 evidence_id 校验、会话 API 并列返回、归档接缝（合格结论才进案例
// 根因）、可追溯率计数。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// conclusionReply 构造带结构化结论的模型回合（evidenceIDs 为空则省略该键）。
func conclusionReply(report, phenomenon, rootCause string, evidenceIDs []string) string {
	type reply struct {
		Reasoning   string                     `json:"reasoning"`
		ToolCalls   []any                      `json:"tool_calls"`
		FinalReport string                     `json:"final_report"`
		Conclusion  *model.DiagnosisConclusion `json:"conclusion,omitempty"`
	}
	r := reply{
		Reasoning:   "证据充分",
		ToolCalls:   []any{},
		FinalReport: report,
	}
	if phenomenon != "" || rootCause != "" || len(evidenceIDs) > 0 {
		r.Conclusion = &model.DiagnosisConclusion{
			Phenomenon:       phenomenon,
			RootCause:        rootCause,
			EvidenceIDs:      evidenceIDs,
			Confidence:       model.ConfidenceHigh,
			Status:           model.ConclusionStatusUnverified,
			SuggestedActions: []string{"限制 java 堆", "扩容内存"},
		}
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// 合格结论：引用会话证据集内的 evidence_id → Valid=true，RunOutcome 携带。
func TestRunSessionStructuredConclusionValid(t *testing.T) {
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		conclusionReply("## 结论\nOOM 2 次（ev_001）", "机器负载高", "内存耗尽触发 OOM Kill", []string{"ev_001"}),
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())

	out, err := RunSessionByID(context.Background(), cfg, "sess-cc-ok", "10.0.0.7", "机器负载高", nil)
	if err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	if out.Conclusion == nil {
		t.Fatal("outcome 必须携带结构化结论")
	}
	if !out.Conclusion.Valid {
		t.Fatalf("合格结论 valid=false: %+v", out.Conclusion)
	}
	if out.Conclusion.RootCause != "内存耗尽触发 OOM Kill" {
		t.Fatalf("root_cause=%q", out.Conclusion.RootCause)
	}
	if strings.Join(out.Conclusion.EvidenceIDs, ",") != "ev_001" {
		t.Fatalf("evidence_ids=%v", out.Conclusion.EvidenceIDs)
	}
	// 系统提示必须声明 conclusion 结构与强制口径（模型才知道怎么给）。
	joined := ""
	for _, m := range seen[0] {
		joined += m.Content + "\n"
	}
	for _, want := range []string{"conclusion", "evidence_ids", "拒收"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("system prompt 缺 conclusion 要素 %q", want)
		}
	}
}

// 无 evidence_id 引用的结论被拒收：Valid=false + 原因，且不冒充案例根因。
func TestConclusionWithoutEvidenceIDsRejectedAndNotArchived(t *testing.T) {
	st := newCaseStore(t)
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	// 结论缺 evidence_ids（模型只给根因）。
	llm := scriptedLLM(t, []string{
		conclusionReply("## 结论\nCPU 饱和", "机器负载高", "CPU 运行队列饱和", nil),
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())
	cfg.caseStore = st

	out, err := RunSessionByID(context.Background(), cfg, "sess-cc-bad", "10.0.0.7", "机器负载高", nil)
	if err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	if out.Conclusion == nil || out.Conclusion.Valid {
		t.Fatalf("无 evidence_id 引用的结论必须判不合格: %+v", out.Conclusion)
	}
	if !strings.Contains(out.Conclusion.InvalidReason, "evidence_ids") {
		t.Fatalf("invalid_reason=%q", out.Conclusion.InvalidReason)
	}

	cases := listAll(t, st)
	if len(cases) != 1 {
		t.Fatalf("应归档 1 条案例，实为 %d", len(cases))
	}
	c := cases[0]
	// 拒收：根因不进案例字段，root_cause 阶段不算打通；结论原样留痕可审计。
	if c.RootCause != "" {
		t.Fatalf("不合格结论不得写入案例根因: %q", c.RootCause)
	}
	if strings.Contains(strings.Join(c.StagesCompleted, ","), incident.StageRootCause) {
		t.Fatalf("无证据引用的根因不得打通阶段: %v", c.StagesCompleted)
	}
	if c.Conclusion == nil || c.Conclusion.Valid {
		t.Fatalf("案例应留痕不合格结论: %+v", c.Conclusion)
	}
	if c.Conclusion.InvalidReason == "" {
		t.Fatal("留痕结论必须带 invalid_reason")
	}
	// 报告（叙述面）不受影响。
	if !strings.Contains(c.ExecutionRecord, "CPU 饱和") {
		t.Fatalf("执行记录应含报告: %s", c.ExecutionRecord)
	}
}

// 合格结论驱动案例字段：根因/建议动作并入案例，evidence 阶段并集，阶段重算。
func TestValidConclusionDrivesCaseExport(t *testing.T) {
	st := newCaseStore(t)
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		conclusionReply("## 结论\nOOM（ev_001）", "机器负载高", "内存耗尽触发 OOM Kill", []string{"ev_001"}),
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())
	cfg.caseStore = st

	if _, err := RunSessionByID(context.Background(), cfg, "sess-cc-case", "10.0.0.7", "机器负载高", nil); err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	cases := listAll(t, st)
	if len(cases) != 1 {
		t.Fatalf("案例数=%d", len(cases))
	}
	c := cases[0]
	if c.RootCause != "内存耗尽触发 OOM Kill" {
		t.Fatalf("合格结论根因应并入案例: %q", c.RootCause)
	}
	if !strings.Contains(c.Plan, "扩容内存") {
		t.Fatalf("建议动作应并入计划: %q", c.Plan)
	}
	if c.Conclusion == nil || !c.Conclusion.Valid {
		t.Fatalf("案例应携带合格结论: %+v", c.Conclusion)
	}
	// 根因有证据引用 → root_cause 阶段打通。
	if !strings.Contains(strings.Join(c.StagesCompleted, ","), incident.StageRootCause) {
		t.Fatalf("阶段=%v 应含 root_cause", c.StagesCompleted)
	}
}

// 模型未输出 conclusion：诚实占位（不编造根因）+ 计入可追溯率分母。
func TestConclusionMissingSynthesizedInvalid(t *testing.T) {
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"## 结论\n负载高"}`,
	}, &seen)
	cfg := diagTestRoot(llm.URL) // 证据阶段关闭（available 为空）

	before := TraceabilitySnapshot()
	out, err := RunSessionByID(context.Background(), cfg, "sess-cc-miss", "10.0.0.7", "负载高", nil)
	if err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	after := TraceabilitySnapshot()
	if out.Conclusion == nil {
		t.Fatal("必须给出占位结论（不静默缺失）")
	}
	if out.Conclusion.Valid || !strings.Contains(out.Conclusion.InvalidReason, "未输出") {
		t.Fatalf("占位结论应不合格: %+v", out.Conclusion)
	}
	if out.Conclusion.RootCause != "" {
		t.Fatal("占位结论不得编造根因")
	}
	if after.ConclusionsTotal != before.ConclusionsTotal+1 ||
		after.ConclusionsModelMissing != before.ConclusionsModelMissing+1 {
		t.Fatalf("可追溯率计数未更新: before=%+v after=%+v", before, after)
	}
}

// HTTP 面：GET 会话并列返回 conclusion；GET /v1/agent/traceability 出度量。
func TestHTTPSessionReturnsConclusionAndTraceability(t *testing.T) {
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		conclusionReply("## 结论\nOOM（ev_001）", "机器负载高", "内存耗尽触发 OOM Kill", []string{"ev_001"}),
	}, &seen)
	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())

	srv := NewHTTPServer(cfg)
	t.Cleanup(srv.store.Stop)
	t.Cleanup(func() { srv.cancelBase() })
	mux := http.NewServeMux()
	srv.Register(mux)

	before := TraceabilitySnapshot()

	// 创建会话（异步执行）。
	create := httptest.NewRequest(http.MethodPost, "/v1/agent/sessions",
		strings.NewReader(`{"ip":"10.0.0.7","q":"机器负载高"}`))
	cr := httptest.NewRecorder()
	srv.handleCreateSession(cr, create)
	if cr.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", cr.Code, cr.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(cr.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create resp: %s", cr.Body.String())
	}

	// 轮询至终态（scripted LLM 单轮，很快）。
	var sess Session
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, ok := srv.store.Get(created.ID)
		if ok && (s.Status == SessionSuccess || s.Status == SessionFailed) {
			sess = *s
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("会话未达终态: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sess.Status != SessionSuccess {
		t.Fatalf("status=%s err=%s", sess.Status, sess.Error)
	}
	if sess.Conclusion == nil || !sess.Conclusion.Valid {
		t.Fatalf("GET 会话应返回合格 conclusion: %+v", sess.Conclusion)
	}
	if sess.Report == "" {
		t.Fatal("自由报告仍应返回（叙述面保留）")
	}

	// traceability 端点：本会话计入分子/分母。
	after := TraceabilitySnapshot()
	if after.ConclusionsTotal != before.ConclusionsTotal+1 {
		t.Fatalf("traceability 分母未 +1: before=%+v after=%+v", before, after)
	}
	if after.ConclusionsCited != before.ConclusionsCited+1 {
		t.Fatalf("traceability 分子未 +1: before=%+v after=%+v", before, after)
	}
	get := httptest.NewRequest(http.MethodGet, "/v1/agent/traceability", nil)
	gr := httptest.NewRecorder()
	handleTraceability(gr, get)
	if gr.Code != http.StatusOK {
		t.Fatalf("traceability status=%d", gr.Code)
	}
	var stats TraceabilityStats
	if err := json.Unmarshal(gr.Body.Bytes(), &stats); err != nil {
		t.Fatalf("traceability 解析: %v body=%s", err, gr.Body.String())
	}
	if stats.ConclusionsTotal != after.ConclusionsTotal || stats.ConclusionsCited != after.ConclusionsCited {
		t.Fatalf("端点计数与快照不一致: %+v vs %+v", stats, after)
	}
	if stats.TraceabilityRate <= 0 || stats.TraceabilityRate > 1 {
		t.Fatalf("traceability_rate=%v 应在 (0,1]", stats.TraceabilityRate)
	}
}

func TestSessionRequiresObservedEvidenceAndIndependentVerification(t *testing.T) {
	ev := fakeEvidenceManage(t)
	for _, tc := range []struct {
		id, status, reference, reason string
		max                           int
	}{
		{"self", "verified", "ev_001", "独立复核", 4000},
		{"unsupported", "unverified", "ev_002", "有效观测", 4000},
		{"absent", "unverified", "ev_001", "未提供", -1},
		{"truncated", "unverified", "ev_001", "未提供", 40},
		{"not-received", "unverified", "ev_999", "会话外", 4000},
		{"missing", "", "", "未输出", 4000},
		{"refusal", "blocked", "ev_002", "", 4000},
	} {
		t.Run(tc.id, func(t *testing.T) {
			st := newCaseStore(t)
			var seen [][]ChatMessage
			response := map[string]any{"final_report": "测试回答，仅保留原文"}
			if tc.status != "" {
				response["conclusion"] = model.DiagnosisConclusion{
					Phenomenon: "负载", RootCause: "尚无独立结论", EvidenceIDs: []string{tc.reference}, Status: tc.status,
					SuggestedActions: []string{"草稿"}, Valid: true,
				}
			}
			wire, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			llm := scriptedLLM(t, []string{string(wire)}, &seen)
			cfg := diagTestRoot(llm.URL)
			if tc.max > 0 {
				cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{BaseURL: ev.URL, Token: "svc-token", MaxChars: tc.max}, ev.Client())
			}
			cfg.caseStore = st
			result, err := RunSessionByID(t.Context(), cfg, tc.id, "10.0.0.7", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			c := result.Conclusion
			if c == nil || c.Valid != (tc.reason == "") || !strings.Contains(c.InvalidReason, tc.reason) {
				t.Fatalf("expected %q, got %+v", tc.reason, c)
			}
			if tc.status == "" && (c.CitesEvidence() || len(result.EvidenceIDs) != 2) {
				t.Fatalf("confused available and cited observations %+v", result)
			}
			if tc.max < 4000 && len(result.EvidenceIDs) > 0 {
				t.Fatalf("hidden rows %v", result.EvidenceIDs)
			}
			rows := listAll(t, st)
			if len(rows) != 1 || rows[0].RootCause != "" || rows[0].Plan != "" || rows[0].Verification.Status != incident.VerifyUnverified ||
				strings.Contains(strings.Join(rows[0].EvidenceIDs, ","), "ev_999") {
				t.Fatalf("archive contamination %+v", rows)
			}
		})
	}
}
