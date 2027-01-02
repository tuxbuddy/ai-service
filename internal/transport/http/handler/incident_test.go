package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// testEnvelope API 统一信封（{"code","msg","data"}）。
type testEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func jsonBody(s string) *ut.Body {
	if s == "" {
		return nil
	}
	return &ut.Body{Body: strings.NewReader(s), Len: len(s)}
}

func newIncidentStore(t *testing.T) *incident.Store {
	t.Helper()
	s, err := incident.OpenSQLite(filepath.Join(t.TempDir(), "cases.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// newIncidentEngine 构造只挂案例路由的 Hertz 实例（不监听端口）。
func newIncidentEngine(t *testing.T, deps *IncidentDeps) *server.Hertz {
	t.Helper()
	h := server.New()
	RegisterIncident(h, deps)
	return h
}

func decodeEnv(t *testing.T, body []byte) testEnvelope {
	t.Helper()
	var env testEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("解析信封失败: %v (%s)", err, string(body))
	}
	return env
}

// fakeManageTask 按 manage-service handler 形态锚定的诊断任务详情：
// 内联证据同时携带 records[].evidence_id 与 evidence_ids[] 两种形态。
func fakeManageTask(t *testing.T, id, status string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/diagnosis-tasks/"+id {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"not found","data":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"task":{` +
			`"id":` + id + `,"project_id":3,"agent_id":7,"resource_id":"res_a",` +
			`"template":"cpu_profile","status":"` + status + `","duration_sec":60,` +
			`"summary":"机器 CPU 持续打满，业务接口超时",` +
			`"message":"on-cpu 采样完成",` +
			`"evidence":{"records":[{"evidence_id":"ev_001"},{"evidence_id":"ev_002"}],` +
			`"evidence_ids":["ev_003"]},` +
			`"artifact":{"artifact_id":9,"sha256":"abc","bytes":1,"ttl_hours":72,` +
			`"download_path":"/api/v1/artifacts/9/download"},` +
			`"actual_runtime_ms":59000,` +
			`"created_at":"2026-12-13T00:00:00Z"}}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// 判据 1：端到端诊断导出完整案例——全部 evidence_id 端到端保持、任务互引、
// 项目归属正确；导出走 upsert（重复导出不产生第二行）。
func TestExportCaseFromManageTaskEndToEnd(t *testing.T) {
	store := newIncidentStore(t)
	manage := fakeManageTask(t, "12", "succeeded")
	h := newIncidentEngine(t, &IncidentDeps{
		Cases:  store,
		Probes: probes.NewClient(manage.URL, "", nil),
	})

	rec := ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/12/export-case",
		jsonBody(`{"tags":["cpu"],"runbook_ref":"runbook-cpu-saturation"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	if env.Code != 0 {
		t.Fatalf("业务码非 0: %+v", env)
	}
	var data struct {
		Case   *incident.Case `json:"case"`
		Source string         `json:"source"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("解析 data: %v", err)
	}
	c := data.Case
	if c == nil {
		t.Fatal("响应缺 case")
	}
	if data.Source != srcManage {
		t.Fatalf("source=%q want manage", data.Source)
	}
	// 判据 1 核心：全部 evidence_id 端到端保持（两种契约形态合并）。
	wantEv := map[string]bool{"ev_001": true, "ev_002": true, "ev_003": true}
	if len(c.EvidenceIDs) != 3 {
		t.Fatalf("evidence_ids=%v want 3 条", c.EvidenceIDs)
	}
	for _, id := range c.EvidenceIDs {
		if !wantEv[id] {
			t.Fatalf("意外 evidence_id %q: %v", id, c.EvidenceIDs)
		}
	}
	if c.ProjectID != 3 {
		t.Fatalf("project_id=%d want 3", c.ProjectID)
	}
	if len(c.TaskIDs) != 1 || c.TaskIDs[0] != "12" {
		t.Fatalf("task_ids=%v", c.TaskIDs)
	}
	if c.SourceType != incident.SourceManageTask || c.SourceID != "12" {
		t.Fatalf("source=%s/%s", c.SourceType, c.SourceID)
	}
	if c.Verification.Status != incident.VerifyUnverified {
		t.Fatalf("成功任务导出应 unverified: %s", c.Verification.Status)
	}
	if c.RunbookRef != "runbook-cpu-saturation" {
		t.Fatalf("runbook_ref=%q", c.RunbookRef)
	}
	// 阶段诚实：phenomenon/evidence/execution 打通，root_cause/plan/verification 未打通。
	for _, st := range []string{incident.StagePhenomenon, incident.StageEvidence, incident.StageExecution} {
		if !stageIn(c, st) {
			t.Fatalf("阶段 %s 应打通: %v", st, c.StagesCompleted)
		}
	}
	if !c.Partial {
		t.Fatal("未复核案例 partial 必须 true")
	}

	// 详情读取（项目作用域）：本项目可见、他项目按 404。
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/"+c.ID+"?project_id=3", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/"+c.ID+"?project_id=4", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("跨项目读应 404: %d", rec.Code)
	}

	// 重复导出：upsert 同 source，仍只有一行。
	rec = ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/12/export-case", jsonBody(`{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-export status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, total, err := store.List(context.Background(), incident.ListFilter{})
	if err != nil || total != 1 {
		t.Fatalf("重复导出应幂等: total=%d err=%v", total, err)
	}
}

func stageIn(c *incident.Case, stage string) bool {
	for _, s := range c.StagesCompleted {
		if s == stage {
			return true
		}
	}
	return false
}

// 未到终态的任务不可导出（409），不产生半截案例。
func TestExportCaseNotFinishedConflict(t *testing.T) {
	store := newIncidentStore(t)
	manage := fakeManageTask(t, "13", "pending")
	h := newIncidentEngine(t, &IncidentDeps{
		Cases:  store,
		Probes: probes.NewClient(manage.URL, "", nil),
	})
	rec := ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/13/export-case", jsonBody(`{}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("pending 任务应 409: %d body=%s", rec.Code, rec.Body.String())
	}
	_, total, err := store.List(context.Background(), incident.ListFilter{})
	if err != nil || total != 0 {
		t.Fatalf("409 不应落库: total=%d err=%v", total, err)
	}
}

// 判据 2 端点：q 检索相似案例 + tags 过滤 + 项目作用域。
func TestIncidentCaseSearchEndpoint(t *testing.T) {
	store := newIncidentStore(t)
	ctx := t.Context()
	similar := &incident.Case{
		ProjectID:  3,
		Title:      "磁盘 iowait 飙高",
		Phenomenon: "写延迟飙升，iowait 95%",
		Tags:       []string{"io"},
		Verification: incident.Verification{
			Status: incident.VerifyVerified, Conclusion: "换盘恢复",
		},
	}
	if err := store.Create(ctx, similar); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := store.Create(ctx, &incident.Case{
		ProjectID:    4,
		Title:        "网络重传抖动",
		Phenomenon:   "tcp_retrans 激增",
		Tags:         []string{"net"},
		Verification: incident.Verification{Status: incident.VerifyUnverified},
	}); err != nil {
		t.Fatalf("seed2: %v", err)
	}
	h := newIncidentEngine(t, &IncidentDeps{Cases: store})

	// q 命中相似案例。
	rec := ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/search?q=iowait%20%E7%A3%81%E7%9B%98&limit=5", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	var data struct {
		Cases []*incident.Case `json:"cases"`
		Count int              `json:"count"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if data.Count != 1 || data.Cases[0].ID != similar.ID {
		t.Fatalf("应命中相似案例: count=%d %+v", data.Count, data.Cases)
	}

	// 项目作用域：project_id=4 下检索不到 project 3 的案例。
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/search?q=iowait&project_id=4", nil)
	env = decodeEnv(t, rec.Body.Bytes())
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if data.Count != 0 {
		t.Fatalf("作用域应过滤: %+v", data.Cases)
	}

	// tags 过滤。
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/search?tags=net", nil)
	env = decodeEnv(t, rec.Body.Bytes())
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if data.Count != 1 || data.Cases[0].Title != "网络重传抖动" {
		t.Fatalf("tags 过滤错误: %+v", data.Cases)
	}
}

// 手工创建 → 局部更新（复核标 verified）→ 阶段随字段重算。
func TestIncidentCaseManualCreateAndUpdate(t *testing.T) {
	store := newIncidentStore(t)
	h := newIncidentEngine(t, &IncidentDeps{Cases: store})

	rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/incident-cases",
		jsonBody(`{"title":"手工案例","project_id":7,`+
			`"phenomenon":"服务 502 激增","evidence_ids":["ev_001"],`+
			`"verification_status":"unverified"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	var data struct {
		Case *incident.Case `json:"case"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || data.Case == nil {
		t.Fatalf("parse: %v %+v", err, data)
	}
	c := data.Case
	if c.SourceType != incident.SourceManual || c.ProjectID != 7 || !c.Partial {
		t.Fatalf("创建字段错误: %+v", c)
	}

	// 缺 title 拒绝（400）。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/incident-cases",
		jsonBody(`{"phenomenon":"x"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 title 应 400: %d", rec.Code)
	}

	// 复核：补根因 + 标 verified。
	rec = ut.PerformRequest(h.Engine, http.MethodPut,
		"/api/v1/incident-cases/"+c.ID,
		jsonBody(`{"root_cause":"上游网关连接池耗尽",`+
			`"verification_status":"verified","verification_conclusion":"扩容后恢复"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	env = decodeEnv(t, rec.Body.Bytes())
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := data.Case
	if got.RootCause == "" || got.Verification.Status != incident.VerifyVerified {
		t.Fatalf("更新未生效: %+v", got)
	}
	if !stageIn(got, incident.StageRootCause) || !stageIn(got, incident.StageVerification) {
		t.Fatalf("阶段未重算: %v", got.StagesCompleted)
	}
	if !stageIn(got, incident.StageEvidence) || !stageIn(got, incident.StagePhenomenon) {
		t.Fatalf("既有阶段丢失: %v", got.StagesCompleted)
	}

	// 非法验证状态 400。
	rec = ut.PerformRequest(h.Engine, http.MethodPut,
		"/api/v1/incident-cases/"+c.ID,
		jsonBody(`{"verification_status":"maybe"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法状态应 400: %d", rec.Code)
	}

	// 列表按项目过滤。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/incident-cases?project_id=7", nil)
	env = decodeEnv(t, rec.Body.Bytes())
	var list struct {
		Cases []*incident.Case `json:"cases"`
		Total int64            `json:"total"`
	}
	if err := json.Unmarshal(env.Data, &list); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if list.Total != 1 || len(list.Cases) != 1 {
		t.Fatalf("列表过滤错误: total=%d", list.Total)
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/incident-cases?project_id=8", nil)
	env = decodeEnv(t, rec.Body.Bytes())
	if err := json.Unmarshal(env.Data, &list); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if list.Total != 0 {
		t.Fatalf("错项目应为空: total=%d", list.Total)
	}
}

// 能力关闭：无仓储时接口回 503（不伪装成功）。
func TestIncidentRoutesDisabledWithoutStore(t *testing.T) {
	h := newIncidentEngine(t, &IncidentDeps{})
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/diagnosis-tasks/1/export-case", `{}`},
		{http.MethodPost, "/api/v1/incident-cases", `{}`},
		{http.MethodGet, "/api/v1/incident-cases", ""},
		{http.MethodGet, "/api/v1/incident-cases/search?q=x", ""},
		{http.MethodGet, "/api/v1/incident-cases/case_1", ""},
		{http.MethodPut, "/api/v1/incident-cases/case_1", `{}`},
	} {
		rec := ut.PerformRequest(h.Engine, tc.method, tc.path, jsonBody(tc.body))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status=%d want 503", tc.method, tc.path, rec.Code)
		}
	}
}

// 从 ai-service 自有诊断面导出（判据 1 补充）：auto 探测非数字 id → diagagent
// 会话（evidence_ids/task_ids 端到端）；显式 source=diaglite → 任务（无内联
// 证据则 evidence 阶段如实留空）；running 会话 409。
func TestExportCaseFromOwnDiagSources(t *testing.T) {
	store := newIncidentStore(t)

	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/sessions/sess42":
			_, _ = w.Write([]byte(`{"id":"sess42","ip":"10.0.0.7","q":"磁盘 iowait 高",` +
				`"status":"success","report":"## 结论\n队列饱和",` +
				`"evidence_ids":["ev_001","ev_002"],"task_ids":["t-9"]}`))
		case "/v1/agent/sessions/sess-run":
			_, _ = w.Write([]byte(`{"id":"sess-run","ip":"10.0.0.7","q":"q","status":"running"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(agent.Close)
	lite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tasks/t-9" {
			_, _ = w.Write([]byte(`{"id":"t-9","ip":"10.0.0.7","status":"success",` +
				`"preset_id":"io_quick","title":"io 检查","output":"await ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(lite.Close)

	diag := tools.NewDiagClient(&conf.DiagConfig{
		DiagagentBaseURL: agent.URL,
		DiagliteBaseURL:  lite.URL,
	})
	h := newIncidentEngine(t, &IncidentDeps{Cases: store, Diag: diag})

	// auto：非数字 id 优先命中 diagagent 会话。
	rec := ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/sess42/export-case", jsonBody(`{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("session export status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	var data struct {
		Case   *incident.Case `json:"case"`
		Source string         `json:"source"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := data.Case
	if data.Source != srcDiagAgent || c == nil {
		t.Fatalf("source=%q case=%+v", data.Source, c)
	}
	if strings.Join(c.EvidenceIDs, ",") != "ev_001,ev_002" {
		t.Fatalf("会话 evidence_ids 未端到端: %v", c.EvidenceIDs)
	}
	if len(c.TaskIDs) != 1 || c.TaskIDs[0] != "t-9" {
		t.Fatalf("task_ids=%v", c.TaskIDs)
	}
	if c.SessionID != "sess42" || c.SourceType != incident.SourceDiagSession {
		t.Fatalf("session/source 错误: %s/%s", c.SessionID, c.SourceType)
	}
	if c.Verification.Status != incident.VerifyUnverified {
		t.Fatalf("成功会话导出应 unverified: %s", c.Verification.Status)
	}

	// 显式 diaglite 任务导出：无内联证据 → evidence 阶段不计入（不编造）。
	rec = ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/t-9/export-case", jsonBody(`{"source":"diaglite"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("lite export status=%d body=%s", rec.Code, rec.Body.String())
	}
	env = decodeEnv(t, rec.Body.Bytes())
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if data.Source != srcDiaglite || data.Case.SourceType != incident.SourceDiagliteTask {
		t.Fatalf("source=%q type=%s", data.Source, data.Case.SourceType)
	}
	if len(data.Case.EvidenceIDs) != 0 {
		t.Fatalf("diaglite 无内联证据，不得编造: %v", data.Case.EvidenceIDs)
	}
	for _, st := range []string{incident.StagePhenomenon, incident.StageExecution} {
		if !stageIn(data.Case, st) {
			t.Fatalf("阶段 %s 应打通: %v", st, data.Case.StagesCompleted)
		}
	}
	if stageIn(data.Case, incident.StageEvidence) {
		t.Fatal("无证据不得计入 evidence 阶段")
	}

	// running 会话不可导出（409）。
	rec = ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/diagnosis-tasks/sess-run/export-case", jsonBody(`{}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("running 会话应 409: %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRemediationArchiveScopedAndIdempotent(t *testing.T) {
	token := strings.Repeat("x", 48)
	t.Setenv("REMEDIATION_CASE_TOKEN", token)
	store := newIncidentStore(t)
	deps := &IncidentDeps{Cases: store}
	h := newIncidentEngine(t, deps)
	const path = "/api/v1/incident-cases/remediation"
	input := `{"project_id":7,"plan_id":24,"run_id":3,"diagnosis_task_id":42,"evidence_ids":["diag-42","patch-verify-hash","patch-assess-hash"],"targets":2,"verified":2,"status":"succeeded"}`
	post := func(key, body string) (int, []byte) {
		r := ut.PerformRequest(h.Engine, http.MethodPost, path, jsonBody(body), ut.Header{Key: "Authorization", Value: "Bearer " + key})
		return r.Code, r.Body.Bytes()
	}
	if code, _ := post("user-token", input); code != 403 {
		t.Fatal("accepted interactive token", code)
	}
	if code, _ := post(token, `{}`); code != 400 {
		t.Fatal("accepted missing fields", code)
	}
	var id string
	for range 2 {
		code, body := post(token, input)
		if code != 200 {
			t.Fatalf("archive: %d %s", code, body)
		}
		env := decodeEnv(t, body)
		var result struct {
			ID string `json:"case_id"`
		}
		if err := json.Unmarshal(env.Data, &result); err != nil || result.ID == "" || id != "" && id != result.ID {
			t.Fatalf("idempotency %s %v", body, err)
		}
		id = result.ID
	}
	project := uint64(7)
	rows, n, err := store.List(t.Context(), incident.ListFilter{ProjectID: &project, IncludeRemediation: true})
	if err != nil || n != 1 || rows[0].Verification.Status != incident.VerifyVerified || !rows[0].Partial || len(rows[0].EvidenceIDs) != 3 || len(rows[0].TaskIDs) != 1 {
		t.Fatal("archive mismatch", rows, err)
	}
	if _, n, err := store.List(t.Context(), incident.ListFilter{}); err != nil || n != 0 {
		t.Fatal("unscoped list disclosed archive")
	}
	result := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/incident-cases/"+id+"?project_id=7", nil)
	if result.Code != 404 {
		t.Fatal("scope query alone disclosed case", result.Code)
	}
	result = ut.PerformRequest(h.Engine, http.MethodPut, "/api/v1/incident-cases/"+id, jsonBody(`{"project_id":8}`))
	if result.Code != 404 {
		t.Fatal("modified verified record")
	}
	incomplete := strings.Replace(strings.Replace(input, `"plan_id":24`, `"plan_id":25`, 1), `"verified":2`, `"verified":1,"unknown":1`, 1)
	if code, _ := post(token, incomplete); code != 200 {
		t.Fatal("unable to store inconclusive record", code)
	}
	rows, n, err = store.List(t.Context(), incident.ListFilter{ProjectID: &project, IncludeRemediation: true})
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	for _, r := range rows {
		if r.ID != id && r.Verification.Status != incident.VerifyUnverified {
			t.Fatal("missing proof marked as verified")
		}
	}
}
