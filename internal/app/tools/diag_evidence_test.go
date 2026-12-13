package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/oagentkit/guardx/invoke"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// fakeManagerForEvidence 按真实 manage-service handler 形态锚定：
// quick-search / bpf 双路 / diagnosis-templates / 创建与查询诊断任务。
type fakeManagerForEvidence struct {
	srv *httptest.Server

	created int // 创建诊断任务计数（白名单违规不得触达控制面）
	auth    string

	quick     http.HandlerFunc
	events    http.HandlerFunc
	hist      http.HandlerFunc
	templates http.HandlerFunc
	create    http.HandlerFunc
	getTask   http.HandlerFunc
	cancel    http.HandlerFunc
}

func newFakeManagerForEvidence(t *testing.T) *fakeManagerForEvidence {
	t.Helper()
	f := &fakeManagerForEvidence{}
	f.quick = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":7,"ip":"10.0.0.7","hostname":"node-a","project_id":3}]}}`))
	}
	f.events = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[` +
			`{"id":1,"event_id":"fp-oom","agent_id":7,"resource_id":"res_node_a","kind":"memory.oom",` +
			`"severity":"critical","value":3,"unit":"count","labels":"","payload_json":"",` +
			`"quality":"valid","observed_at":"2026-12-13T00:00:05Z","ingested_at":"2026-12-13T00:00:06Z"},` +
			`{"id":2,"event_id":"fp-btf","agent_id":7,"resource_id":"","kind":"blockio.latency",` +
			`"severity":"info","value":0,"unit":"microseconds","labels":"","payload_json":"",` +
			`"quality":"unsupported","reason":"节点缺 BTF","observed_at":"2026-12-13T00:00:04Z","ingested_at":"2026-12-13T00:00:06Z"}]}}`))
	}
	f.hist = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"kind":"sched.runqlat",` +
			`"unit":"nanoseconds","sample_count":2,"total_count":600,"p50":120,"p95":800,"p99":1500}]}}`))
	}
	f.templates = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[` +
			`{"Name":"cpu_profile","Description":"On-CPU 火焰图","RiskLevel":"medium",` +
			`"RequiredCapability":"ebpf.oncpu","DefaultDurationSec":60,"MaxDurationSec":600,"ProducesArtifact":true}]}}`))
	}
	f.create = func(w http.ResponseWriter, r *http.Request) {
		f.created++
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"task":{"id":12,"project_id":3,` +
			`"agent_id":7,"template":"cpu_profile","status":"pending","duration_sec":60,` +
			`"created_at":"2026-12-13T00:00:00Z"}}}`))
	}
	f.getTask = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"task":{"id":12,"project_id":3,` +
			`"agent_id":7,"template":"cpu_profile","status":"succeeded","duration_sec":60,` +
			`"artifact":{"artifact_id":9,"sha256":"abc","bytes":1,"ttl_hours":72,` +
			`"download_path":"/api/v1/artifacts/9/download"},"created_at":"2026-12-13T00:00:00Z"}}}`))
	}
	f.cancel = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"task":{"id":12,"status":"canceled","created_at":"2026-12-13T00:00:00Z"}}}`))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) { f.quick(w, r) })
	mux.HandleFunc("/api/v1/projects/3/bpf/kernel-events", func(w http.ResponseWriter, r *http.Request) { f.events(w, r) })
	mux.HandleFunc("/api/v1/projects/3/bpf/histograms", func(w http.ResponseWriter, r *http.Request) { f.hist(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-templates", func(w http.ResponseWriter, r *http.Request) { f.templates(w, r) })
	mux.HandleFunc("/api/v1/projects/3/diagnosis-tasks", func(w http.ResponseWriter, r *http.Request) { f.create(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-tasks/12", func(w http.ResponseWriter, r *http.Request) { f.getTask(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-tasks/12/cancel", func(w http.ResponseWriter, r *http.Request) { f.cancel(w, r) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func evidenceRegistry(t *testing.T, f *fakeManagerForEvidence, records *[]invoke.Record) *Registry {
	t.Helper()
	t.Setenv(EnvDiagEvidenceBaseURL, f.srv.URL)
	reg := NewRegistry()
	if records != nil {
		reg.SetRecorder(func(rec invoke.Record) { *records = append(*records, rec) })
	}
	if !RegisterDiagEvidenceTools(reg, &conf.DiagConfig{DiagagentBaseURL: "http://127.0.0.1:8788"}) {
		t.Fatal("门禁满足时应注册")
	}
	return reg
}

// 注册门禁：DIAG_EVIDENCE_BASE_URL 未设置或诊断面未启用时不注册。
func TestRegisterDiagEvidenceToolsGating(t *testing.T) {
	t.Setenv(EnvDiagEvidenceBaseURL, "")
	reg := NewRegistry()
	if RegisterDiagEvidenceTools(reg, &conf.DiagConfig{DiagagentBaseURL: "http://x"}) {
		t.Fatal("env 未设置不应注册")
	}
	t.Setenv(EnvDiagEvidenceBaseURL, "http://127.0.0.1:1")
	if RegisterDiagEvidenceTools(reg, &conf.DiagConfig{}) {
		t.Fatal("DiagagentBaseURL 未配置不应注册（与 diag 工具组同门禁）")
	}
	if RegisterDiagEvidenceTools(reg, nil) {
		t.Fatal("cfg=nil 不应注册")
	}
	if RegisterDiagEvidenceTools(nil, &conf.DiagConfig{DiagagentBaseURL: "http://x"}) {
		t.Fatal("registry=nil 不应注册")
	}
}

// collect_kernel_evidence：全链路（解析 IP → 双路拉取 → 契约回包），
// 用户 JWT 转发，quality 图例随包，guardx/invoke 审计恰好一条。
func TestCollectKernelEvidenceToolViaRegistry(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	var records []invoke.Record
	reg := evidenceRegistry(t, f, &records)

	out, err := reg.Execute(context.Background(), "collect_kernel_evidence",
		json.RawMessage(`{"ip":"10.0.0.7","window_minutes":15}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(out, "ev_001") || !strings.Contains(out, `"quality":"valid"`) {
		t.Fatalf("回包缺契约记录: %s", out)
	}
	if !strings.Contains(out, "unsupported") || !strings.Contains(out, "节点缺 BTF") {
		t.Fatalf("降级证据必须原样呈现（不静默丢弃）: %s", out)
	}
	if !strings.Contains(out, "quality_legend") || !strings.Contains(out, "p95") {
		t.Fatalf("回包缺质量图例/分布: %s", out)
	}
	if f.auth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", f.auth)
	}
	if len(records) != 1 {
		t.Fatalf("guardx/invoke 审计=%d want 1", len(records))
	}
	rec := records[0]
	if rec.Call.Name != "collect_kernel_evidence" || !rec.Allowed {
		t.Fatalf("审计记录错误: %+v", rec)
	}
}

// 工具目录：五个工具全部注册且名字稳定。
func TestDiagEvidenceToolCatalog(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)
	want := []string{
		"collect_kernel_evidence",
		"manage_list_diagnosis_templates",
		"manage_start_kernel_diagnostic",
		"manage_get_kernel_diagnostic",
		"manage_cancel_kernel_diagnostic",
	}
	names := reg.Names()
	for _, w := range want {
		found := false
		for _, n := range names {
			if n == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("工具 %s 未注册: %v", w, names)
		}
	}
	// OpenAI 目录导出带 enum 白名单。
	for _, def := range reg.ToOpenAIFormat() {
		if def.Function.Name == "manage_start_kernel_diagnostic" &&
			!strings.Contains(string(def.Function.Parameters), "cpu_profile") {
			t.Fatalf("start 工具 schema 缺模板白名单: %s", def.Function.Parameters)
		}
	}
}

// 风险分级：发起探针 NeedsConfirm=true（确认流入口），其余只读/保护性操作不拦。
func TestStartKernelDiagnosticNeedsConfirm(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)
	tool, ok := reg.Get("manage_start_kernel_diagnostic")
	if !ok {
		t.Fatal("start 工具未注册")
	}
	nc, ok := tool.(interface{ NeedsConfirm(json.RawMessage) bool })
	if !ok {
		t.Fatal("start 工具必须自报 NeedsConfirm（permgate AlwaysAsk 入口）")
	}
	if !nc.NeedsConfirm(nil) {
		t.Fatal("发起探针必须要求用户确认")
	}
	for _, name := range []string{"collect_kernel_evidence", "manage_get_kernel_diagnostic",
		"manage_cancel_kernel_diagnostic", "manage_list_diagnosis_templates"} {
		if t2, ok := reg.Get(name); ok {
			if nc2, ok := t2.(interface{ NeedsConfirm(json.RawMessage) bool }); ok && nc2.NeedsConfirm(nil) {
				t.Fatalf("%s 不应要求逐次确认（只读/保护性操作）", name)
			}
		}
	}
}

// 发起探针：白名单外模板在客户端预校验拒绝，控制面零调用；
// 白名单内模板经确认后下发 approved=true 并转发 JWT。
func TestStartKernelDiagnosticWhitelistAndApproved(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	var records []invoke.Record
	reg := evidenceRegistry(t, f, &records)

	// 非白名单模板：客户端拒绝，控制面零调用。
	if _, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"free_bpf","ip":"10.0.0.7"}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"}); err == nil {
		t.Fatal("非白名单模板必须被拒")
	}
	if f.created != 0 {
		t.Fatalf("被拒请求不应触达控制面: created=%d", f.created)
	}

	// 超上限时长：客户端拒绝（禁止常驻探针）。
	if _, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"cpu_profile","ip":"10.0.0.7","duration_sec":9999}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"}); err == nil {
		t.Fatal("超上限时长必须被拒")
	}
	if f.created != 0 {
		t.Fatalf("超时请求不应触达控制面: created=%d", f.created)
	}

	// 合法请求（用户确认后的执行链）：approved=true 下发。
	out, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"cpu_profile","ip":"10.0.0.7","duration_sec":60,"params":{"pid":1234}}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if f.created != 1 || f.auth != "Bearer user-jwt" {
		t.Fatalf("created=%d auth=%q", f.created, f.auth)
	}
	if !strings.Contains(out, `"status":"pending"`) || !strings.Contains(out, "manage_get_kernel_diagnostic") {
		t.Fatalf("回包缺任务视图/后续指引: %s", out)
	}
	// 每次调用（放行与拒绝）各产出恰好一条审计。
	if len(records) != 3 {
		t.Fatalf("guardx/invoke 审计=%d want 3（含两次拒绝）", len(records))
	}
}

// get/cancel：任务详情带制品引用与提示；取消走保护性通道。
func TestGetAndCancelKernelDiagnostic(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)
	ctx := context.Background()
	tctx := &ToolContext{RawJWT: "user-jwt", ProjectID: "3"}

	out, err := reg.Execute(ctx, "manage_get_kernel_diagnostic",
		json.RawMessage(`{"task_id":12}`), tctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(out, "download_path") || !strings.Contains(out, "TTL") {
		t.Fatalf("get 回包缺制品引用/TTL 提示: %s", out)
	}
	if f.auth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", f.auth)
	}

	out, err = reg.Execute(ctx, "manage_cancel_kernel_diagnostic",
		json.RawMessage(`{"task_id":12}`), tctx)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !strings.Contains(out, `"canceled"`) || !strings.Contains(out, "unload_confirmed") {
		t.Fatalf("cancel 回包缺卸载闭环说明: %s", out)
	}

	// 参数校验：task_id 缺失直接拒绝（零上游调用已由 f.created 之外的路径保证）。
	if _, err := reg.Execute(ctx, "manage_get_kernel_diagnostic", json.RawMessage(`{}`), tctx); err == nil {
		t.Fatal("task_id 缺失必须被拒")
	}
}

// 模板目录工具：透传白名单（解码 manage-service 无 tag 字段名）。
func TestListDiagnosisTemplatesTool(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)
	out, err := reg.Execute(context.Background(), "manage_list_diagnosis_templates",
		json.RawMessage(`{}`), &ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(out, "cpu_profile") || !strings.Contains(out, "ebpf.oncpu") {
		t.Fatalf("模板目录回包错误: %s", out)
	}
}

// 证据路部分降级：事件路 500 时工具不整体报错，warnings 键说明（不静默）。
func TestCollectKernelEvidencePartialDegradation(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	var mu sync.Mutex
	f.events = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":500,"message":"down"}`))
	}
	reg := evidenceRegistry(t, f, nil)
	out, err := reg.Execute(context.Background(), "collect_kernel_evidence",
		json.RawMessage(`{"ip":"10.0.0.7"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err != nil {
		t.Fatalf("部分降级不应整体失败: %v", err)
	}
	if !strings.Contains(out, "内核事件查询失败") || !strings.Contains(out, "warnings") {
		t.Fatalf("降级必须进 warnings: %s", out)
	}
}
