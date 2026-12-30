package diagagent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

// Use the HTTP session, real evidence adapter and SQLite case store.
// Upstream evidence and model turns are deterministic test inputs.
func TestObservationConflictSessionAndArchive(t *testing.T) {
	t.Setenv("DIAGAGENT_API_TOKEN", "")
	ev := fakeEvidenceManage(t)
	const valid = "内存耗尽触发 OOM Kill"
	const contradicted = "事务写入延迟从92.8ms升至6.2ms"
	for _, tc := range []struct {
		name, report, root string
		reject             bool
	}{
		{"root", "模型给出的待核对建议", contradicted, true},
		{"narrative", contradicted, valid, true},
		{"report only", contradicted, "", true},
		{"missing citation", contradicted, valid, true},
		{"control", "建议复核原始内存事件", valid, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCaseStore(t)
			var seen [][]ChatMessage
			reply := conclusionReply(tc.report, "机器负载高", tc.root, []string{"ev_001"})
			switch tc.name {
			case "report only":
				reply = conclusionReply(tc.report, "", "", nil)
			case "missing citation":
				reply = conclusionReply(tc.report, "机器负载高", tc.root, nil)
			}
			llm := scriptedLLM(t, []string{reply}, &seen)
			cfg := diagTestRoot(llm.URL)
			cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{BaseURL: ev.URL, Token: "svc-token", MaxChars: 4000}, ev.Client())
			cfg.caseStore = store
			srv := NewHTTPServer(cfg)
			t.Cleanup(srv.store.Stop)
			t.Cleanup(func() { srv.cancelBase() })
			mux := http.NewServeMux()
			srv.Register(mux)
			api := httptest.NewServer(mux)
			defer api.Close()
			endpoint := api.URL + "/v1/agent/sessions"
			response, err := api.Client().Post(endpoint, "application/json", strings.NewReader(`{"ip":"10.0.0.7","q":"机器负载高"}`))
			if err != nil {
				t.Fatal(err)
			}
			var creation struct {
				ID string `json:"id"`
			}
			err = json.NewDecoder(response.Body).Decode(&creation)
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusCreated || creation.ID == "" {
				t.Fatalf("create %d %v", response.StatusCode, err)
			}
			end := time.Now().Add(10 * time.Second)
			var result *Session
			for time.Now().Before(end) {
				r, err := api.Client().Get(endpoint + "/" + creation.ID)
				if err != nil {
					t.Fatal(err)
				}
				var view Session
				err = json.NewDecoder(r.Body).Decode(&view)
				r.Body.Close()
				if r.StatusCode != http.StatusOK || err != nil {
					t.Fatalf("read %d %v", r.StatusCode, err)
				}
				if view.Status == SessionSuccess || view.Status == SessionFailed {
					result = &view
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if result == nil || result.Status != SessionSuccess || result.Conclusion == nil {
				t.Fatalf("missing session result: %+v", result)
			}
			rows := listAll(t, store)
			if len(rows) != 1 || rows[0].Conclusion == nil {
				t.Fatalf("archive: %+v", rows)
			}
			item := rows[0]
			if tc.reject {
				if result.Conclusion.Valid || item.Conclusion.Valid || !strings.Contains(result.Conclusion.InvalidReason, "变化方向") ||
					result.Conclusion.RootCause != tc.root || item.Conclusion.RootCause != tc.root {
					t.Fatalf("expected audit only: %+v", result.Conclusion)
				}
				if !strings.Contains(result.Report, "观测冲突") || strings.Contains(result.Report, tc.report) || strings.Contains(item.ExecutionRecord, tc.report) {
					t.Fatalf("operator report should explain conflict: %q %q", result.Report, item.ExecutionRecord)
				}
				if item.RootCause != "" || item.Plan != "" || item.Verification.Status != incident.VerifyUnverified ||
					strings.Contains(strings.Join(item.StagesCompleted, ","), incident.StageRootCause) {
					t.Fatalf("unsafe case: %+v", item)
				}
			} else if !result.Conclusion.Valid || result.Report != tc.report || item.RootCause != tc.root || item.Plan == "" {
				t.Fatalf("lost supported result: %+v", item)
			}
		})
	}
}
