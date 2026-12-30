package eval

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestObservationConflictLLMNarrative(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	reply := fakeConclusion(&cases[0])
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, err := json.Marshal(map[string]any{"conclusion": reply, "final_report": "时延从70ms升至5ms"})
		if err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}}}})
	}))
	defer llm.Close()
	result, err := Run(t.Context(), cases[:1], Config{Mode: ModeLLM, LLM: &LLMOptions{Model: "local", APIKey: "test", BaseURL: llm.URL, TimeoutSec: 4}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Passed != 0 || result.InvalidConclusions != 1 || result.ReferenceSupported != 0 || result.ObservationConflicts != 1 || result.Cases[0].ObservationConflict != "trend_direction" {
		t.Fatalf("narrative contradiction counted as supported: %+v", result)
	}
}

func TestObservationConflictBlindUsesConclusionOnly(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	reply := fakeConclusion(&cases[0])
	for _, extra := range []any{"耗时从15ms升至3ms", map[string]any{"text": "耗时从15ms升至3ms"}} {
		content, err := json.Marshal(map[string]any{"conclusion": reply, "final_report": extra})
		if err != nil {
			t.Fatal(err)
		}
		llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}}}})
		}))
		report, err := Run(t.Context(), cases[:1], Config{Mode: ModeBlind, LLM: &LLMOptions{Model: "local", APIKey: "test", BaseURL: llm.URL, TimeoutSec: 4}})
		llm.Close()
		if err != nil || report.Passed != 1 || report.ExecutionErrors != 0 || report.ObservationConflicts != 0 {
			t.Fatalf("blind score depended on unrequested field: %+v, %v", report, err)
		}
	}
}

func TestObservationConflictCannotPassAsRefusal(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for i := range cases {
		f := &cases[i]
		if f.EffectiveVerdict() != VerdictRefuse {
			continue
		}
		reply := fakeConclusion(f)
		reply.Phenomenon = "耗时从17ms上升至4ms"
		if err := reply.SealObservation(f.Evidence); err == nil {
			t.Fatal("inconsistent observation")
		}
		row := scoreCase(f, reply, "")
		if row.Pass || row.ConclusionValid || row.ReferenceSupported || row.VerdictOutcome != OutcomeMismatch || row.ObservationConflict != "trend_direction" {
			t.Fatalf("counted as reasonable refusal: %+v", row)
		}
		return
	}
	t.Fatal("refusal case required")
}

func TestObservationConflictReport(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	sample := cases[0]
	const contradiction = "，事务写入 P99 从92.8ms升至6.2ms"
	reply := fakeConclusion(&sample)
	reply.RootCause += contradiction
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, err := json.Marshal(map[string]any{"conclusion": reply})
		if err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}}}})
	}))
	defer llm.Close()
	for _, mode := range []string{ModeBlind, ModeLLM} {
		report, err := Run(t.Context(), cases[:1], Config{Mode: mode, LLM: &LLMOptions{Model: "local", APIKey: "test", BaseURL: llm.URL, TimeoutSec: 4}})
		if err != nil {
			t.Fatal(err)
		}
		row := report.Cases[0]
		if report.Passed != 0 || report.ExecutionErrors != 0 || report.InvalidConclusions != 1 || report.ReferenceSupported != 0 ||
			report.RootCauseHits != 1 || row.Pass || row.ReferenceSupported || row.ConclusionValid || !row.RootCauseHit ||
			row.ActualRootCause != reply.RootCause || !strings.Contains(row.InvalidReason, "变化方向") {
			t.Fatalf("word match cannot override direct contradiction: %+v", row)
		}
		data, err := report.JSON()
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Count int `json:"observation_conflicts"`
			Rows  []struct {
				Code string `json:"observation_conflict"`
			} `json:"cases"`
		}
		if err = json.Unmarshal(data, &wire); err != nil || wire.Count != 1 || len(wire.Rows) != 1 || wire.Rows[0].Code != "trend_direction" ||
			report.ObservationRuleVersion != "observation/v2" || !strings.Contains(report.Markdown(), "| 观测冲突 | 1 |") {
			t.Fatalf("missing observation conflict in %s report: %s", mode, data)
		}
		if strings.Contains(report.Markdown(), "未覆盖关键参考证据") {
			t.Fatal("a fact conflict must not be mislabeled as missing citations")
		}
		if coverage := BuildCoverage(cases[:1], nil, report, nil); coverage.LiveClassesPassed != 0 {
			t.Fatal("misleading class result")
		}
	}
}
