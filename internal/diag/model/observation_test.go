package model

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

func TestSealObservationNeedsIndependentVerificationAndVisibleEvidence(t *testing.T) {
	good := &evidence.Record{EvidenceID: "ev_001", ResourceID: "a", Kind: "memory.oom", ObservedAt: "2026-12-13T08:00:05Z", Quality: "valid", Value: 2}
	stale := &evidence.Record{EvidenceID: "ev_002", ResourceID: "a", Kind: "memory.oom", ObservedAt: "2026-12-13T07:00:05Z", Quality: "stale", Reason: "expired"}
	bad := *good
	bad.Value = nil
	records := []*evidence.Record{good, stale}
	for _, tc := range []struct {
		name, status string
		ids          []string
		rows         []*evidence.Record
		reject       string
	}{
		{"supported", " unverified ", []string{"ev_001"}, records, ""},
		{"cites limitation too", "", []string{"ev_001", "ev_002"}, records, ""},
		{"self confirmed", " VERIFIED ", []string{"ev_001"}, records, "独立复核"},
		{"stale only", "unverified", []string{"ev_002"}, records, "有效观测"},
		{"no value", "unverified", []string{"ev_001"}, []*evidence.Record{&bad}, "有效观测"},
		{"refusal", "blocked", []string{"ev_002"}, records, ""},
		{"no attribution", "blocked", nil, nil, ""},
		{"invented ID", "blocked", []string{"ev_001"}, nil, "未提供"},
		{"no observations", "unverified", nil, nil, "有效观测"},
		{"truncated record", "unverified", []string{"ev_002"}, records[:1], "会话外"},
		{"ambiguous ID", "unverified", []string{"ev_001"}, []*evidence.Record{good, good}, "重复"},
		{"nil record", "unverified", []string{"ev_001"}, []*evidence.Record{nil}, "缺少"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &DiagnosisConclusion{Phenomenon: "event", RootCause: "one", Status: tc.status, EvidenceIDs: tc.ids, Valid: true, InvalidReason: "untrusted"}
			err := c.SealObservation(tc.rows)
			if tc.reject == "" {
				if err != nil || !c.Valid || c.InvalidReason != "" {
					t.Fatalf("%+v, %v", c, err)
				}
			} else if err == nil || c.Valid || !strings.Contains(c.InvalidReason, tc.reject) {
				t.Fatalf("want rejected for %s, got %+v, %v", tc.reject, c, err)
			}
		})
	}
	// The general schema still represents separately verified archive entries.
	approved := &DiagnosisConclusion{Phenomenon: "event", RootCause: "one", Status: ConclusionStatusVerified, EvidenceIDs: []string{"ev_001"}}
	if err := approved.Seal([]string{"ev_001"}); err != nil || !approved.Valid {
		t.Fatal(err)
	}
}
