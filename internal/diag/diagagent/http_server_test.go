package diagagent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

func TestHandleCreateSessionRejectsTimeoutAboveLimit(t *testing.T) {
	store := NewSessionStore()
	t.Cleanup(store.Stop)
	server := &HTTPServer{cfg: &Root{}, store: store}
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/sessions", strings.NewReader(`{
		"ip": "127.0.0.1",
		"q": "check load",
		"timeout": "9999h"
	}`))
	recorder := httptest.NewRecorder()

	server.handleCreateSession(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if !strings.Contains(recorder.Body.String(), "1h0m0s") {
		t.Fatalf("body = %q, want timeout limit", recorder.Body.String())
	}
	if sessions := store.ListRecent(1); len(sessions) != 0 {
		t.Fatalf("created %d sessions, want 0", len(sessions))
	}
}

// #16 D2：健康面/状态面/会话都标注 cases 状态（disabled 也不静默）。
func TestHealthAndSessionExposeCasesStatus(t *testing.T) {
	t.Setenv("DIAGAGENT_API_TOKEN", "")
	t.Run("disabled 健康面可见", func(t *testing.T) {
		cfg := diagTestRoot("http://127.0.0.1:9")
		cfg.casesStatus = CasesStatusDisabled
		cfg.casesReason = "未配置案例库"
		srv := NewHTTPServer(cfg)
		t.Cleanup(srv.store.Stop)
		mux := http.NewServeMux()
		srv.Register(mux)

		for _, path := range []string{"/healthz", "/v1/agent/status"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s status=%d", path, rec.Code)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("%s parse: %v (%s)", path, err, rec.Body.String())
			}
			if body["cases_status"] != CasesStatusDisabled {
				t.Fatalf("%s cases_status=%v want disabled", path, body["cases_status"])
			}
			if body["cases_reason"] == "" || body["cases_reason"] == nil {
				t.Fatalf("%s 缺 cases_reason: %v", path, body)
			}
		}

		// GET 会话响应也带 cases_status（会话可观测）。
		sess, err := srv.store.Create("10.0.0.7", "q")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/agent/sessions/"+sess.ID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("get session status=%d body=%s", rec.Code, rec.Body.String())
		}
		var got Session
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("parse session: %v", err)
		}
		if got.CasesStatus != CasesStatusDisabled {
			t.Fatalf("session cases_status=%q want disabled", got.CasesStatus)
		}
	})

	t.Run("enabled 健康面带驱动", func(t *testing.T) {
		st, err := incident.OpenSQLite(filepath.Join(t.TempDir(), "cases.db"))
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		cfg := diagTestRoot("http://127.0.0.1:9")
		cfg.caseStore = st
		srv := NewHTTPServer(cfg)
		t.Cleanup(srv.store.Stop)
		mux := http.NewServeMux()
		srv.Register(mux)

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("parse: %v", err)
		}
		if body["cases_status"] != CasesStatusEnabled || body["cases_driver"] != "sqlite" {
			t.Fatalf("health body=%v", body)
		}
	})
}
