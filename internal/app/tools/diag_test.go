package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

func TestDiagnoseMachineWaitTerminal(t *testing.T) {
	var polls int
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"id":"ds_1","status":"pending","ip":"1.2.3.4","q":"load high"}`))
	})
	mux.HandleFunc("/v1/agent/sessions/", func(w http.ResponseWriter, r *http.Request) {
		polls++
		resp := map[string]string{"id": "ds_1", "status": "running"}
		if polls >= 2 {
			resp["status"] = "success"
			resp["report"] = "## 结论\nCPU 饱和"
		}
		raw, _ := json.Marshal(resp)
		_, _ = w.Write(raw)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewDiagClient(pollConfig(srv.URL))
	client.pollEvery = 10 * time.Millisecond

	reg := NewRegistry()
	reg.Register(&DiagnoseMachineTool{Client: client})
	out, err := reg.Execute(context.Background(), "manage_diagnose_machine",
		json.RawMessage(`{"ip":"1.2.3.4","question":"load high"}`), &ToolContext{})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "CPU 饱和") {
		t.Fatalf("report missing: %s", out)
	}
}

func TestSearchDiagnosisKB(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/rag/search", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("q"); got != "swap 高" {
			t.Errorf("query should round-trip decoded: %q", got)
		}
		_, _ = w.Write([]byte(`{"hits":[{"title":"swap","snippet":"<mark>swap</mark> 高排查"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewDiagClient(pollConfig(srv.URL))
	reg := NewRegistry()
	reg.Register(&SearchDiagnosisKBTool{Client: client})
	out, err := reg.Execute(context.Background(), "manage_search_diagnosis_kb",
		json.RawMessage(`{"query":"swap 高"}`), &ToolContext{})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "snippet") {
		t.Fatalf("hits missing: %s", out)
	}
}

func TestDiagToolsSkippedWithoutAgent(t *testing.T) {
	reg := NewRegistry()
	if RegisterDiagTools(reg, pollConfig("")) {
		t.Fatal("empty diagagent base url should skip registration")
	}
}

func pollConfig(agentURL string) *conf.DiagConfig {
	return &conf.DiagConfig{
		DiagagentBaseURL:         agentURL,
		DiagliteBaseURL:          agentURL,
		DefaultSessionTimeoutSec: 2,
		PollIntervalSec:          0.01,
		RequestTimeoutSec:        2,
	}
}

func containsStr(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
