package probes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeManage 按真实 handler 形态锚定的假 manage-service（诊断任务控制面半边）。
type fakeManage struct {
	srv *httptest.Server

	createPath string
	createAuth string
	createBody string
	taskPath   string
	auth       string

	templatesResp string

	quick       http.HandlerFunc
	templates   http.HandlerFunc
	grantTask   http.HandlerFunc // 一次性审批凭证签发（#48）
	createTask  http.HandlerFunc
	getTask     http.HandlerFunc
	cancelTask  http.HandlerFunc
	reconcile   http.HandlerFunc
	taskEnvelop string // get/cancel/reconcile 共用任务信封
}

func newFakeManage(t *testing.T) *fakeManage {
	t.Helper()
	f := &fakeManage{
		// 真实形态：manage-service diagnosis.Template 无 json tag（字段名大写
		// 原样输出）；客户端解码依赖 encoding/json 的大小写不敏感匹配。
		templatesResp: `{"list":[{"Name":"cpu_profile","Description":"On-CPU 采样并产出火焰图制品",` +
			`"RiskLevel":"medium","RequiredCapability":"ebpf.oncpu","DefaultDurationSec":60,` +
			`"MaxDurationSec":600,"ProducesArtifact":true}]}`,
		taskEnvelop: `{"task":{"id":12,"project_id":3,"agent_id":7,"resource_id":"uuid-7",` +
			`"template":"cpu_profile","status":"pending","attempt_id":1,"risk_level":"medium",` +
			`"required_capability":"ebpf.oncpu","duration_sec":60,"params":{"pid":1234},` +
			`"summary":"cpu_profile on agent 7 for 60s","actual_runtime_ms":0,` +
			`"unload_confirmed":false,"created_at":"2026-12-13T00:00:00Z"}}`,
	}
	f.quick = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":7,"ip":"10.0.0.7","project_id":3}]}}`))
	}
	f.templates = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.templatesResp + `}`))
	}
	f.createTask = func(w http.ResponseWriter, r *http.Request) {
		f.createAuth = r.Header.Get("Authorization")
		f.createPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	f.grantTask = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"approval":{` +
			`"token":"cred-abc","action":"diagnosis.create","params_hash":"e3b0c442",` +
			`"expires_at":"2026-12-14T00:10:00Z","agent_id":7,"template":"cpu_profile",` +
			`"duration_sec":60,"risk_level":"medium"}}}`))
	}
	f.getTask = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		f.taskPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	f.cancelTask = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		f.taskPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	f.reconcile = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		f.taskPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) { f.quick(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-templates", func(w http.ResponseWriter, r *http.Request) { f.templates(w, r) })
	mux.HandleFunc("/api/v1/projects/3/diagnosis-tasks/approvals", func(w http.ResponseWriter, r *http.Request) { f.grantTask(w, r) })
	mux.HandleFunc("/api/v1/projects/3/diagnosis-tasks", func(w http.ResponseWriter, r *http.Request) { f.createTask(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-tasks/12", func(w http.ResponseWriter, r *http.Request) { f.getTask(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-tasks/12/cancel", func(w http.ResponseWriter, r *http.Request) { f.cancelTask(w, r) })
	mux.HandleFunc("/api/v1/diagnosis-tasks/12/reconcile", func(w http.ResponseWriter, r *http.Request) { f.reconcile(w, r) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// ListTemplates：解码 manage-service 无 tag 字段名（大小写不敏感匹配）。
func TestListTemplates(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "svc-token", f.srv.Client())
	list, err := c.ListTemplates(context.Background())
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if len(list) != 1 || list[0].Name != TemplateCPUProfile {
		t.Fatalf("list=%+v", list)
	}
	if list[0].RiskLevel != "medium" || list[0].RequiredCapability != "ebpf.oncpu" ||
		list[0].DefaultDurationSec != 60 || !list[0].ProducesArtifact {
		t.Fatalf("模板字段解码错误: %+v", list[0])
	}
}

// CreateTask：路径 / 请求体 / 信封解包 / JWT 转发，视图字段契约锚定。
func TestCreateTask(t *testing.T) {
	f := newFakeManage(t)
	var body string
	f.createTask = func(w http.ResponseWriter, r *http.Request) {
		f.createAuth = r.Header.Get("Authorization")
		f.createPath = r.URL.RequestURI()
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		f.createBody = body
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	task, err := c.WithToken("user-jwt").CreateTask(context.Background(), CreateInput{
		ProjectID: 3, AgentID: 7, Template: "CPU_PROFILE", DurationSec: 0,
		Params: json.RawMessage(`{"pid":1234}`), Approved: true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if f.createPath != "/api/v1/projects/3/diagnosis-tasks" {
		t.Fatalf("create path=%q", f.createPath)
	}
	if f.createAuth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", f.createAuth)
	}
	// 模板名归一小写；缺省时长 60；approved 显式 true。
	for _, want := range []string{`"template":"cpu_profile"`, `"duration_sec":60`, `"approved":true`, `"agent_id":7`, `"params":{"pid":1234}`} {
		if !strings.Contains(body, want) {
			t.Fatalf("请求体缺 %q: %s", want, body)
		}
	}
	if task.ID != 12 || task.Status != "pending" || task.Template != "cpu_profile" ||
		task.ResourceID != "uuid-7" || task.DurationSec != 60 {
		t.Fatalf("任务视图契约错误: %+v", task)
	}
}

// Get/Cancel/Reconcile 路径契约锚定。
func TestTaskLifecyclePaths(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "svc-token", f.srv.Client())
	ctx := context.Background()

	if _, err := c.GetTask(ctx, 12); err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if f.taskPath != "/api/v1/diagnosis-tasks/12" {
		t.Fatalf("get path=%q", f.taskPath)
	}
	if _, err := c.CancelTask(ctx, 12); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if f.taskPath != "/api/v1/diagnosis-tasks/12/cancel" {
		t.Fatalf("cancel path=%q", f.taskPath)
	}
	if _, err := c.ReconcileTask(ctx, 12); err != nil {
		t.Fatalf("ReconcileTask: %v", err)
	}
	if f.taskPath != "/api/v1/diagnosis-tasks/12/reconcile" {
		t.Fatalf("reconcile path=%q", f.taskPath)
	}
}

// 制品引用与内联证据随视图落位（验收：火焰图等制品可追溯）。
func TestTaskViewArtifactAndEvidence(t *testing.T) {
	f := newFakeManage(t)
	f.taskEnvelop = `{"task":{"id":12,"project_id":3,"agent_id":7,"template":"cpu_profile",` +
		`"status":"succeeded","duration_sec":60,"actual_runtime_ms":60112,` +
		`"evidence":{"top":["funcA 40%","funcB 20%"]},` +
		`"artifact":{"artifact_id":9,"sha256":"abc","bytes":1024,"ttl_hours":72,` +
		`"download_path":"/api/v1/artifacts/9/download"},` +
		`"unload_confirmed":true,"created_at":"2026-12-13T00:00:00Z"}}`
	c := NewClient(f.srv.URL, "", f.srv.Client())
	task, err := c.GetTask(context.Background(), 12)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Artifact == nil || task.Artifact.ArtifactID != 9 ||
		task.Artifact.DownloadPath != "/api/v1/artifacts/9/download" || task.Artifact.TTLHours != 72 {
		t.Fatalf("artifact 契约错误: %+v", task.Artifact)
	}
	if string(task.Evidence) == "" || task.ActualRuntimeMs != 60112 || !task.UnloadConfirmed {
		t.Fatalf("evidence/unload 字段错误: %+v", task)
	}
}

// ValidateCreate 客户端预校验（与控制面拒绝顺序同构）。
func TestValidateCreate(t *testing.T) {
	ok := func(in CreateInput) error { return ValidateCreate(&in) }
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "sched_offcpu", Approved: true}); err != nil {
		t.Fatalf("合法入参被拒: %v", err)
	}
	if err := ok(CreateInput{ProjectID: 0, AgentID: 7, Template: "cpu_profile", Approved: true}); err == nil {
		t.Fatal("project_id 缺失必须拒绝")
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 0, Template: "cpu_profile", Approved: true}); err == nil {
		t.Fatal("agent_id 缺失必须拒绝")
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "free_bpf", Approved: true}); err == nil {
		t.Fatal("非白名单模板必须拒绝（禁止任意 BPF/shell）")
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "cpu_profile", Approved: false}); err == nil {
		t.Fatal("缺显式审批必须拒绝")
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "cpu_profile", Approved: true, DurationSec: 601}); err == nil {
		t.Fatal("时长超上限必须拒绝（禁止常驻探针）")
	}
	// 时长缺省/合法边界由 ValidateCreate 原地夹紧。
	in := CreateInput{ProjectID: 3, AgentID: 7, Template: "cpu_profile", Approved: true}
	if err := ValidateCreate(&in); err != nil {
		t.Fatalf("缺省时长被拒: %v", err)
	}
	if in.DurationSec != DefaultDurationSec {
		t.Fatalf("缺省时长=%d want %d", in.DurationSec, DefaultDurationSec)
	}
	// 空 params 归一为 {}（grant 与 create 同参数的前提）。
	if string(in.Params) != "{}" {
		t.Fatalf("空 params=%q want {}", in.Params)
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "cpu_profile", Approved: true,
		Params: json.RawMessage(`[1,2]`)}); err == nil {
		t.Fatal("params 数组必须拒绝（仅对象）")
	}
	if err := ok(CreateInput{ProjectID: 3, AgentID: 7, Template: "cpu_profile", Approved: true,
		Params: json.RawMessage(`{"pid":`)}); err == nil {
		t.Fatal("params 非法 JSON 必须拒绝")
	}
}

// 高危模板（Risk=high）审批载体是一次性凭证：布尔位无效，必须 approval_token。
func TestValidateCreateHighRiskRequiresCredential(t *testing.T) {
	if !RequiresCredential(TemplateNetPath) || RequiresCredential(TemplateCPUProfile) {
		t.Fatalf("RequiresCredential 判定错误（net_path=high, cpu_profile=medium）")
	}
	in := CreateInput{ProjectID: 3, AgentID: 7, Template: TemplateNetPath, Approved: true}
	if err := ValidateCreate(&in); err == nil {
		t.Fatal("高危模板缺 approval_token 必须拒绝（布尔位对高危无效）")
	} else if !strings.Contains(err.Error(), "approval_token") {
		t.Fatalf("拒绝文案应指向凭证流: %v", err)
	}
	// 携带凭证即通过（无需 approved 布尔位）。
	in.ApprovalToken = "cred-abc"
	if err := ValidateCreate(&in); err != nil {
		t.Fatalf("高危带凭证被拒: %v", err)
	}
}

// GrantApproval：路径 / 请求体（与创建目标字段同构）/ 信封解包 / JWT 转发。
func TestGrantApproval(t *testing.T) {
	f := newFakeManage(t)
	var grantPath, grantAuth, grantBody string
	f.grantTask = func(w http.ResponseWriter, r *http.Request) {
		grantPath = r.URL.RequestURI()
		grantAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		grantBody = string(raw)
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"approval":{` +
			`"token":"cred-abc","action":"diagnosis.create","params_hash":"e3b0c442",` +
			`"expires_at":"2026-12-14T00:10:00Z","agent_id":7,"template":"net_path",` +
			`"duration_sec":30,"risk_level":"high"}}}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	grant, err := c.WithToken("user-jwt").GrantApproval(context.Background(), CreateInput{
		ProjectID: 3, AgentID: 7, Template: "NET_PATH", DurationSec: 30,
		Params: json.RawMessage(`{"iface":"eth0"}`),
	})
	if err != nil {
		t.Fatalf("GrantApproval: %v", err)
	}
	if grantPath != "/api/v1/projects/3/diagnosis-tasks/approvals" {
		t.Fatalf("grant path=%q", grantPath)
	}
	if grantAuth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", grantAuth)
	}
	// 入参与创建目标字段同构（#48：同参数才过消费处 params 哈希校验）。
	for _, want := range []string{`"agent_id":7`, `"template":"net_path"`,
		`"duration_sec":30`, `"params":{"iface":"eth0"}`} {
		if !strings.Contains(grantBody, want) {
			t.Fatalf("签发请求体缺 %q: %s", want, grantBody)
		}
	}
	// 签发请求不携带审批位（签发即审批动作本身）。
	if strings.Contains(grantBody, "approved") || strings.Contains(grantBody, "approval_token") {
		t.Fatalf("签发请求不应携带审批位: %s", grantBody)
	}
	if grant.Token != "cred-abc" || grant.Action != "diagnosis.create" ||
		grant.ParamsHash != "e3b0c442" || grant.RiskLevel != "high" {
		t.Fatalf("凭证契约错误: %+v", grant)
	}
}

// CreateTask 携带 approval_token（高危凭证流创建体，#48）。
func TestCreateTaskWithApprovalToken(t *testing.T) {
	f := newFakeManage(t)
	var body string
	f.createTask = func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.taskEnvelop + `}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	if _, err := c.CreateTask(context.Background(), CreateInput{
		ProjectID: 3, AgentID: 7, Template: TemplateCPUProfile, DurationSec: 60,
		Params: json.RawMessage(`{"pid":1234}`), Approved: true, ApprovalToken: "cred-abc",
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	for _, want := range []string{`"approval_token":"cred-abc"`, `"approved":true`,
		`"duration_sec":60`, `"params":{"pid":1234}`} {
		if !strings.Contains(body, want) {
			t.Fatalf("创建请求体缺 %q: %s", want, body)
		}
	}
}

// 创建侧拒绝 reason（approval rejected: …）原样到达调用方（工具层如实回模型）。
func TestCreateTaskApprovalRejectReasonPropagates(t *testing.T) {
	f := newFakeManage(t)
	f.createTask = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":1003,"message":"approval rejected: params_mismatch: ` +
			`execution params differ from the approved params hash","data":null}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	_, err := c.CreateTask(context.Background(), CreateInput{
		ProjectID: 3, AgentID: 7, Template: TemplateNetPath, DurationSec: 30,
		Approved: true, ApprovalToken: "cred-abc",
	})
	if err == nil {
		t.Fatal("控制面拒绝必须以错误返回")
	}
	for _, want := range []string{"403", "approval rejected", "params_mismatch"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误缺 %q: %v", want, err)
		}
	}
}

// 业务错误信封 → EnvelopeError（如高危模板越权被控制面拒绝）。
func TestCreateTaskEnvelopeError(t *testing.T) {
	f := newFakeManage(t)
	f.createTask = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":403,"message":"high-risk diagnosis template requires super admin approval","data":null}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	_, err := c.CreateTask(context.Background(), CreateInput{
		ProjectID: 3, AgentID: 7, Template: TemplateNetPath, Approved: true,
		ApprovalToken: "cred-abc",
	})
	var envErr *EnvelopeError
	if !errors.As(err, &envErr) {
		t.Fatalf("want EnvelopeError, got %T: %v", err, err)
	}
	if envErr.Code != 403 {
		t.Fatalf("code=%d", envErr.Code)
	}
}

// ResolveAgent：精确 IP 命中 + project_id 桥接。
func TestResolveAgent(t *testing.T) {
	f := newFakeManage(t)
	f.quick = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":8,"ip":"10.0.0.70","project_id":1},` +
			`{"id":7,"ip":"10.0.0.7","project_id":3}]}}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	agentID, projectID, err := c.ResolveAgent(context.Background(), "10.0.0.7")
	if err != nil {
		t.Fatalf("ResolveAgent: %v", err)
	}
	if agentID != 7 || projectID != 3 {
		t.Fatalf("agent=%d project=%d", agentID, projectID)
	}
}
