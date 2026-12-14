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
