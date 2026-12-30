package diagagent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

func TestCitationGeneratedAfterCheckingReply(t *testing.T) {
	const observed = "2026-12-29T12:12:03Z"
	data := []*evidence.Record{
		{EvidenceID: "ev_001", Kind: "memory.oom", ObservedAt: observed, AgentID: 7, ResourceID: "hidden", Quality: "valid", Unit: "count", Value: 1.0},
		{EvidenceID: "ev_002", Kind: "process.exit_code", ObservedAt: observed, AgentID: 7, ResourceID: "hidden", Quality: "valid", Unit: "code", Value: 137.0},
	}
	for _, tc := range []struct {
		name, cause, status string
		valid               bool
	}{
		{"tentative", "发生过内存事件，需进一步核实退出原因", "unverified", true},
		{"blocked", "证据不足，无法归因", "blocked", true},
		{"conflict", "退出码 137（SIGSEGV）", "unverified", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &RunOutcome{source: evidence.CitationSource{ProjectID: 3, AgentID: 7}, EvidenceIDs: evidenceIDList(data), Report: tc.cause}
			c := &model.DiagnosisConclusion{Phenomenon: "发生退出", RootCause: tc.cause, Status: tc.status, Confidence: "low", EvidenceIDs: []string{"ev_002"}}
			finalizeConclusion(c, data, out, "退出原因", nil)
			view := out.CitationReview
			if c.Valid != tc.valid || !view.Matches(out.EvidenceIDs) || view.ProjectID != 3 || view.AgentID != 7 || view.Total != 1 || view.Rows[0].ID != "ev_002" || *view.Rows[0].Value != 137 {
				t.Fatalf("%+v %+v", c, view)
			}
			st := NewSessionStore()
			defer st.Stop()
			sess, err := st.Create("192.0.2.9", "异常退出")
			if err != nil {
				t.Fatal(err)
			}
			st.MarkRunning(sess.ID)
			st.SetArchiveMeta(sess.ID, out.EvidenceIDs, nil)
			st.SetConclusion(sess.ID, c)
			st.SetCitationReview(sess.ID, view)
			if live, _ := st.Get(sess.ID); live.CitationReview != nil {
				t.Fatal("readings before success")
			}
			st.FinishSuccess(sess.ID, out.Report)
			*view.Rows[0].Value = 17
			snapshot, _ := st.Get(sess.ID)
			if snapshot.CitationReview == nil || *snapshot.CitationReview.Rows[0].Value != 137 {
				t.Fatal("view was not detached from the runner")
			}
			*snapshot.CitationReview.Rows[0].Value = 18
			snapshot.EvidenceIDs[0] = "ev_099"
			again, _ := st.Get(sess.ID)
			if *again.CitationReview.Rows[0].Value != 137 || again.EvidenceIDs[0] != "ev_001" || st.ListRecent(1)[0].CitationReview != nil {
				t.Fatal("view was exposed or mutable")
			}
			for _, credential := range []string{"", "test-agent"} {
				server := &HTTPServer{cfg: &Root{}, store: st, apiToken: credential}
				req := httptest.NewRequest(http.MethodGet, "/v1/agent/sessions/"+sess.ID, nil)
				req.SetPathValue("id", sess.ID)
				if credential != "" {
					req.Header.Set("Authorization", "Bearer "+credential)
				}
				rr := httptest.NewRecorder()
				server.authMiddleware(server.handleGetSession)(rr, req)
				if rr.Code != 200 || strings.Contains(rr.Body.String(), "citation_review") != (credential != "") || !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
					t.Fatal("wrong session disclosure")
				}
			}
			raw, _ := json.Marshal(again.CitationReview)
			if strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), tc.cause) {
				t.Fatal(string(raw))
			}
		})
	}
	out := &RunOutcome{}
	finalizeConclusion(nil, data, out, "缺少回答", nil)
	if out.CitationReview != nil {
		t.Fatal("missing reply inherited a citation")
	}
}

func TestCitationNoCrossSessionCopy(t *testing.T) {
	st := NewSessionStore()
	defer st.Stop()
	sess, _ := st.Create("192.0.2.10", "测试")
	st.MarkRunning(sess.ID)
	st.SetArchiveMeta(sess.ID, []string{"ev_001", "ev_002"}, nil)
	st.SetConclusion(sess.ID, &model.DiagnosisConclusion{EvidenceIDs: []string{"ev_002"}})
	view := (evidence.CitationSource{ProjectID: 3, AgentID: 7}).Review([]*evidence.Record{{AgentID: 7, EvidenceID: "ev_001", ResourceID: "r1", ObservedAt: "2026-12-29T00:00:00Z", Kind: "memory.oom", Quality: "valid", Unit: "count", Value: 0.0}}, []string{"ev_001"})
	if view == nil {
		t.Fatal("test needs a valid review")
	}
	st.SetCitationReview(sess.ID, view)
	got, _ := st.Get(sess.ID)
	if got.CitationReview != nil {
		t.Fatal("not cited in this conclusion")
	}
	st.SetConclusion(sess.ID, &model.DiagnosisConclusion{EvidenceIDs: []string{"ev_001"}})
	st.SetCitationReview(sess.ID, view)
	st.FinishFailed(sess.ID, "retry")
	got, _ = st.Get(sess.ID)
	if got.CitationReview != nil {
		t.Fatal("readings returned on failed session")
	}
}
