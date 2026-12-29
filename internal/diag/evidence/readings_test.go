package evidence

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func sampleReading(i int) *Record {
	return &Record{EvidenceID: fmt.Sprintf("ev_%03d", i), Kind: "memory.current", ResourceID: "hidden-container", AgentID: 100,
		Value: float64(i), Unit: "B", Quality: QualityValid, ObservedAt: time.Unix(1780000000+int64(i), 0).UTC().Format(time.RFC3339),
		Source: "hidden-device", Labels: map[string]any{"pid": 12345, "comm": "hidden-process"}, Payload: "hidden-payload", ArtifactRef: "hidden-artifact", EventID: "hidden-event"}
}

func TestCitationMembershipChronologyAndRedaction(t *testing.T) {
	a, b, c, uncited := sampleReading(1), sampleReading(2), sampleReading(3), sampleReading(4)
	a.Value = float64(0)
	b.ObservedAt = "2026-12-29T23:00:23.111+08:00"
	b.AgentID = 22
	c.ResourceID = "another"
	keys := []string{b.EvidenceID, a.EvidenceID, c.EvidenceID}
	view := NewCitationReview([]*Record{b, c, a, uncited}, keys)
	if !view.Matches(keys) || len(view.Rows) != 3 {
		t.Fatalf("unexpected view %v", view)
	}
	x, y, z := view.Rows[0], view.Rows[1], view.Rows[2]
	if x.ID != "ev_001" || *x.Value != 0 || y.ID != "ev_003" || z.ID != "ev_002" || z.ObservedAt != "2026-12-29T15:00:23.111Z" || x.Resource == z.Resource || x.Resource == y.Resource || y.Resource == z.Resource {
		t.Fatal(view)
	}
	b.Value = "hidden-value"
	data, err := json.Marshal(view)
	if err != nil || strings.Contains(string(data), "hidden") || strings.Contains(string(data), "ev_004") || strings.Contains(string(data), "12345") {
		t.Fatal(string(data), err)
	}
	for _, mutation := range []func(*CitationReview){
		func(x *CitationReview) { x.Rows[1].ID = x.Rows[0].ID }, func(x *CitationReview) { x.Rows[1].Quality = "stale" },
		func(x *CitationReview) {
			x.Rows[1].ObservedAt = x.Rows[2].ObservedAt
			x.Rows[2].ObservedAt = x.Rows[0].ObservedAt
		},
		func(x *CitationReview) { x.Rows[0].Resource = 0 }, func(x *CitationReview) { x.Rows[0].Resource = 501 },
		func(x *CitationReview) { x.Rows[0].Kind = "hidden" }, func(x *CitationReview) { x.Rows[0].Unit = "ms" }, func(x *CitationReview) { x.Rows[0].Unit = "hidden" },
		func(x *CitationReview) { x.Rows[1].Value = nil }, func(x *CitationReview) { x.Version = "readings/v2" },
		func(x *CitationReview) { x.Total = 2 }, func(x *CitationReview) { x.Total = 4 }, func(x *CitationReview) { *x.Rows[1].Value = math.NaN() },
	} {
		d := view.Clone()
		mutation(d)
		if d.Matches(keys) || !view.Matches(keys) {
			t.Fatalf("invalid view or modified original: %v", d)
		}
	}
}

func TestCitationUnknownQualityAndMissingNumber(t *testing.T) {
	for _, quality := range []string{QualityError, QualityStale, QualityUnsupported} {
		a := sampleReading(1)
		a.Quality = quality
		a.Reason = "not a valid number"
		view := NewCitationReview([]*Record{a}, []string{a.EvidenceID})
		if view == nil || view.Rows[0].Quality != quality || view.Rows[0].Value != nil {
			t.Fatalf("%+v", view)
		}
	}
	for _, entry := range []any{"unknown", nil, math.Inf(1), math.NaN(), 1e29, []any{42.0}} {
		a, b := sampleReading(1), sampleReading(2)
		a.Value = entry
		view := NewCitationReview([]*Record{a, b}, []string{a.EvidenceID, b.EvidenceID})
		if view == nil || view.Total != 2 || len(view.Rows) != 1 || view.Rows[0].ID != b.EvidenceID {
			t.Fatal(view)
		}
	}
}

func TestCitationCappingAndAmbiguity(t *testing.T) {
	var records []*Record
	var ids []string
	for i := 30; i > 0; i-- {
		r := sampleReading(i)
		ids = append(ids, r.EvidenceID)
		records = append(records, r)
	}
	view := NewCitationReview(records, ids)
	if !view.Matches(ids) || len(view.Rows) != 12 || view.Total != 30 || view.Rows[0].ID != "ev_001" || view.Rows[11].ID != "ev_012" {
		t.Fatal(view)
	}
	if NewCitationReview(append(records, records[0]), ids) != nil || NewCitationReview(records, append(ids, "ev_500")) != nil || NewCitationReview(records, []string{"ev_001\n"}) != nil || NewCitationReview(append(records, nil), ids) != nil {
		t.Fatal("invalid or ambiguous reference accepted")
	}
}

func TestCitationMaterializedFromExactPrompt(t *testing.T) {
	recs := []*Record{sampleReading(1), sampleReading(2)}
	s := &Snapshot{Records: recs}
	raw, shown := s.RenderPromptWithRecords(0)
	if len(shown) != 2 {
		t.Fatal(len(shown))
	}
	_, limited := s.RenderPromptWithRecords(strings.Index(raw, "[ev_002]") + 4)
	if len(limited) != 1 {
		t.Fatalf("need to exercise truncation, got %d", len(limited))
	}
	if NewCitationReview(limited, []string{"ev_002"}) != nil || NewCitationReview(limited, []string{"ev_001"}) == nil {
		t.Fatal("cited records not bound to injected snapshot")
	}
}
