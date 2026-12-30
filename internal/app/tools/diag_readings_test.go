package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOperatorNumbersStayOutOfModelToolContent(t *testing.T) {
	t.Setenv(EnvDiagReadingsBaseURL, "")
	t.Setenv(EnvDiagEvidenceToken, "static")
	manage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer revoked" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer caller" || r.URL.Query().Get("agent_id") != "7" || r.URL.Path != "/api/v1/projects/3/bpf/kernel-events" {
			t.Error("wrong actor or scope")
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	}))
	defer manage.Close()
	t.Setenv(EnvDiagEvidenceBaseURL, manage.URL)
	const audit = "审计字段和原始标签"
	reply := map[string]any{"id": "ds_09", "status": "success", "report": audit, "trace": audit, "evidence_ids": []string{"ev_001", "ev_002", "ev_003"}, "conclusion": map[string]any{"valid": false, "observation_conflict": "time_order", "root_cause": audit, "evidence_ids": []string{"ev_002", "ev_001"}},
		"citation_review": map[string]any{"project_id": "3", "agent_id": "7", "version": "readings/v1", "total": 2, "rows": []any{
			map[string]any{"id": "ev_001", "resource": 1, "kind": "http.request.duration.p95", "observed_at": "2026-12-29T19:43:35Z", "value": 77.789, "unit": "ms", "quality": "valid", "labels": audit},
			map[string]any{"id": "ev_002", "resource": 1, "kind": "http.request.duration.p95", "observed_at": "2026-12-29T19:44:35Z", "value": 21.525, "unit": "ms", "quality": "valid", "payload": audit}}}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "ds_09"})
			return
		}
		if r.URL.Path == "/v1/agent/sessions" {
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{reply}})
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer upstream.Close()
	d := NewDiagClient(pollConfig(upstream.URL))
	r := NewRegistry()
	r.Register(&DiagnoseMachineTool{Client: d})
	r.Register(&GetDiagnosisSessionTool{Client: d})
	r.Register(&ListRecentDiagnosisSessionsTool{Client: d})
	for _, tc := range []struct{ name, args string }{
		{"manage_get_diagnosis_session", `{"session_id":"ds_09"}`},
		{"manage_diagnose_machine", `{"ip":"127.0.0.1","question":"延迟变化"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := json.RawMessage(tc.args)
			model, op, err := r.ExecuteForChat(t.Context(), tc.name, args, &ToolContext{ProjectID: "3", RawJWT: "caller"})
			if err != nil || op == nil || strings.Contains(model, "77.789") || strings.Contains(model, "citation_review") || strings.Contains(model, audit) {
				t.Fatalf("tool = %q %v %v", model, op, err)
			}
			raw, err := r.Execute(t.Context(), tc.name, args, &ToolContext{})
			if err != nil || raw != model {
				t.Fatalf("model view changed %v %s", err, raw)
			}
			for _, actor := range []*ToolContext{nil, {}, {RawJWT: "caller"}, {ProjectID: "3"}, {ProjectID: "4", RawJWT: "caller"}, {ProjectID: "3", RawJWT: "revoked"}} {
				result, extra, e := r.ExecuteForChat(t.Context(), tc.name, args, actor)
				if e != nil || result != model || extra != nil {
					t.Error("readings available without current permission")
				}
			}
			view := op.Display(tc.name, model)
			if strings.Contains(view, "project_id") || strings.Contains(view, "agent_id") {
				t.Error("private scope visible")
			}
			if !strings.Contains(view, "77.789") || !strings.Contains(view, "21.525") || strings.Contains(view, audit) || !strings.Contains(view, `"diagnosis_review":"conflict"`) {
				t.Fatal(view)
			}
			if got := DiagnosisHistoryContent(tc.name, view); !strings.Contains(got, "conflict") || strings.Contains(got, "77.789") {
				t.Fatal(got)
			}
			for _, other := range []string{strings.Replace(model, "ds_09", "ds_11", 1), strings.Replace(model, "success", "running", 1), strings.Replace(model, "ev_001", "ev_004", 1), model[:20]} {
				if got := op.Display(tc.name, other); got != other {
					t.Fatal(got)
				}
			}
			if op.Display("other", model) != model || op.Display("manage_list_recent_diagnosis_sessions", model) != model {
				t.Fatal("wrong tool")
			}
		})
	}
	if _, op, err := r.ExecuteForChat(t.Context(), "manage_list_recent_diagnosis_sessions", json.RawMessage(`{}`), nil); err != nil || op != nil {
		t.Fatal("summary must omit readings")
	}
}
