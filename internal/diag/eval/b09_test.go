package eval

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func b09Cases(t *testing.T) []FaultCase {
	t.Helper()
	cases, err := LoadCorpusDir("testdata/b09")
	if err != nil || len(cases) != 12 {
		t.Fatalf("B09 corpus: size=%d err=%v", len(cases), err)
	}
	return cases
}

func TestB09CalibrationSet(t *testing.T) {
	cases := b09Cases(t)
	want := map[string]string{}
	for _, class := range []string{"cgroup-cpu-throttling", "oom-kill", "write-latency-backend-storage"} {
		want[class] = VerdictRootCause
		want[class+"-counter"] = VerdictRefuse
		want[class+"-conflict"] = VerdictUncertain
		want[class+"-stale"] = VerdictRefuse
	}

	for _, c := range cases {
		if want[c.ID] != c.EffectiveVerdict() || want[c.Class()] != VerdictRootCause ||
			(c.ID != c.Class() && c.ID != c.Class()+"-counter" && c.ID != c.Class()+"-conflict" && c.ID != c.Class()+"-stale") {
			t.Fatalf("%s: unexpected stratum or class", c.ID)
		}
		for _, e := range c.Evidence {
			if e.Source != "fixture" || e.ResourceID != "object-A" || e.Window != "10m" {
				t.Fatalf("%s: non-fixture observation", c.ID)
			}
			if _, err := time.Parse(time.RFC3339, e.ObservedAt); err != nil {
				t.Fatal(err)
			}
			_, numeric := e.Value.(float64)
			if e.Quality == "valid" && !numeric || e.Quality != "valid" && e.Value != nil {
				t.Fatalf("%s: only valid scalar observations may carry numbers", c.ID)
			}
		}
	}
	r, err := Run(t.Context(), cases, Config{Mode: ModeFake})
	if err != nil {
		t.Fatal(err)
	}
	m := BuildCoverage(cases, r, nil, nil)
	if r.Passed != 12 || r.PositiveCases != 3 || r.ReasonableRefusals != 6 || r.ReasonableUncertain != 3 ||
		m.ClassCount != 3 || m.ReplayClassesPassed != 3 || m.Counts["live_model"].Run != 0 ||
		m.Counts[RealFaultLayer].Run != 0 || m.Counts[E2ELayer].Run != 0 {
		t.Fatalf("unexpected coverage: %+v", m)
	}
}

// Freeze the reviewed projection before the first model run. No case metadata,
// answer key or resource identifier is part of the model's observations.
func TestB09BlindProjection(t *testing.T) {
	h := sha256.New()
	for _, c := range b09Cases(t) {
		msgs, err := modelMessages(&c, true)
		if err != nil || len(msgs) != 2 || msgs[0].Role != "system" || msgs[1].Role != "user" {
			t.Fatalf("%s: invalid blind input: %v", c.ID, err)
		}
		if fmt.Sprintf("%x", sha256.Sum256([]byte(msgs[0].Content))) != "995348f263be64da7b517305749abb6536735e90eac7716b0c080796c7946ddd" {
			t.Fatal("blind prompt changed, collect a separate baseline")
		}
		var visible []blindObservation
		if err := json.Unmarshal([]byte(msgs[1].Content), &visible); err != nil || len(visible) != len(c.Evidence) {
			t.Fatalf("%s: lost observations: %v", c.ID, err)
		}
		for i, v := range visible {
			e := c.Evidence[i]
			if v.ID != e.EvidenceID || v.Resource != "r1" || v.Quality != e.Quality ||
				v.Kind != e.Kind || v.Unit != e.Unit || v.ObservedAt != e.ObservedAt || v.Window != e.Window || v.Value != e.Value {
				t.Fatalf("%s: incorrect observation %d", c.ID, i)
			}
		}
		fmt.Fprintf(h, "%s %x\n", c.ID, sha256.Sum256([]byte(msgs[1].Content)))
		c.ID, c.Title, c.FaultClass, c.ExpectedRootCause, c.ExpectedVerdict = "hidden", "hidden", "hidden", "hidden", "hidden"
		c.ExpectedAliases, c.ExpectedEvidenceIDs, c.CounterEvidence = []string{"hidden"}, []string{"hidden"}, []string{"hidden"}
		changed, err := modelMessages(&c, true)
		if err != nil || !reflect.DeepEqual(changed, msgs) {
			t.Fatal("scoring metadata affected blind input")
		}
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != "e7bc6e28d40bd474e0331aa4d5812ac327edb6dc5e5692ca5767cc61b958e80a" {
		t.Fatal("B09 projection changed, re-review before sending")
	}
}
