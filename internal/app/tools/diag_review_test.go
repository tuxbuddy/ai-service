package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The agent endpoint is an audit interface. Never send its trace or
// rejected suggestions to another model as tool results.
func TestDiagnosisReviewToolBoundary(t *testing.T) {
	const audit = "原始建议仅限审计"
	rejected := map[string]any{"id": "ds_1", "status": "success", "report": audit, "trace": audit, "evidence_ids": []string{"ev_001"}, "conclusion": map[string]any{
		"valid": false, "status": "unverified", "observation_conflict": "time_order", "invalid_reason": audit, "root_cause": audit, "suggested_actions": []string{audit},
	}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agent/sessions":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "ds_1"})
		case r.URL.Path == "/v1/agent/sessions/ds_1":
			_ = json.NewEncoder(w).Encode(rejected)
		case r.URL.Path == "/v1/agent/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{rejected, map[string]any{"id": "ds_2", "status": "running", "trace": audit}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	client := NewDiagClient(pollConfig(upstream.URL))
	reg := NewRegistry()
	reg.Register(&DiagnoseMachineTool{Client: client})
	reg.Register(&GetDiagnosisSessionTool{Client: client})
	reg.Register(&ListRecentDiagnosisSessionsTool{Client: client})
	for _, tc := range []struct{ name, args string }{
		{"manage_diagnose_machine", `{"ip":"127.0.0.1","question":"核对时延"}`},
		{"manage_get_diagnosis_session", `{"session_id":"ds_1"}`},
		{"manage_list_recent_diagnosis_sessions", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := reg.Execute(t.Context(), tc.name, json.RawMessage(tc.args), &ToolContext{})
			if err != nil || strings.Contains(body, audit) || strings.Contains(body, `"trace"`) ||
				!strings.Contains(body, `"observation_conflict":"time_order"`) || !strings.Contains(body, `"diagnosis_review":"conflict"`) || !strings.Contains(body, `"status":"success"`) {
				t.Fatalf("unexpected chat tool output %s %v", body, err)
			}
			if tc.name != "manage_list_recent_diagnosis_sessions" && (!strings.Contains(body, "ev_001") || !strings.Contains(body, "复核")) {
				t.Fatalf("missing review guidance: %s", body)
			}
		})
	}
	raw, err := client.SessionJSON(t.Context(), "ds_1")
	if err != nil || !strings.Contains(string(raw), audit) || !strings.Contains(string(raw), `"trace"`) {
		t.Fatalf("lost raw archive %v", err)
	}
}

func TestDiagnosisReviewListReplay(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"normal", `{"status":"success","report":"原始内容","conclusion":{"valid":true,"status":"unverified","root_cause":"原始内容"}}`, "unverified"},
		{"blocked", `{"status":"success","conclusion":{"valid":true,"status":"blocked"}}`, "blocked"},
		{"invalid", `{"status":"success","conclusion":{"valid":false,"status":"unverified"}}`, "invalid"},
		{"conflict", `{"status":"success","conclusion":{"valid":false,"observation_conflict":"time_order"}}`, "conflict"},
		{"legacy", `{"status":"success","report":"原始内容"}`, "legacy"},
		{"running", `{"status":"running","trace":"原始内容"}`, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var row map[string]any
			if err := json.Unmarshal([]byte(tc.input), &row); err != nil {
				t.Fatal(err)
			}
			view := sessionsForChat(map[string]any{"sessions": []any{row}})
			encoded, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			live := string(encoded)
			replay := DiagnosisHistoryContent("manage_list_recent_diagnosis_sessions", live)
			if !strings.Contains(live, `"diagnosis_review":"`+tc.want+`"`) || strings.Contains(live, "原始内容") || replay != live {
				t.Fatalf("review changed on replay: live=%s history=%s", live, replay)
			}
		})
	}
}

func TestDiagnosisReviewSessionStates(t *testing.T) {
	const hidden = "不应呈现"
	const valid = "建议核对原始观测"
	for _, tc := range []struct {
		name, status, conclusion, report, want string
		keep                                   bool
	}{
		{"waiting", "running", "", "", "pending", false},
		{"failure", "failed", "", "", "failed", false},
		{"legacy", "success", "", valid, "legacy", true},
		{"legacy contradiction", "success", "", "延迟从99ms升至6ms", "conflict", false},
		{"legacy root", "success", `{"valid":true,"status":"unverified","root_cause":"耗时从99ms升至6ms"}`, hidden, "conflict", false},
		{"legacy advice", "success", `{"valid":true,"status":"unverified","suggested_actions":["耗时从99ms升至6ms"]}`, hidden, "conflict", false},
		{"invalid status", "other", "", hidden, "invalid", false},
		{"legacy nested audit", "success", `{"valid":true,"status":"unverified","trace":"不应呈现","invalid_reason":"不应呈现"}`, valid, "unverified", true},
		{"unknown shape", "success", `{"valid":"true","root_cause":"不应呈现"}`, hidden, "invalid", false},
		{"invalid", "success", `{"valid":false,"invalid_reason":"不应呈现"}`, hidden, "invalid", false},
		{"refusal", "success", `{"valid":true,"status":"blocked","root_cause":"不应呈现"}`, hidden, "blocked", false},
		{"self certified", "success", `{"valid":true,"status":"verified","root_cause":"不应呈现"}`, hidden, "invalid", false},
		{"unknown review", "success", `{"valid":true,"observation_conflict":"不应呈现","status":"unverified"}`, hidden, "conflict", false},
		{"normal", "success", `{"valid":true,"status":"unverified","root_cause":"待核对的候选"}`, valid, "unverified", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"id": "ds_2", "trace": hidden, "status": tc.status, "report": tc.report, "diagnosis_review": "spoof"}
			if tc.conclusion != "" {
				body["conclusion"] = json.RawMessage(tc.conclusion)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(body) }))
			defer server.Close()
			got, err := NewDiagClient(pollConfig(server.URL)).getSession(t.Context(), "ds_2")
			raw, _ := json.Marshal(got)
			if err != nil || got["diagnosis_review"] != tc.want || strings.Contains(string(raw), hidden) || strings.Contains(string(raw), "99ms") || strings.Contains(string(raw), valid) != tc.keep {
				t.Fatalf("review state %v %s", err, raw)
			}
			if tc.name == "normal" && !strings.Contains(string(raw), "待核对的候选") {
				t.Error("lost supported proposal")
			}
		})
	}
}
