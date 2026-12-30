package tools

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

func TestReviewAccessDoesNotRegisterProbeTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer operator" || r.URL.Path != "/api/v1/projects/3/bpf/kernel-events" || r.Method != "GET" || r.URL.Query().Get("agent_id") != "7" {
			t.Error("incorrect review scope")
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	}))
	defer srv.Close()
	t.Setenv("DIAG_READINGS_BASE_URL", srv.URL)
	t.Setenv(EnvDiagEvidenceBaseURL, "")
	t.Setenv(EnvDiagEvidenceToken, "static")
	cfg := &conf.DiagConfig{DiagagentBaseURL: srv.URL}
	if RegisterDiagEvidenceTools(NewRegistry(), cfg) {
		t.Fatal("read-only presentation unexpectedly enabled probe group")
	}
	if !NewReadingAccess(t.Context(), "operator", "3")(evidence.CitationSource{ProjectID: 3, AgentID: 7}) {
		t.Fatal("review-only integration unavailable")
	}
}

func TestDiagnosticSessionIdentity(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agent/sessions/ds_12" {
			t.Error("non-identifier reached the diagnostic gateway")
		}
		_, _ = w.Write([]byte(`{"id":"ds_13","status":"success","report":"response for a different session"}`))
	}))
	defer h.Close()
	c := NewDiagClient(&conf.DiagConfig{DiagagentBaseURL: h.URL})
	for _, id := range []string{"", "two identifiers", "ds_12/run", "ds_12", "ds_12?"} {
		if got, err := c.getSession(t.Context(), id); err == nil || got != nil {
			t.Errorf("accepted wrong chat session %q", id)
		}
		if raw, err := c.SessionJSON(t.Context(), id); err == nil || raw != nil {
			t.Errorf("accepted wrong audit session %q", id)
		}
	}
}

func TestSeparateDiagnosticGatewayTokens(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/sessions/ds_12":
			if r.Header.Get("Authorization") != "Bearer agent" || r.Header.Get("X-API-Token") != "" {
				t.Error("wrong credential at agent")
			}
		case "/v1/tasks/3":
			if r.Header.Get("X-API-Token") != "lite" || r.Header.Get("Authorization") != "" {
				t.Error("wrong credential at gateway")
			}
		default:
			t.Error("unexpected URL")
		}
		if r.URL.Path == "/v1/tasks/3" {
			_, _ = w.Write([]byte(`{"id":"3"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"ds_12"}`))
	}))
	defer h.Close()
	t.Setenv("DIAGAGENT_API_TOKEN", "agent")
	d := NewDiagClient(&conf.DiagConfig{DiagagentBaseURL: h.URL, DiagliteBaseURL: h.URL, AuthHeader: "X-API-Token: lite"})
	if _, err := d.SessionJSON(t.Context(), "ds_12"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TaskJSON(t.Context(), "3"); err != nil {
		t.Fatal(err)
	}
}
