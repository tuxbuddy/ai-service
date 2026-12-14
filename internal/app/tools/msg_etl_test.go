package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

func TestAIMetricsSeries(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/trpc.manage.msg_etl.Metrics/ListMetricsSeries", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["start"] != "2026-01-02T15:00:00Z" {
			t.Errorf("start should be normalized to UTC RFC3339, got %v", body["start"])
		}
		if r.Header.Get("Authorization") != "Bearer user-jwt" {
			t.Errorf("user JWT should be forwarded, got %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"series":[{"ts":"2026-01-02T15:00:00Z","avg":42.5}]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := NewRegistry()
	ok := RegisterMsgETLTools(reg, &conf.IntegrationConfig{MsgETLBaseURL: srv.URL})
	if !ok {
		t.Fatal("tools should register")
	}
	out, err := reg.Execute(context.Background(), "manage_metrics_series",
		json.RawMessage(`{"ip":"1.2.3.4","metric":"cpu_usage","start":"2026-01-02T23:00:00+08:00","end":"2026-01-02T23:05:00+08:00"}`),
		&ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "42.5") {
		t.Fatalf("series data missing: %s", out)
	}
}

func TestAIMetricsToolsSkippedWithoutBaseURL(t *testing.T) {
	reg := NewRegistry()
	if RegisterMsgETLTools(reg, &conf.IntegrationConfig{}) {
		t.Fatal("empty base url should skip registration")
	}
}
