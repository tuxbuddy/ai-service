package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/oagentkit/guardx/invoke"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// fakeManagerForEvidence 按真实 manage-service handler 形态锚定：
// quick-search / bpf 双路 / diagnosis-templates / 审批发起与创建诊断任务。
type fakeManagerForEvidence struct {
	srv *httptest.Server

	created int // 创建诊断任务计数（白名单违规不得触达控制面）
	granted int // 审批凭证签发计数（medium/low 不得触达签发端点）
	auth    string

	// callOrder 记录上游调用顺序（grant 必须先于 create，#48 两步流）。
	callOrder []string

	grantBody    string // 签发请求体（与创建目标字段同构性断言）
	createBody   string // 创建请求体（approval_token / approved 断言）
	grantStatus  int    // 非 0 时签发端点按该 HTTP 状态回拒绝
	grantMsg     string // 签发拒绝文案（approval rejected: …）
	createStatus int    // 非 0 时创建端点按该 HTTP 状态回拒绝
	createMsg    string // 创建拒绝文案（approval rejected: …）

	quick     http.HandlerFunc
	events    http.HandlerFunc
	hist      http.HandlerFunc
	templates http.HandlerFunc
	grant     http.HandlerFunc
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
			`"RequiredCapability":"ebpf.oncpu","DefaultDurationSec":60,"MaxDurationSec":600,"ProducesArtifact":true},` +
			`{"Name":"net_path","Description":"网络路径追踪","RiskLevel":"high",` +
			`"RequiredCapability":"ebpf.net","DefaultDurationSec":30,"MaxDurationSec":120,"ProducesArtifact":false}]}}`))
	}
	// 一次性审批凭证签发（manage-service#48）：高危创建的两步流第一步。
	f.grant = func(w http.ResponseWriter, r *http.Request) {
		f.granted++
		f.callOrder = append(f.callOrder, "grant")
		f.auth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		f.grantBody = string(raw)
		if f.grantStatus != 0 {
			w.WriteHeader(f.grantStatus)
			_, _ = w.Write([]byte(`{"code":403,"message":` + strconv.Quote(f.grantMsg) + `,"data":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"approval":{` +
			`"token":"cred-e2e","action":"diagnosis.create","params_hash":"e3b0c442",` +
			`"expires_at":"2026-12-13T00:10:00Z","agent_id":7,"template":"net_path",` +
			`"duration_sec":30,"risk_level":"high"}}}`))
	}
	f.create = func(w http.ResponseWriter, r *http.Request) {
		f.created++
		f.callOrder = append(f.callOrder, "create")
		f.auth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		f.createBody = string(raw)
		if f.createStatus != 0 {
			w.WriteHeader(f.createStatus)
			_, _ = w.Write([]byte(`{"code":1003,"message":` + strconv.Quote(f.createMsg) + `,"data":null}`))
			return
		}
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
	mux.HandleFunc("/api/v1/projects/3/diagnosis-tasks/approvals", func(w http.ResponseWriter, r *http.Request) { f.grant(w, r) })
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

	out, err := reg.Execute(context.Background(), "manage_collect_kernel_evidence",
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
	if rec.Call.Name != "manage_collect_kernel_evidence" || !rec.Allowed {
		t.Fatalf("审计记录错误: %+v", rec)
	}
}

// 工具目录：五个工具全部注册且名字稳定。
func TestDiagEvidenceToolCatalog(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)
	want := []string{
		"manage_collect_kernel_evidence",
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
	for _, name := range []string{"manage_collect_kernel_evidence", "manage_get_kernel_diagnostic",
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
	// medium 模板走布尔位单步流：不触达签发端点（#48 分叉的另一半）。
	if f.granted != 0 {
		t.Fatalf("中低风险模板不应签发凭证: granted=%d", f.granted)
	}
	if !strings.Contains(f.createBody, `"approved":true`) || strings.Contains(f.createBody, "approval_token") {
		t.Fatalf("中低风险创建体应只带 approved 布尔位: %s", f.createBody)
	}
}

// 高危模板两步流（manage-service#48）：grant → create 顺序、创建携带
// approval_token 且与签发入参同参数（params 哈希绑定的前提）。
func TestStartKernelDiagnosticHighRiskCredentialFlow(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	var records []invoke.Record
	reg := evidenceRegistry(t, f, &records)

	out, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"net_path","ip":"10.0.0.7","duration_sec":30,"params":{"iface":"eth0"}}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	// 顺序：先签发凭证再创建（凭证先于消费）。
	if len(f.callOrder) != 2 || f.callOrder[0] != "grant" || f.callOrder[1] != "create" {
		t.Fatalf("上游调用顺序=%v want [grant create]", f.callOrder)
	}
	if f.granted != 1 || f.created != 1 {
		t.Fatalf("granted=%d created=%d want 1/1", f.granted, f.created)
	}
	// 签发与创建的目标/参数字段同构（同参数才过消费处 params 哈希校验）。
	for _, want := range []string{`"agent_id":7`, `"template":"net_path"`,
		`"duration_sec":30`, `"params":{"iface":"eth0"}`} {
		if !strings.Contains(f.grantBody, want) {
			t.Fatalf("签发体缺 %q: %s", want, f.grantBody)
		}
		if !strings.Contains(f.createBody, want) {
			t.Fatalf("创建体缺 %q: %s", want, f.createBody)
		}
	}
	if !strings.Contains(f.createBody, `"approval_token":"cred-e2e"`) {
		t.Fatalf("高危创建体必须携带 approval_token: %s", f.createBody)
	}
	if f.auth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", f.auth)
	}
	if !strings.Contains(out, `"status":"pending"`) {
		t.Fatalf("回包缺任务视图: %s", out)
	}
	// 每次调用恰好一条审计。
	if len(records) != 1 {
		t.Fatalf("guardx/invoke 审计=%d want 1", len(records))
	}
}

// 签发被拒（非超管等）：create 不被调用（不烧凭证也不盲发创建），原因如实回模型。
func TestStartKernelDiagnosticGrantRejectStopsFlow(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)

	f.grantStatus = http.StatusForbidden
	f.grantMsg = "high-risk diagnosis template requires super admin approval"
	_, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"net_path","ip":"10.0.0.7","duration_sec":30}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err == nil {
		t.Fatal("签发被拒必须以工具错误返回")
	}
	for _, want := range []string{"签发高危诊断审批凭证失败", "403", "super admin"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误缺 %q: %v", want, err)
		}
	}
	if f.created != 0 {
		t.Fatalf("签发失败不得继续创建: created=%d", f.created)
	}
}

// 创建侧消费被拒（params_mismatch 等 reason）：原样作为工具错误回给模型。
func TestStartKernelDiagnosticCreateRejectReasonPropagates(t *testing.T) {
	f := newFakeManagerForEvidence(t)
	reg := evidenceRegistry(t, f, nil)

	f.createStatus = http.StatusForbidden
	f.createMsg = "approval rejected: params_mismatch: execution params differ from the approved params hash"
	_, err := reg.Execute(context.Background(), "manage_start_kernel_diagnostic",
		json.RawMessage(`{"template":"net_path","ip":"10.0.0.7","duration_sec":30}`),
		&ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err == nil {
		t.Fatal("创建被拒必须以工具错误返回")
	}
	for _, want := range []string{"approval rejected", "params_mismatch"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误缺 %q: %v", want, err)
		}
	}
	// 两步都已发出（grant 成功、create 被消费处拒绝）。
	if f.granted != 1 || f.created != 1 {
		t.Fatalf("granted=%d created=%d want 1/1", f.granted, f.created)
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
	out, err := reg.Execute(context.Background(), "manage_collect_kernel_evidence",
		json.RawMessage(`{"ip":"10.0.0.7"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "3"})
	if err != nil {
		t.Fatalf("部分降级不应整体失败: %v", err)
	}
	if !strings.Contains(out, "内核事件查询失败") || !strings.Contains(out, "warnings") {
		t.Fatalf("降级必须进 warnings: %s", out)
	}
}
