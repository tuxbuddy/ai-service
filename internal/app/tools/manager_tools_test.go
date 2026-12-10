package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	if gotPath != "/api/v1/agents?page=1&page_size=500&status=allowed&keyword=node+a" {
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
