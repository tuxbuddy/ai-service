package diagagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

// newCaseStore 空案例库（归档断言用；与 cases_test 的预置库区分）。
func newCaseStore(t *testing.T) *incident.Store {
	t.Helper()
	st, err := incident.OpenSQLite(filepath.Join(t.TempDir(), "cases.db"))
	if err != nil {
		t.Fatalf("open case store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func listAll(t *testing.T, st *incident.Store) []*incident.Case {
	t.Helper()
	cases, _, err := st.List(context.Background(), incident.ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return cases
}

// fakeDiaglite 诊断任务假上游：catalog + 创建任务 + 查询终态。
func fakeDiaglite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/catalog", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"preset_quick_ref":[{"id":"system_quick","name":"系统快检","category":"system"}]}`))
	})
	mux.HandleFunc("POST /v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"t-42","status":"pending"}`))
	})
	mux.HandleFunc("GET /v1/tasks/t-42", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"t-42","ip":"10.0.0.7","status":"success","exit_code":0,` +
			`"output":"loadavg ok","preset_id":"system_quick"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// 成功会话自动归档：现象/证据（evidence_id 端到端）/执行记录/验证初值
// unverified + 阶段诚实标注（root_cause/plan/verification 未打通 → partial）。
func TestArchiveOnSessionSuccess(t *testing.T) {
	st := newCaseStore(t)
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"证据已足够","tool_calls":[],"final_report":"## 结论\nOOM 2 次（ev_001）"}`,
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())
	cfg.caseStore = st

	out, err := RunSessionByID(context.Background(), cfg, "sess-ok-1", "10.0.0.7", "机器负载高", nil)
	if err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	// outcome 回传元数据（会话落库 / 导出端到端用）。
	if len(out.EvidenceIDs) != 2 {
		t.Fatalf("EvidenceIDs=%v want [ev_001 ev_002]", out.EvidenceIDs)
	}

	cases := listAll(t, st)
	if len(cases) != 1 {
		t.Fatalf("应归档 1 条案例，实为 %d", len(cases))
	}
	c := cases[0]
	if c.SourceType != incident.SourceDiagSession || c.SourceID != "sess-ok-1" {
		t.Fatalf("source=%s/%s", c.SourceType, c.SourceID)
	}
	if c.SessionID != "sess-ok-1" {
		t.Fatalf("session_id=%s", c.SessionID)
	}
	if strings.Join(c.EvidenceIDs, ",") != "ev_001,ev_002" {
		t.Fatalf("evidence_ids=%v", c.EvidenceIDs)
	}
	if c.Verification.Status != incident.VerifyUnverified {
		t.Fatalf("成功会话初值应 unverified: %s", c.Verification.Status)
	}
	if !strings.Contains(c.Phenomenon, "10.0.0.7") || !strings.Contains(c.Phenomenon, "机器负载高") {
		t.Fatalf("现象应来自 prompt: %s", c.Phenomenon)
	}
	if !strings.Contains(c.ExecutionRecord, "ev_001") {
		t.Fatalf("执行记录应含报告: %s", c.ExecutionRecord)
	}
	for _, st := range []string{incident.StagePhenomenon, incident.StageEvidence, incident.StageExecution} {
		if !strings.Contains(strings.Join(c.StagesCompleted, ","), st) {
			t.Fatalf("阶段 %s 应打通: %v", st, c.StagesCompleted)
		}
	}
	if !c.Partial {
		t.Fatal("未复核草稿 partial 必须 true")
	}
	if len(c.Tags) == 0 || c.Tags[0] != "diagagent" {
		t.Fatalf("tags=%v", c.Tags)
	}

	// 幂等：同会话再归档仍是 1 行（upsert by source）。
	if _, err := RunSessionByID(context.Background(), cfg, "sess-ok-1", "10.0.0.7", "机器负载高", nil); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := listAll(t, st); len(got) != 1 {
		t.Fatalf("重复归档应幂等，实为 %d 行", len(got))
	}
}

// 失败会话（max_rounds 未收敛）如实归档：verification=failed + 结论带错误，
// 未打通阶段（root_cause/plan/verification）不计入，partial=true——失败案例
// 不静默丢弃，也不伪装成完整链。
func TestArchiveFailedSessionHonestStages(t *testing.T) {
	st := newCaseStore(t)
	evSrv := fakeEvidenceManage(t)
	// 每轮都输出无法解析的 JSON → 打满 max_rounds（diagTestRoot=3）报错。
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{"这不是 JSON"}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{BaseURL: evSrv.URL}, evSrv.Client())
	cfg.caseStore = st

	out, err := RunSessionByID(context.Background(), cfg, "sess-fail-1", "10.0.0.7", "延迟高", nil)
	if err == nil {
		t.Fatal("max_rounds 未收敛必须返回错误")
	}
	if out.Report != "" {
		t.Fatalf("失败会话不应有报告: %q", out.Report)
	}

	cases := listAll(t, st)
	if len(cases) != 1 {
		t.Fatalf("失败案例也必须归档，实为 %d 条", len(cases))
	}
	c := cases[0]
	if c.Verification.Status != incident.VerifyFailed {
		t.Fatalf("失败会话 verification 应 failed: %s", c.Verification.Status)
	}
	if !strings.Contains(c.Verification.Conclusion, "max_rounds") {
		t.Fatalf("结论应携带失败原因: %q", c.Verification.Conclusion)
	}
	stages := strings.Join(c.StagesCompleted, ",")
	if !strings.Contains(stages, incident.StagePhenomenon) || !strings.Contains(stages, incident.StageEvidence) {
		t.Fatalf("已打通阶段应保留: %v", c.StagesCompleted)
	}
	for _, unbuilt := range []string{incident.StageRootCause, incident.StagePlan, incident.StageVerification} {
		if strings.Contains(stages, unbuilt) {
			t.Fatalf("未打通阶段 %s 不得计入: %v", unbuilt, c.StagesCompleted)
		}
	}
	if !c.Partial {
		t.Fatal("失败案例 partial 必须 true")
	}
}

// 工具调用留痕进执行记录：task_ids 互引 + tools 明细（plan/execution 沉淀）。
func TestArchiveCapturesToolCalls(t *testing.T) {
	st := newCaseStore(t)
	dl := fakeDiaglite(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"先跑检查","tool_calls":[{"name":"run_preset","arguments":{"preset":"system_quick"}}],"final_report":""}`,
		`{"reasoning":"够了","tool_calls":[],"final_report":"## 结论\n负载正常"}`,
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.Diaglite.BaseURL = dl.URL
	cfg.caseStore = st

	out, err := RunSessionByID(context.Background(), cfg, "sess-tool-1", "10.0.0.7", "看下负载", nil)
	if err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	if len(out.TaskIDs) != 1 || out.TaskIDs[0] != "t-42" {
		t.Fatalf("TaskIDs=%v", out.TaskIDs)
	}

	cases := listAll(t, st)
	if len(cases) != 1 {
		t.Fatalf("应归档 1 条，实为 %d", len(cases))
	}
	c := cases[0]
	if len(c.TaskIDs) != 1 || c.TaskIDs[0] != "t-42" {
		t.Fatalf("案例 task_ids 应互引诊断任务: %v", c.TaskIDs)
	}
	if !strings.Contains(c.ExecutionRecord, `"tools"`) ||
		!strings.Contains(c.ExecutionRecord, "run_preset") {
		t.Fatalf("执行记录缺工具留痕: %s", c.ExecutionRecord)
	}
}

// 归档开关关闭（DIAG_CASE_AUTO_ARCHIVE=false）：不落库，会话不受影响。
func TestArchiveDisabled(t *testing.T) {
	st := newCaseStore(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"ok"}`,
	}, &seen)
	cfg := diagTestRoot(llm.URL)
	cfg.caseStore = st
	off := false
	cfg.Cases.AutoArchive = &off

	if _, err := RunSessionByID(context.Background(), cfg, "sess-off-1", "10.0.0.7", "q", nil); err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	if got := listAll(t, st); len(got) != 0 {
		t.Fatalf("开关关闭不应归档: %d 条", len(got))
	}
}
