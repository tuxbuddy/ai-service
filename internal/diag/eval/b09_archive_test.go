package eval

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type b09Reply struct {
	ID           string `json:"id"`
	Prompt       string `json:"prompt_sha256"`
	Observations string `json:"observations_sha256"`
	Body         string `json:"wire_body_sha256"`
	Output       string `json:"output_sha256"`
	Status       int    `json:"http_status"`
	Answer       string `json:"answer"`
}

func b09Read(t *testing.T, name string, dst any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../../docs/reports/b09", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatal(err)
	}
}

func b09Same(t *testing.T, name string, got, want any) {
	t.Helper()
	a, errA := json.Marshal(got)
	b, errB := json.Marshal(want)
	if errA != nil || errB != nil || string(a) != string(b) {
		t.Fatalf("cannot reproduce %s, check the archived answers and scoring version", name)
	}
}

func b09SHA(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}

// The same local ID can represent different readings in consecutive requests.
// Audit original occurrences before Normalize trims and deduplicates them.
func b09Refs(obs []blindObservation, ids []string) map[string]int {
	quality := map[string]string{}
	for _, o := range obs {
		quality[o.ID] = o.Quality
	}
	counts := map[string]int{}
	for _, id := range ids {
		q, ok := quality[id]
		if !ok {
			q = "absent"
		}
		counts[q]++
	}
	return counts
}

func TestB09ReferenceScope(t *testing.T) {
	input := []blindObservation{{ID: "ev_001", Quality: "stale"}, {ID: "ev_002", Quality: "unsupported"}}
	// ev_006 is legitimate in a conflict case only. Never search a global index.
	got := b09Refs(input, []string{"ev_006", "ev_002", "ev_001", "ev_001"})
	b09Same(t, "per-snapshot references", got, map[string]int{"absent": 1, "stale": 2, "unsupported": 1})
	if len(b09Refs(input, nil)) != 0 {
		t.Fatal("filled in a missing citation")
	}
}

// Replay the visible answers through the real client, parser and scorer.
// No model, external endpoint, API credential or live data is required.
func TestB09ArchivedBaseline(t *testing.T) {
	cases := b09Cases(t)
	var replies []b09Reply
	var blind, replay, rescored Report
	var matrix CoverageMatrix
	b09Read(t, "responses", &replies)
	b09Read(t, "blind", &blind)
	b09Read(t, "rescore", &rescored)
	b09Read(t, "replay", &replay)
	b09Read(t, "coverage", &matrix)
	if len(replies) != len(cases) || len(blind.Cases) != len(cases) || blind.Model != "Qwen3-4B-Q4_K_M" {
		t.Fatal("mismatched calibration records")
	}
	if blind.RootCauseHitRuleVersion != "root-cause-hit/v3" || replay.RootCauseHitRuleVersion != blind.RootCauseHitRuleVersion ||
		blind.FalsePositives != 1 || rescored.FalsePositives != 0 || !rescored.GeneratedAt.After(blind.GeneratedAt) {
		t.Fatal("keep the original baseline separate from the offline rescore")
	}

	refs := map[string]int{}
	cited, allVisible := 0, 0
	for i, r := range replies {
		msg, err := modelMessages(&cases[i], true)
		if err != nil || r.ID != cases[i].ID || r.Prompt != b09SHA(msg[0].Content) ||
			r.Observations != b09SHA(msg[1].Content) || r.Output != b09SHA(r.Answer) || r.Status != http.StatusOK {
			t.Fatalf("mismatched input or answer for %s", cases[i].ID)
		}
		var visible []blindObservation
		if err := json.Unmarshal([]byte(msg[1].Content), &visible); err != nil {
			t.Fatal(err)
		}
		c, err := parseLLMConclusion(r.Answer)
		if err != nil || c == nil || len(c.EvidenceIDs) == 0 {
			continue
		}
		cited++
		counts := b09Refs(visible, c.EvidenceIDs)
		if counts["absent"] == 0 {
			allVisible++
		}
		for q, n := range counts {
			refs[q] += n
		}
		t.Logf("%s: %v", r.ID, counts)
	}
	t.Logf("cited=%d/%d fully visible=%d/%d occurrences=%v", cited, len(cases), allVisible, len(cases), refs)

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		i := int(calls.Add(1) - 1)
		body, err := io.ReadAll(io.LimitReader(req.Body, 1<<16))
		if err != nil || i >= len(replies) || req.Method != "POST" || req.URL.Path != "/v1/chat/completions" || b09SHA(string(body)) != replies[i].Body {
			t.Errorf("unexpected request at index %d", i)
			http.Error(w, "request mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		content, _ := json.Marshal(replies[i].Answer)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s}}]}`, content)
	}))
	defer server.Close()

	got, err := Run(t.Context(), cases, Config{Mode: ModeBlind, Now: func() time.Time { return rescored.GeneratedAt },
		LLM: &LLMOptions{Model: blind.Model, BaseURL: server.URL + "/v1", APIKey: "offline-test", TimeoutSec: 10}})
	if err != nil || int(calls.Load()) != len(cases) {
		t.Fatalf("replay mismatch: %v", err)
	}
	for i := range got.Cases {
		// Network latency is recorded only at inference time.
		got.Cases[i].DurationMS = 0
		old := blind.Cases[i]
		old.DurationMS = 0
		if old.ID == "oom-kill-counter" {
			if old.VerdictOutcome != OutcomeFalsePositive || got.Cases[i].VerdictOutcome != OutcomeMismatch || got.Cases[i].Pass {
				t.Fatal("negating a candidate is not the requested refusal")
			}
		} else {
			b09Same(t, old.ID, got.Cases[i], old)
		}
	}
	// These archived reports predate the observation cross-check. Pin the
	// old version too. Every answer, score and count must still reproduce.
	if blind.ObservationRuleVersion != "observation/v1" || replay.ObservationRuleVersion != "observation/v1" ||
		rescored.ObservationRuleVersion != "observation/v1" || rescored.RootCauseHitRuleVersion != "root-cause-hit/v4" {
		t.Fatal("unexpected historical version")
	}
	wantBlind := rescored
	wantBlind.ObservationRuleVersion = "observation/v2"
	b09Same(t, "offline rescore", got, wantBlind)
	fake, err := Run(t.Context(), cases, Config{Mode: ModeFake, Now: func() time.Time { return replay.GeneratedAt }})
	if err != nil {
		t.Fatal(err)
	}
	wantFake := replay
	wantFake.RootCauseHitRuleVersion = RootCauseHitRuleVersion
	wantFake.ObservationRuleVersion = "observation/v2"
	b09Same(t, "replay report", fake, wantFake)
	// Preserve the v3 reason text. Only the wording of one failure changes.
	cov := BuildCoverage(cases, &replay, &blind, nil)
	cov.GeneratedAt = matrix.GeneratedAt
	if err := cov.Validate(); err != nil {
		t.Fatal(err)
	}
	b09Same(t, "coverage", cov, matrix)
	updated := BuildCoverage(cases, fake, got, nil)
	if err := updated.Validate(); err != nil {
		t.Fatal(err)
	}
	b09Same(t, "coverage counts", updated.Counts, matrix.Counts)
}
