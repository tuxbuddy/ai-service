package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

func TestResolveAgentIDRequiresExactIPMatch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[
			{"id":11,"hostname":"10.0.0.9-db","ip":""},
			{"id":12,"hostname":"10.0.0.9","ip":""},
			{"id":13,"hostname":"other","ip":"10.0.0.8"},
			{"id":14,"hostname":"other","ip":"10.9.9.9"},
			{"id":15,"hostname":"target","ip":" 10.0.0.9 "}
		]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv.URL})
	id, err := client.resolveAgentID(context.Background(), nil, "", " 10.0.0.9 ")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if id != "15" {
		t.Fatalf("resolved id = %q, want 15 (exact ip match only)", id)
	}

	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":21,"hostname":"10.0.0.9","ip":""}]}}`))
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	client2 := NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv2.URL})
	if id, err := client2.resolveAgentID(context.Background(), nil, "", "10.0.0.9"); err == nil {
		t.Fatalf("missing ip should not match, got id %q", id)
	}
}
