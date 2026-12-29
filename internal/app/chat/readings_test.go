package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

func TestOperatorCitationOnlyInToolDetails(t *testing.T) {
	const answer = `{"id":"ds_old","status":"success","evidence_ids":["ev_001"],"trace":"不能公开","report":"不能公开","conclusion":{"status":"unverified","valid":false,"observation_conflict":"trend_direction","root_cause":"不能公开"}}`
	subject := evidence.CitationSource{ProjectID: 3, AgentID: 7}
	allow := func(got evidence.CitationSource) bool { return got == subject }
	item := &tools.OperatorReadings{SessionID: "ds_old", Review: subject.Review([]*evidence.Record{
		{EvidenceID: "ev_001", ObservedAt: "2026-12-29T19:43:35Z", AgentID: 7, ResourceID: "不能公开", Kind: "http.request.duration.p95", Unit: "ms", Value: 77.789, Quality: "valid"},
	}, []string{"ev_001"})}
	for _, name := range []string{"manage_get_diagnosis_session", "diagnose_machine"} {
		t.Run(name, func(t *testing.T) {
			meta := ToolMeta{ToolCallID: "tc1", Name: name, Readings: item}
			hist := []*session.Message{
				{Role: "assistant", Parts: json.RawMessage(`[{"id":"tc1","name":"` + name + `","arguments":"{}"}]`)},
				{Role: "tool", Content: answer, Extra: mustJSON(meta)},
			}
			stored := hist[1]
			s := &Service{cfg: &conf.Config{}, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}
			legacy := s.buildMessages(hist, "", nil)
			runtime := protocolFromSession(hist, nil, nil, 0)
			if len(legacy) < 1 || len(runtime) != 2 {
				t.Fatal("missing history")
			}
			for _, text := range []string{legacy[len(legacy)-1].Content, runtime[1].Content, ToolHistoryContent(stored)} {
				if strings.Contains(text, "77.789") || strings.Contains(text, "不能公开") || strings.Contains(text, "citation_review") || !strings.Contains(text, "trend_direction") {
					t.Fatalf("unexpected model content: %s", text)
				}
			}
			display := *stored
			PrepareToolDisplay(&display, allow)
			for _, check := range []tools.ReadingAccess{nil, func(evidence.CitationSource) bool { return false }} {
				rev := *stored
				PrepareToolDisplay(&rev, check)
				raw := mustJSON(rev)
				if strings.Contains(string(raw), "operator_readings") || strings.Contains(string(raw), "77.789") || !strings.Contains(rev.Content, "trend_direction") {
					t.Fatal("revocation did not suppress only readings")
				}
			}
			if !strings.Contains(display.Content, "77.789") || strings.Contains(display.Content, "不能公开") || strings.Contains(string(display.Extra), "operator_readings") || !strings.Contains(display.Content, "trend_direction") || !strings.Contains(string(display.Extra), "tc1") {
				t.Fatalf("display: %s %s", display.Content, display.Extra)
			}
			if stored.Content != answer || !strings.Contains(string(stored.Extra), "77.789") {
				t.Fatal("mutated archive")
			}
			for _, change := range []func(*ToolMeta){
				func(meta *ToolMeta) { meta.Name = "manage_list_recent_diagnosis_sessions" },
				func(meta *ToolMeta) { meta.Denied = true }, func(meta *ToolMeta) { meta.Approved = boolPtr(false) },
				func(meta *ToolMeta) { meta.ErrorClass = "unknown" },
				func(meta *ToolMeta) {
					meta.Readings = &tools.OperatorReadings{SessionID: "ds_other", Review: item.Review}
				},
			} {
				altered := meta
				change(&altered)
				msg := &session.Message{Role: "tool", Name: name, Content: answer, Extra: mustJSON(altered)}
				PrepareToolDisplay(msg, allow)
				if strings.Contains(msg.Content, "77.789") || strings.Contains(string(msg.Extra), "77.789") || strings.Contains(msg.Content, "不能公开") {
					t.Fatal(msg.Content, string(msg.Extra))
				}
			}
		})
	}
}
