package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// 主机列表工具：默认查全部可见主机，带 project_id 时走项目实例接口，并解包信封 data。
func TestListInstancesToolPathAndUnwrap(t *testing.T) {
	var gotPath, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agents", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":1,"hostname":"node-a","status":"allowed"}],"total":1}}`))
	})
	mux.HandleFunc("/api/v1/projects/7/instances", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":2,"hostname":"node-b"}],"total":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := NewRegistry()
	if ok := RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL}); !ok {
		t.Fatal("manager tools should register")
	}

	out, err := reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{"status":"allowed","keyword":"node a","page_size":"5000"}`),
		&ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute all: %v", err)
	}
	if containsStr(out, "node-a") == false {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotAuth != "Bearer user-jwt" {
		t.Fatalf("user JWT should be forwarded, got %q", gotAuth)
	}
	// page_size 超上限按服务端钳制值发出（issue #15：maxPageSize=100）。
	if gotPath != "/api/v1/agents?page=1&page_size=100&status=allowed&keyword=node+a" {
		t.Fatalf("unexpected all-instances path: %s", gotPath)
	}

	out, err = reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{"project_id":"7"}`), &ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute project: %v", err)
	}
	if containsStr(out, "node-b") == false {
		t.Fatalf("unexpected project output: %s", out)
	}
	if gotPath != "/api/v1/projects/7/instances?page=1&page_size=50" {
		t.Fatalf("unexpected project path: %s", gotPath)
	}

	// 未显式给 project_id 时沿用控制台当前项目（ToolContext.ProjectID）。
	if _, err = reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "7"}); err != nil {
		t.Fatalf("execute ctx project: %v", err)
	}
	if gotPath != "/api/v1/projects/7/instances?page=1&page_size=50" {
		t.Fatalf("unexpected ctx project path: %s", gotPath)
	}
}

// 实例列表工具输出收敛：只留精简字段 + summary 在线/封禁计数，避免 23 台主机
// 的 29 字段原对象超过 16KB 被截成 9 条预览（2026-12-15 实测 issue #12 回归）。
func TestListInstancesToolCompactsAndSummarizes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/1/instances", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[
			{"id":1,"hostname":"h1","ip":"10.0.0.1","status":"allowed","online":"online","agent_version":"0.2.6","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-15T07:30:00Z","mac":"34:73:79:95:df:24","sn":"BIGSN1234567890","memory_kb":1055765816,"disk_kb":3857968620,"business_level1":"sysom 虚拟化宿主机","token_revoked":false,"agent_uuid":"a2d4ad11e6f845d39f08c01805e25ac5"},
			{"id":2,"hostname":"h2","ip":"10.0.0.2","status":"allowed","online":"offline","agent_version":"0.2.6","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-15T06:30:00Z"},
			{"id":3,"hostname":"h3","ip":"10.0.0.3","status":"blocked","online":"offline","agent_version":"0.1.1","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-14T06:30:00Z"}
		],"total":3,"page":1,"page_size":50}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	tool := &ManagerListInstancesTool{Client: NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv.URL})}
	got, err := tool.Execute(context.Background(), json.RawMessage(`{"project_id":"1"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("output type %T, want map", got)
	}
	sum, _ := m["summary"].(map[string]any)
	if sum["scope"] != "all_matched" || sum["online"] != 1 || sum["offline"] != 2 || sum["blocked"] != 1 || sum["total"] != float64(3) {
		t.Fatalf("unexpected summary: %#v", sum)
	}
	rows, _ := m["list"].([]map[string]any)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if _, has := rows[0]["mac"]; has {
		t.Fatalf("compact row should drop bulky fields, got %#v", rows[0])
	}
	raw, _ := json.Marshal(got)
	if len(raw) > 2000 {
		t.Fatalf("compact output too large: %d bytes", len(raw))
	}
	// 分页未取全时 scope 必须是 current_page，不能把当前页计数冒充全量。
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/projects/1/instances", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":1,"hostname":"h1","online":"online","status":"allowed"}],"total":23}}`))
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	tool2 := &ManagerListInstancesTool{Client: NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv2.URL})}
	got2, err := tool2.Execute(context.Background(), json.RawMessage(`{"project_id":"1"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute partial: %v", err)
	}
	sum2 := got2.(map[string]any)["summary"].(map[string]any)
	if sum2["scope"] != "current_page" {
		t.Fatalf("partial page scope = %v, want current_page", sum2["scope"])
	}
}

// 项目列表工具：关键字需要编码，并返回可见项目。
func TestListProjectsTool(t *testing.T) {
	var gotPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":1,"name":"43集群"}],"total":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := NewRegistry()
	RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL})
	out, err := reg.Execute(context.Background(), "manage_list_projects",
		json.RawMessage(`{"keyword":"43 集群"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "43集群") {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotPath != "/api/v1/projects?page=1&page_size=200&keyword=43+%E9%9B%86%E7%BE%A4" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestClampInt(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", 50}, {"abc", 50}, {"0", 1}, {"9999", 500}, {"120", 120},
	}
	for _, tc := range cases {
		if got := clampInt(tc.raw, 50, 1, 500); got != tc.want {
			t.Fatalf("clampInt(%q)=%d want %d", tc.raw, got, tc.want)
		}
	}
}

// 主机业务归属摘要工具：项目取当前上下文、透传用户 JWT、缺项目上下文时拒绝。
func TestGetAssetContextTool(t *testing.T) {
	var gotPath, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/7/instances/42/asset-context", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"agent_id":"42","resource_id":"host-a","cluster_id":"5","project_name":"平台部","environment":"生产","state":"linked","applications":[{"name":"订单服务","owners":[]}],"recent_changes":[]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	reg := NewRegistry()
	if ok := RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL}); !ok {
		t.Fatal("manager tools should register")
	}
	out, err := reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "7"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "订单服务") || !containsStr(out, "linked") {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotPath != "/api/v1/projects/7/instances/42/asset-context" || gotAuth != "Bearer user-jwt" {
		t.Fatalf("path/auth = %q %q", gotPath, gotAuth)
	}
	// 缺少项目上下文时拒绝，不跨项目猜测。
	if _, err = reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt"}); err == nil {
		t.Fatal("missing project accepted")
	}
	// 显式 project_id 优先于上下文。
	if _, err = reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"project_id":"7","agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "99"}); err != nil {
		t.Fatalf("explicit project: %v", err)
	}
}

// issue #15 契约：page_size 描述必须与服务端真实钳制一致——manage-service
// maxPageSize=100（internal/app/agent/service.go normalizePaging；/api/v1/agents
// 与 /api/v1/projects/:id/instances 两路同源）。manage-service 是独立 Go 模块、
// 不可从本模块导入常量，故按其源码字面断言；服务端若改上限，本测试失败即提醒
// 同步描述（防手写漂移）。
func TestListInstancesPageSizeDescriptionMatchesServerClamp(t *testing.T) {
	tool := &ManagerListInstancesTool{}
	// SchemaObject 形态：{"type":"object","properties":{"page_size":{...}}}。
	var params struct {
		Properties struct {
			PageSize struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			} `json:"page_size"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Parameters(), &params); err != nil {
		t.Fatalf("parse parameters: %v", err)
	}
	desc := params.Properties.PageSize.Description
	if !strings.Contains(desc, "默认 50") {
		t.Fatalf("page_size 描述应保留工具侧默认 50: %q", desc)
	}
	if !strings.Contains(desc, "最大 100") {
		t.Fatalf("page_size 描述必须写服务端钳制上限 100（issue #15）: %q", desc)
	}
	if strings.Contains(desc, "500") {
		t.Fatalf("page_size 描述不应再写已废弃的 500: %q", desc)
	}
}
