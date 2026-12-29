package manage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

func TestExecutorProjectBoundary(t *testing.T) {
	f := &fakeManage{taskStatuses: []string{"success"}, targets: []TargetView{{AgentID: 7, IP: "192.0.2.7", Status: "success", Result: json.RawMessage(`{"exit_code":0}`)}}}
	handler := f.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("keyword") == "192.0.2.8" {
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":8,"ip":"192.0.2.8","project_id":4}]}}`))
			return
		}
		handler(w, r)
	}))
	defer srv.Close()
	locked := newTestExecutor(t, srv.URL, func(c *Config) { c.ProjectID = 3 })
	res, err := locked.Execute(t.Context(), []string{"192.0.2.8"}, "test")
	if err != nil || res.Status != model.StatusDispError {
		t.Errorf("other project dispatched: %v, %v", res, err)
	}
	f.mu.Lock()
	if f.uploads != 0 || len(f.creates) != 0 {
		t.Error("project mismatch must stop before upload")
	}
	f.mu.Unlock()
	auto := newTestExecutor(t, srv.URL, nil)
	res, err = auto.Execute(t.Context(), []string{"192.0.2.7", "192.0.2.8"}, "test")
	if err != nil || res.Status != model.StatusFailed || len(res.Results) != 2 || res.Results[1].IP != "192.0.2.8" || res.Results[1].ExitCode == 0 {
		t.Fatalf("mixed project result %v, %v", res, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.creates) != 1 || f.createProjects[0] != 3 {
		t.Fatal("unexpected task")
	}
	ids := f.creates[0]["agent_ids"].([]uint64)
	if len(ids) != 1 || ids[0] != 7 {
		t.Fatalf("sent %v", ids)
	}
}
