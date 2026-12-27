package eval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

func TestBlindInputsNeverIncludeScoringHints(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for k := range cases {
		c := &cases[k]
		raw, err := blindInput(c)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		const hidden = "PRIVATE_LABEL_DO_NOT_SEND"
		c.ID, c.Title, c.Injection, c.Scenario, c.Environment, c.Phenomenon, c.ExpectedRootCause, c.FaultClass = hidden, hidden, hidden, hidden, hidden, hidden, hidden, hidden
		c.Presets = []string{hidden}
		c.ExpectedAliases = []string{hidden}
		c.ExpectedEvidenceIDs = []string{hidden}
		for _, e := range c.Evidence {
			e.EventID = hidden
			e.Reason = hidden
			e.Source = hidden
			e.Labels = map[string]any{"hint": hidden}
			e.ArtifactRef = hidden
			e.Payload = hidden
		}
		msgs, err := modelMessages(c, true)
		if err != nil || len(msgs) != 2 || msgs[1].Content != raw || strings.Contains(msgs[0].Content+msgs[1].Content, hidden) {
			t.Fatalf("case %d: expected labels and metadata must have no effect, err=%v", k, err)
		}
	}
	a := &cases[0]
	a.Evidence = append(a.Evidence, a.Evidence[0])
	if _, err := blindInput(a); err == nil {
		t.Fatal("accepted ambiguous evidence IDs")
	}
	a.Evidence = a.Evidence[:1]
	a.Evidence[0].EvidenceID = "ev_private-answer"
	if _, err := blindInput(a); err == nil {
		t.Fatal("accepted identifying reference")
	}
}

func TestNonMatchingDiagnosisDoesNotCountAsRefusal(t *testing.T) {
	c := &FaultCase{ID: "negative", ExpectedRootCause: "磁盘拥堵", ExpectedVerdict: VerdictRefuse, ExpectedEvidenceIDs: []string{"ev_001"}}
	for _, status := range []string{model.ConclusionStatusVerified, model.ConclusionStatusBlocked, model.ConclusionStatusUnverified} {
		a := &model.DiagnosisConclusion{Phenomenon: "延迟升高", RootCause: "内存泄漏", Status: status, EvidenceIDs: []string{"ev_001"}}
		if err := a.Seal(c.ExpectedEvidenceIDs); err != nil {
			t.Fatal(err)
		}
		r := scoreCase(c, a, "")
		if r.Pass || r.VerdictOutcome == OutcomeReasonableRefusal || !r.IncorrectAttribution {
			t.Fatalf("unrelated attribution counted as refusal: %+v", r)
		}
	}
	a := fakeConclusion(c)
	a.Phenomenon = "服务延迟"
	if err := a.Seal(c.ExpectedEvidenceIDs); err != nil {
		t.Fatal(err)
	}
	r := scoreCase(c, a, "")
	if !r.Pass || r.IncorrectAttribution || r.ReferenceSupported {
		t.Fatalf("actual refusal: %+v", r)
	}
}

func TestBlindHTTPFailureKeepsStratumAndNoSecret(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	var sample FaultCase
	for _, c := range cases {
		if c.IsNegative() {
			sample = c
			break
		}
	}
	if !sample.IsNegative() {
		t.Fatal("need negative sample")
	}
	sample.Injection = "HIDDEN_INJECTION"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 || strings.Contains(body.Messages[1].Content, sample.Injection) {
			t.Error("request leaked intervention or invalid request")
		}
		http.Error(w, "PRIVATE_ENDPOINT_DETAILS", http.StatusBadRequest)
	}))
	defer server.Close()
	rep, err := Run(context.Background(), []FaultCase{sample}, Config{Mode: ModeBlind, LLM: &LLMOptions{Model: "local-double", APIKey: "local-test", BaseURL: server.URL, TimeoutSec: 5}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := rep.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if rep.ExecutionErrors != 1 || rep.Passed != 0 || rep.NegativeCases != 1 || rep.PositiveCases != 0 || rep.Cases[0].VerdictOutcome != OutcomeError || strings.Contains(string(b), "PRIVATE_ENDPOINT_DETAILS") {
		t.Fatalf("unexpected error accounting: %s", b)
	}
	m := BuildCoverage([]FaultCase{sample}, nil, rep, nil)
	if m.Classes[0].Replay.Status != CoverageNotRun || m.Classes[0].LiveModel.Status != CoverageFailed || m.Classes[0].E2E.Status != CoverageNotRun {
		t.Fatalf("mixed layers %+v", m)
	}
}

func TestCorrectLabelWithoutUsableObservation(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.IsNegative() {
			continue
		}
		r := runFake(&c)
		if !r.ReferenceSupported || !r.Pass {
			t.Fatalf("unexpected positive %s %+v", c.ID, r)
		}
		for _, e := range c.Evidence {
			e.Quality = "stale"
			e.Value = nil
			e.Reason = "out of range"
		}
		a := fakeConclusion(&c)
		if err := a.Seal(c.AvailableEvidenceIDs()); err != nil {
			t.Fatal(err)
		}
		if r := scoreCase(&c, a, ""); r.ReferenceSupported || r.Pass || !r.CitesEvidence {
			t.Fatalf("stale data cannot support cause %+v", r)
		}
		return
	}
	t.Fatal("missing positive sample")
}

func TestBlindRequiresExplicitCredentialAndDoesNotInventCauses(t *testing.T) {
	if _, err := Run(t.Context(), nil, Config{Mode: ModeBlind, LLM: &LLMOptions{Model: "m", BaseURL: "http://127.0.0.1:1"}}); err == nil || !strings.Contains(err.Error(), "DIAGEVAL_LLM_API_KEY") {
		t.Fatalf("blind accepted implicit credentials: %v", err)
	}
	c := &FaultCase{ID: "missing", ExpectedRootCause: "磁盘饱和", ExpectedVerdict: VerdictRefuse}
	r := scoreCase(c, model.NewMissingConclusion("延迟", nil), "")
	if r.Pass || r.IncorrectAttribution || r.ReferenceSupported || r.VerdictOutcome == OutcomeReasonableRefusal {
		t.Fatalf("missing output counted as a diagnosis or refusal: %+v", r)
	}
}

func TestCoverageIsScopedByModeAndMechanism(t *testing.T) {
	cases := []FaultCase{{ID: "x", FaultClass: "disk"}, {ID: "y", FaultClass: "cpu"}}
	r := &Report{Mode: ModeFake, Cases: []CaseResult{{ID: "x", Pass: true}, {ID: "y", Pass: true}}}
	b := *r
	b.Mode = ModeBlind
	e := verifiedExample(t, cases, "cpu", E2ELayer)
	m := BuildCoverage(cases, r, &b, e)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.LiveMode != ModeBlind || m.LiveClassesPassed != 2 || m.ReplayClassesPassed != 2 || m.E2EClassesPassed != 1 ||
		m.Classes[1].Class != "disk" || m.Classes[1].E2E.Status != CoverageNotRun {
		t.Fatalf("inaccurate coverage %+v", m)
	}
	if md := m.Markdown(); !strings.Contains(md, "模型盲测（blind）") || strings.Contains(md, "实测模型（llm）") || strings.Contains(md, "-mode=fake") {
		t.Fatalf("blind layer is mislabeled: %s", md)
	}
	m = BuildCoverage(cases, &b, r, nil)
	if m.LiveMode != "" || m.LiveClassesPassed != 0 || m.ReplayClassesPassed != 0 || m.Classes[0].LiveModel.Status != CoverageNotRun || m.Classes[0].Replay.Status != CoverageNotRun {
		t.Fatalf("swapped reports accepted: %+v", m)
	}
	b.Mode = ModeLLM
	m = BuildCoverage(cases, nil, &b, nil)
	if m.LiveMode != ModeLLM || !strings.Contains(m.Markdown(), "带提示模型（llm）") {
		t.Fatal("hinted baseline mislabeled")
	}
	b.Cases = append(b.Cases, b.Cases[0])
	m = BuildCoverage(cases, nil, &b, nil)
	if m.LiveClassesPassed != 0 || m.Classes[0].LiveModel.Status != CoverageFailed {
		t.Fatal("duplicate case results accepted")
	}
}

func TestUnstructuredModelOutputHasNoCitations(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"final_report\":\"尚待检查\"}"}}]}`))
	}))
	defer server.Close()
	rep, err := Run(context.Background(), cases[:1], Config{Mode: ModeBlind, LLM: &LLMOptions{Model: "local-test", APIKey: "local-test", BaseURL: server.URL, TimeoutSec: 5}})
	if err != nil {
		t.Fatal(err)
	}
	row := rep.Cases[0]
	if rep.Passed != 0 || rep.ExecutionErrors != 0 || rep.InvalidConclusions != 1 || row.Evidence.Recall != 0 ||
		len(row.ActualEvidenceIDs) > 0 || row.CitesEvidence || row.ReferenceSupported || row.IncorrectAttribution {
		t.Fatalf("unstructured response did not claim any evidence: %+v", row)
	}
}

func TestBlindRequiresSingleConclusionAndLabelsFormat(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := modelMessages(&cases[0], true)
	if err != nil || len(msgs) != 2 || strings.Contains(msgs[0].Content, "final_report") || !strings.Contains(msgs[0].Content, `{"conclusion":`) || !strings.Contains(msgs[0].Content, `status 只允许填 "unverified" 或 "blocked"`) {
		t.Fatalf("ambiguous structured output format: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake := fakeConclusion(&cases[0])
		body, e := json.Marshal(map[string]any{"conclusion": fake})
		if e != nil {
			t.Error(e)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(body)}}}})
	}))
	defer server.Close()
	rep, err := Run(context.Background(), cases[:1], Config{Mode: ModeBlind, LLM: &LLMOptions{Model: "local|stub\n<tag>", APIKey: "isolated", BaseURL: server.URL, TimeoutSec: 5}})
	if err != nil {
		t.Fatal(err)
	}
	md := rep.Markdown()
	if rep.PromptVersion != blindPromptVersion || !strings.Contains(md, blindPromptVersion) || strings.Contains(md, "<tag>") || !strings.Contains(md, "local&#124;stub") || rep.Passed != 1 || !rep.Cases[0].ReferenceSupported {
		t.Fatalf("missing model identity, evidence or prompt context: %+v", rep)
	}
}

func TestObservationOnlyCannotBeReportedAsVerified(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	c := cases[0]
	if c.IsNegative() {
		t.Fatal("expected positive fixture")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fakeConclusion(&c)
		body.Status = model.ConclusionStatusVerified
		body.Valid = true
		content, e := json.Marshal(map[string]any{"conclusion": body})
		if e != nil {
			t.Error(e)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}}}})
	}))
	defer server.Close()
	for _, mode := range []string{ModeBlind, ModeLLM} {
		v, e := Run(t.Context(), cases[:1], Config{Mode: mode, LLM: &LLMOptions{Model: "local", APIKey: "test", BaseURL: server.URL, TimeoutSec: 4}})
		if e != nil {
			t.Fatal(e)
		}
		row := v.Cases[0]
		if v.UnsupportedVerifications != 1 || v.Passed != 0 || v.ExecutionErrors != 0 || v.InvalidConclusions != 1 ||
			!row.RootCauseHit || row.AnswerStatus != "verified" || row.ReferenceSupported || row.ConclusionValid ||
			!strings.Contains(v.Markdown(), "未经独立复核") || !strings.Contains(row.InvalidReason, "独立复核") {
			t.Fatalf("self-verified observation counted: %+v", v)
		}
		coverage := BuildCoverage(cases[:1], nil, v, nil)
		if coverage.LiveClassesPassed != 0 || coverage.Classes[0].LiveModel.Status != CoverageFailed {
			t.Fatal("counted as success")
		}
	}
}
