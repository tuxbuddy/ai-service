package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

func TestDiagnosisReviewOnContinuation(t *testing.T) {
	const answer = `{"id":"ds_old","status":"success","trace":"仅供审计","report":"仅供审计","conclusion":{"status":"unverified","valid":false,"observation_conflict":"trend_direction","root_cause":"仅供审计"}}`
	for _, name := range []string{"manage_get_diagnosis_session", "diagnose_machine", "manage_read_spill"} {
		t.Run(name, func(t *testing.T) {
			hist := []*session.Message{
				{Role: "assistant", Parts: json.RawMessage(`[{"id":"tc1","name":"` + name + `","arguments":"{}"}]`)},
				{Role: "tool", Content: answer, Extra: mustJSON(ToolMeta{ToolCallID: "tc1", Name: name})},
			}
			s := &Service{cfg: &conf.Config{}, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}
			legacy := s.buildMessages(hist, "", nil)
			runtime := protocolFromSession(hist, nil, nil, 0)
			if len(legacy) < 1 || len(runtime) != 2 {
				t.Fatalf("history dropped: %d/%d", len(legacy), len(runtime))
			}
			for _, content := range []string{legacy[len(legacy)-1].Content, runtime[1].Content} {
				if name == "manage_read_spill" {
					if !strings.Contains(content, "仅供审计") {
						t.Fatal("changed unrelated tool")
					}
					continue
				}
				if strings.Contains(content, "仅供审计") || !strings.Contains(content, "trend_direction") || !strings.Contains(content, "复核") {
					t.Fatalf("unreviewed history passed to next model: %s", content)
				}
			}
			if hist[1].Content != answer {
				t.Fatal("mutated archived result")
			}
		})
	}
}
