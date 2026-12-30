package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

func TestDiagnosticTargetMustBeUnambiguous(t *testing.T) {
	var lookedUp, queried, changed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			changed.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		case r.URL.Path == "/api/v1/instances/quick-search":
			lookedUp.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":7,"ip":"192.0.2.7","project_id":3}]}}`))
		default:
			queried.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
		}
	}))
	defer srv.Close()
	read := &CollectKernelEvidenceTool{Evidence: evidence.NewClient(srv.URL, "", srv.Client())}
	write := &StartKernelDiagnosticTool{Probes: probes.NewClient(srv.URL, "", srv.Client())}
	for _, tc := range []struct {
		name, args, project string
		lookup              int32
	}{
		{"two choices", `"agent_id":"7","ip":"192.0.2.7"`, "3", 0},
		{"bad id with ip", `"agent_id":"no","ip":"192.0.2.7"`, "3", 0},
		{"invalid project", `"project_id":"oops","ip":"192.0.2.7"`, "3", 0},
		{"zero project", `"project_id":"0","agent_id":"7"`, "3", 0},
		{"different selection", `"project_id":"3","ip":"192.0.2.7"`, "4", 0},
		{"explicit mismatch", `"project_id":"9","ip":"192.0.2.7"`, "", 2},
		{"different result", `"ip":"192.0.2.7"`, "4", 2},
		{"invalid selection", `"ip":"192.0.2.7"`, "unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookedUp.Store(0)
			queried.Store(0)
			changed.Store(0)
			actor := &ToolContext{RawJWT: "operator", ProjectID: tc.project}
			args := json.RawMessage(`{"template":"net_path",` + tc.args + "}")
			if _, err := read.Execute(t.Context(), args, actor); err == nil {
				t.Error("read accepted conflicting scope")
			}
			if _, err := write.Execute(t.Context(), args, actor); err == nil {
				t.Error("write accepted conflicting scope")
			}
			if lookedUp.Load() != tc.lookup || queried.Load() != 0 || changed.Load() != 0 {
				t.Fatalf("lookups=%d, data=%d, write attempts=%d", lookedUp.Load(), queried.Load(), changed.Load())
			}
		})
	}
}
