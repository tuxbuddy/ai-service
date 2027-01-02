package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

func TestEvidenceTools(t *testing.T) {
	var gotPath, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/7/evidence", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte("{\"code\":0,\"message\":\"ok\",\"data\":{\"total\":1,\"list\":[{\"evidence_id\":\"ev-1\",\"kind\":\"patch.compliance\",\"quality\":\"valid\",\"source\":\"patch\"}]}}"))
	})
	mux.HandleFunc("/api/v1/projects/7/evidence/ev-1", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte("{\"code\":0,\"message\":\"ok\",\"data\":{\"evidence\":{\"evidence_id\":\"ev-1\",\"kind\":\"patch.compliance\"}}}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	reg := NewRegistry()
	if ok := RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL, ManagerToken: "must-never-be-used"}); !ok {
		t.Fatal("manager tools should register")
	}
	tctx := &ToolContext{RawJWT: "user-jwt", ProjectID: "7"}
	out, err := reg.Execute(context.Background(), "manage_list_evidence",
		json.RawMessage("{\"resource_id\":\"res-1\",\"kind\":\"patch\",\"limit\":5}"), tctx)
	if err != nil {
		t.Fatalf("list evidence: %v", err)
	}
	want := "/api/v1/projects/7/evidence?kind=patch&limit=5&resource_id=res-1"
	if gotPath != want {
		t.Fatalf("unexpected evidence path: %s want %s", gotPath, want)
	}
	if gotAuth != "Bearer user-jwt" {
		t.Fatalf("user JWT should be forwarded, got %q", gotAuth)
	}
	if !containsStr(out, "ev-1") || !containsStr(out, "patch.compliance") {
		t.Fatalf("unexpected output: %s", out)
	}
	// 显式项目仅在未指定控制台范围时使用。
	if _, err := reg.Execute(context.Background(), "manage_list_evidence",
		json.RawMessage("{\"project_id\":\"7\",\"source\":\"verification\"}"), &ToolContext{RawJWT: "user-jwt"}); err != nil {
		t.Fatalf("explicit project id: %v", err)
	}
	if _, err := reg.Execute(context.Background(), "manage_list_evidence", json.RawMessage("{}"), &ToolContext{}); err == nil {
		t.Fatal("expected missing project_id error")
	}
	// 单条证据查询。
	out, err = reg.Execute(context.Background(), "manage_get_evidence",
		json.RawMessage("{\"evidence_id\":\"ev-1\"}"), tctx)
	if err != nil {
		t.Fatalf("get evidence: %v", err)
	}
	if gotPath != "/api/v1/projects/7/evidence/ev-1" {
		t.Fatalf("unexpected get path: %s", gotPath)
	}
	if !containsStr(out, "ev-1") {
		t.Fatalf("unexpected get output: %s", out)
	}
	if _, err := reg.Execute(context.Background(), "manage_get_evidence", json.RawMessage("{}"), tctx); err == nil {
		t.Fatal("expected evidence_id required error")
	}
}

func TestEvidenceAccessScopeAndReadOnlySuggestion(t *testing.T) {
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-user" || r.URL.RequestURI() != "/api/v1/projects/7/remediation/suggestions?alert_id=19" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"suggestion":{"agent_id":14,"diagnosis_task_id":4}}}`))
	}))
	defer srv.Close()
	reg := NewRegistry()
	RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL, ManagerToken: "static-token"})
	auth := &ToolContext{ProjectID: "7", RawJWT: "test-user"}
	for _, tc := range []struct {
		tool, args string
		who        *ToolContext
	}{
		{"manage_get_evidence", `{"project_id":"8","evidence_id":"ev-1"}`, auth},
		{"manage_get_evidence", `{"evidence_id":".."}`, auth},
		{"manage_get_evidence", `{"evidence_id":"fake/other"}`, auth},
		{"manage_list_evidence", `{"project_id":"7"}`, &ToolContext{}},
		{"manage_list_evidence", `{"project_id":"../2"}`, &ToolContext{RawJWT: "test-user"}},
		{"manage_suggest_remediation", `{"alert_id":19,"diagnosis_task_id":1}`, auth},
	} {
		if _, err := reg.Execute(t.Context(), tc.tool, json.RawMessage(tc.args), tc.who); err == nil {
			t.Fatal("unexpected access", tc.args)
		}
	}
	if _, err := reg.Execute(t.Context(), "manage_suggest_remediation", json.RawMessage(`{"alert_id":19}`), auth); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected only authorized GET, got %d requests", count)
	}
}
