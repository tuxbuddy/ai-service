package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// An inconsistent upstream response must not create a case or try another
// source. Only explicit absence allows auto-selection to continue.
func TestExportBindsDiagnosticIdentity(t *testing.T) {
	var liteCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected write")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/api/v1/diagnosis-tasks/12":
			_, _ = w.Write([]byte(`{"code":0,"data":{"task":{"id":13,"project_id":3,"agent_id":7,"status":"succeeded","template":"cpu_profile","summary":"unrelated"}}}`))
		case "/v1/agent/sessions/wrong", "/v1/tasks/lite":
			_, _ = w.Write([]byte(`{"id":"another","status":"success","ip":"192.0.2.4","q":"test","report":"unrelated","output":"unrelated","title":"other"}`))
		case "/v1/agent/sessions/forbidden":
			w.WriteHeader(403)
		case "/v1/agent/sessions/bad":
			_, _ = w.Write([]byte(`{"status":"success"}`))
		case "/v1/agent/sessions/gone", "/v1/agent/sessions/found":
			w.WriteHeader(404)
		case "/v1/tasks/found":
			liteCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":"found","status":"success","ip":"192.0.2.7","preset_id":"io_quick","output":"ok","title":"IO"}`))
		case "/v1/tasks/gone":
			liteCalls.Add(1)
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected fallback %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	diag := tools.NewDiagClient(&conf.DiagConfig{DiagagentBaseURL: srv.URL, DiagliteBaseURL: srv.URL})
	store := newIncidentStore(t)
	h := newIncidentEngine(t, &IncidentDeps{Cases: store, Diag: diag, Probes: probes.NewClient(srv.URL, "", nil)})
	for _, tc := range []struct {
		id, source string
		code       int
		calls      int32
	}{
		{"wrong", "auto", 502, 0}, {"12", "manage", 502, 0}, {"lite", "diaglite", 502, 0}, {"forbidden", "auto", 502, 0},
		{"bad", "auto", 502, 0}, {"found", "auto", 200, 1}, {"gone", "auto", 404, 2},
	} {
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/diagnosis-tasks/"+tc.id+"/export-case", jsonBody(`{"source":"`+tc.source+`"}`))
		if rec.Code != tc.code || liteCalls.Load() != tc.calls || strings.Contains(rec.Body.String(), "unrelated") {
			t.Errorf("%s: status %d, fallback count %d", tc.id, rec.Code, liteCalls.Load())
		}
	}
}
