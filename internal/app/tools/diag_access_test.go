package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

func TestReadingAccessIsPerRequestAndPrincipal(t *testing.T) {
	var hits atomic.Int32
	var denied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer operator" || r.URL.Path != "/api/v1/projects/3/bpf/kernel-events" || r.Method != "GET" || r.URL.Query().Get("limit") != "1" || r.URL.Query().Get("agent_id") == "" {
			t.Error("incorrect access probe")
		}
		if denied.Load() {
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	}))
	defer srv.Close()
	t.Setenv(EnvDiagReadingsBaseURL, "")
	t.Setenv(EnvDiagEvidenceBaseURL, srv.URL)
	t.Setenv(EnvDiagEvidenceToken, "service")
	src := evidence.CitationSource{ProjectID: 3, AgentID: 7}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, check := range []ReadingAccess{NewReadingAccess(ctx, "operator", "3"), NewReadingAccess(t.Context(), "", "3"), NewReadingAccess(t.Context(), "operator", ""), NewReadingAccess(t.Context(), "operator", "1"), NewReadingAccess(t.Context(), "operator", "3x")} {
		if check(src) {
			t.Fatal("unscoped query allowed")
		}
	}
	check := NewReadingAccess(t.Context(), "operator", "3")
	if check(evidence.CitationSource{ProjectID: 3}) || check(evidence.CitationSource{AgentID: 7}) || hits.Load() != 0 {
		t.Fatal("invalid source lookup")
	}
	if !check(src) || !check(src) || hits.Load() != 1 {
		t.Fatal("one authorization per agent per request")
	}
	denied.Store(true)
	if check(evidence.CitationSource{ProjectID: 3, AgentID: 9}) || NewReadingAccess(t.Context(), "operator", "3")(src) || hits.Load() != 3 {
		t.Fatal("reused authorization after revocation")
	}
	t.Setenv(EnvDiagEvidenceBaseURL, "")
	if NewReadingAccess(t.Context(), "operator", "3")(src) || hits.Load() != 3 {
		t.Fatal("unconfigured service")
	}
}

func TestReadingAccessRejectsInconclusiveReplies(t *testing.T) {
	for i, reply := range []string{`{}`, `{"code":1003,"data":{"list":[]}}`, `{"data":{"list":[]}}`, `{"code":0,"data":null}`, `{"code":0,"data":{"list":[{"agent_id":99}]}}`, "redirect"} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/elsewhere" {
					t.Error("followed redirect")
					return
				}
				if reply == "redirect" {
					http.Redirect(w, r, "/elsewhere", 302)
					return
				}
				_, _ = w.Write([]byte(reply))
			}))
			defer srv.Close()
			t.Setenv(EnvDiagReadingsBaseURL, "")
			t.Setenv(EnvDiagEvidenceBaseURL, srv.URL)
			if NewReadingAccess(t.Context(), "actor", "3")(evidence.CitationSource{ProjectID: 3, AgentID: 7}) {
				t.Fatal("ambiguous result allowed")
			}
		})
	}
}

func TestReadingAccessCapsRequests(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	}))
	defer srv.Close()
	t.Setenv(EnvDiagReadingsBaseURL, "")
	t.Setenv(EnvDiagEvidenceBaseURL, srv.URL)
	allow := NewReadingAccess(t.Context(), "operator", "3")
	for i := 1; i <= maxReadingChecks+8; i++ {
		if allow(evidence.CitationSource{ProjectID: 3, AgentID: uint64(i)}) != (i <= maxReadingChecks) {
			t.Fatal("incorrect request cap")
		}
	}
	if hits.Load() != maxReadingChecks {
		t.Fatal("exceeded access budget")
	}
}
