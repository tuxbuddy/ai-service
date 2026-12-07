package diagagent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
