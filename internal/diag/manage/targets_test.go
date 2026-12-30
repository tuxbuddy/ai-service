package manage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

func TestExecutorVerifiesReturnedTargets(t *testing.T) {
	sample := func() map[string]any {
		return map[string]any{"task_id": 100, "agent_id": 7, "ip": "192.0.2.7", "status": "success", "result": map[string]any{"exit_code": 0, "stdout": "only-if-matched"}}
	}
	for _, tc := range []struct {
		name  string
		field string
		value any
		want  string
	}{
		{"correct", "ip", "::ffff:c000:207", "ok"},
		{"different instance", "agent_id", 9, "reject"},
		{"missing instance", "agent_missing", true, "reject"},
		{"different address", "ip", "192.0.2.8", "reject"},
		{"wrong task", "task_id", 101, "reject"},
		{"wrong project", "project_id", 4, "reject"},
		{"wrong action", "action", "other", "reject"},
		{"wrong attempt", "attempt_id", 2, "reject"},
		{"duplicate", "targets", []any{sample(), sample()}, "reject"},
		{"empty", "targets", []any{}, "reject"},
		{"status", "status", "failed", "failed"},
		{"nonzero", "result", map[string]any{"exit_code": 7}, "failed"},
		{"malformed", "result", map[string]any{"exit_code": "not available"}, "failed"},
		{"empty result", "result", nil, "failed"},
		{"legacy", "result", map[string]any{"content": "legacy report"}, "ok"},
		{"legacy omitted code", "result", map[string]any{"status": "SUCCESS"}, "ok"},
		{"contradiction", "result", map[string]any{"status": "FAILED", "exit_code": 0}, "failed"},
		{"null exit", "result", map[string]any{"exit_code": nil}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeManage{}
			handler := f.handler(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/ops-tasks/100" {
					handler(w, r)
					return
				}
				row := sample()
				task := map[string]any{"id": 100, "project_id": 3, "action": "run_artifact", "attempt_id": 1, "status": "success", "targets": []any{row}}
				switch tc.field {
				case "project_id", "action", "attempt_id", "targets":
					task[tc.field] = tc.value
				default:
					row[tc.field] = tc.value
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"task": task}})
			}))
			defer srv.Close()
			ex := newTestExecutor(t, srv.URL, nil)
			result, err := ex.Execute(t.Context(), []string{"192.0.2.7"}, "test")
			if err != nil || result == nil {
				t.Fatal(err)
			}
			switch tc.want {
			case "ok":
				if result.Status != model.StatusSuccess || result.ExitCode != 0 || len(result.Results) != 1 {
					t.Errorf("valid result rejected %v", result)
				}
			case "reject":
				if result.Status == model.StatusSuccess || len(result.Results) > 0 || strings.Contains(result.Output+result.Msg, "only-if-matched") {
					t.Errorf("accepted result from a different source: %s", result.Status)
				}
			default:
				if result.Status != model.StatusFailed || result.ExitCode == 0 {
					t.Errorf("status %s, exit %d", result.Status, result.ExitCode)
				}
			}
		})
	}
}

func TestTaskScopeAllAgentsAndTimeout(t *testing.T) {
	scoped := taskScope{project: 3, hosts: map[uint64]string{7: "192.0.2.7", 8: "192.0.2.8"}}
	one := TargetView{TaskID: 100, AgentID: 7, IP: "::ffff:c000:207", Status: "success", Result: json.RawMessage(`{"exit_code":0}`)}
	two := TargetView{TaskID: 100, AgentID: 8, IP: "192.0.2.8", Status: "success", Result: json.RawMessage(`{"exit_code":7}`)}
	both := &TaskView{ID: 100, ProjectID: 3, AttemptID: 1, Action: "run_artifact", Status: "success", Targets: []TargetView{two, one}}
	if !scoped.matches(both) {
		t.Fatal("complete reports rejected")
	}
	ex := &Executor{}
	if result := ex.aggregate(both, nil); result.Status != model.StatusFailed || result.ExitCode != 7 || len(result.Results) != 2 {
		t.Fatal("failure of one agent must be visible")
	}
	for _, subset := range [][]TargetView{{one}, {two}, {one, one}, {two, one, two}, {}} {
		both.Targets = subset
		if scoped.matches(both) {
			t.Fatal("accepted incomplete or duplicate reports")
		}
	}
	f := &fakeManage{taskStatuses: []string{"running"}, targets: []TargetView{one}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	ex = newTestExecutor(t, srv.URL, nil)
	if got := ex.tryPartial(100, scoped); got != nil {
		t.Fatal("timeout disclosed unbound output")
	}
	delete(scoped.hosts, 8)
	if partial := ex.tryPartial(100, scoped); partial == nil || partial.Status != model.StatusTimeout || len(partial.Results) != 1 {
		t.Fatal("complete timeout report not retained")
	}
}

func TestExecutorRejectsMismatchedAcknowledgement(t *testing.T) {
	for _, stage := range []string{"dispatch", "poll"} {
		t.Run(stage, func(t *testing.T) {
			f := &fakeManage{}
			base := f.handler(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "dispatch" && strings.HasSuffix(r.URL.Path, "/ops-tasks") {
					_, _ = w.Write(okEnvelope(map[string]any{"task": map[string]any{"id": 100, "project_id": 4, "attempt_id": 1, "action": "run_artifact"}}))
					return
				}
				if r.URL.Path == "/api/v1/ops-tasks/100" {
					if stage == "dispatch" {
						t.Error("unexpected poll")
					}
					_, _ = w.Write(okEnvelope(map[string]any{"task": map[string]any{"id": 101, "project_id": 3, "attempt_id": 1, "action": "run_artifact", "status": "success"}}))
					return
				}
				base(w, r)
			}))
			defer srv.Close()
			ex := newTestExecutor(t, srv.URL, nil)
			result, err := ex.Execute(t.Context(), []string{"192.0.2.7"}, "test")
			if err != nil || result == nil || result.Status != model.StatusDispError || len(result.Results) > 0 {
				t.Fatalf("accepted unrelated task: %v, %v", result, err)
			}
		})
	}
}
