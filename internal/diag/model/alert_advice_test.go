package model

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// These types describe the review fixtures only. They are not request types.
type advicePreview struct {
	Attempt string `json:"attempt_ref"`
	Target  string `json:"target"`
	Window  struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	} `json:"observed_window"`
	Records []*evidence.Record `json:"records"`
}

type adviceExample struct {
	Conclusion DiagnosisConclusion `json:"conclusion"`
	Claims     []struct {
		Hypothesis string   `json:"hypothesis"`
		Supporting []string `json:"supporting_ids"`
		Opposing   []string `json:"opposing_ids"`
	} `json:"claims"`
	Missing    []string `json:"missing"`
	NextChecks []string `json:"next_checks"`
}

func readAdviceFixture(t *testing.T, name string, dst any) {
	t.Helper()
	data, err := os.ReadFile("testdata/alert-advice/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) {
		t.Fatal("invalid JSON", name)
	}
	if err := dec.Decode(dst); err != nil {
		t.Fatal(err)
	}
}

func TestAlertAdvicePreview(t *testing.T) {
	var p advicePreview
	readAdviceFixture(t, "input", &p)
	if p.Target != "container-A" || p.Attempt != "attempt-2" || p.Window.Start.Format(time.RFC3339) != "2026-12-20T09:50:00Z" || p.Window.End.Sub(p.Window.Start) != 10*time.Minute {
		t.Fatalf("unexpected scope: %+v", p)
	}
	// Pin the entire visible projection, including label keys. No raw payload,
	// event ID, person, answer key, expected verdict or run identifier.
	want := []*evidence.Record{
		{EvidenceID: "ev_001", ResourceID: p.Target, Kind: "sched.runqlat", Value: 40.0, Unit: "milliseconds", Labels: map[string]any{"statistic": "p95", "samples": 120.0}},
		{EvidenceID: "ev_002", ResourceID: p.Target, Kind: "cpu.throttling", Value: 94.0, Unit: "count", Labels: map[string]any{"statistic": "delta", "samples": 2.0}},
		{EvidenceID: "ev_003", ResourceID: "host-A", Kind: "cpu.usage", Value: 38.0, Unit: "percent", Labels: map[string]any{"statistic": "mean", "samples": 60.0}},
	}
	for _, r := range want {
		r.Source = "fixture"
		r.ObservedAt = p.Window.End.Add(-time.Second).Format(time.RFC3339)
		r.Window = "10m"
		r.Quality = evidence.QualityValid
	}
	if !reflect.DeepEqual(p.Records, want) {
		t.Fatal("model-visible fields differ from the reviewed projection")
	}
	for _, r := range p.Records {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAlertAdviceReferences(t *testing.T) {
	var p advicePreview
	var a adviceExample
	readAdviceFixture(t, "input", &p)
	readAdviceFixture(t, "advice", &a)
	if err := a.Conclusion.SealObservation(p.Records); err != nil {
		t.Fatal(err)
	}
	if a.Conclusion.Status != ConclusionStatusUnverified || len(a.Conclusion.SuggestedActions) != 0 ||
		len(a.Claims) != 1 || a.Claims[0].Hypothesis == "" || len(a.Missing) == 0 ||
		!slices.Equal(a.NextChecks, []string{"read_quota_history", "read_concurrency_history"}) {
		t.Fatal("expected a tentative, read-only hypothesis with missing evidence")
	}
	claim := a.Claims[0]
	if !slices.Equal(claim.Supporting, []string{"ev_001", "ev_002"}) || !slices.Equal(claim.Opposing, []string{"ev_003"}) ||
		!slices.Equal(a.Conclusion.EvidenceIDs, slices.Concat(claim.Supporting, claim.Opposing)) {
		t.Fatal("claim roles or references changed")
	}
	// Project checks happen upstream. If a row is removed on reauthorization,
	// even a remaining valid citation cannot excuse a dangling reference.
	if err := a.Conclusion.SealObservation(p.Records[:2]); err == nil || a.Conclusion.Valid {
		t.Fatal("accepted a reference outside this snapshot")
	}
}

func TestAlertAdviceExpired(t *testing.T) {
	var p advicePreview
	var a adviceExample
	var blocked DiagnosisConclusion
	readAdviceFixture(t, "input", &p)
	readAdviceFixture(t, "advice", &a)
	readAdviceFixture(t, "blocked", &blocked)
	for _, r := range p.Records {
		r.Quality = evidence.QualityStale
		r.Value = nil
		r.Reason = "expired"
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Conclusion.SealObservation(p.Records); err == nil || a.Conclusion.Valid {
		t.Fatal("stale evidence cannot establish a cause")
	}
	if err := blocked.SealObservation(p.Records); err != nil {
		t.Fatal(err)
	}
	if blocked.Status != ConclusionStatusBlocked || len(blocked.SuggestedActions) > 0 || !slices.Contains(blocked.MissingStages, "root_cause") {
		t.Fatal("expected explicit refusal")
	}
}
