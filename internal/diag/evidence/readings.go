package evidence

import (
	"math"
	"regexp"
	"sort"
	"time"
)

// CitationSource travels only between the diagnostic agent and the chat
// backend. Use decimal strings to preserve 64-bit IDs through JSON gateways.
type CitationSource struct {
	ProjectID uint64 `json:"project_id,omitempty,string"`
	AgentID   uint64 `json:"agent_id,omitempty,string"`
}

func (s CitationSource) Known() bool { return s.ProjectID > 0 && s.AgentID > 0 }

// Review binds readings to the resolved project and a single agent. A
// handoff without a verified source must not expose any operator data.
func (s CitationSource) Review(records []*Record, ids []string) *CitationReview {
	if !s.Known() {
		return nil
	}
	for _, r := range records {
		if r == nil || r.AgentID != s.AgentID {
			return nil
		}
	}
	review := NewCitationReview(records, ids)
	if review != nil {
		review.CitationSource = s
	}
	return review
}

// CitationReview is an operator view of the records actually passed to the
// diagnostic agent. A citation records what the answer refers to, not support
// for its conclusion. Never copy arbitrary strings, payloads or labels.
type CitationReview struct {
	CitationSource
	Version string    `json:"version"`
	Total   int       `json:"total"`
	Rows    []Reading `json:"rows"`
}

type Reading struct {
	ID         string   `json:"id"`
	Resource   int      `json:"resource"` // Opaque number scoped to this snapshot.
	Kind       string   `json:"kind"`
	ObservedAt string   `json:"observed_at"`
	Value      *float64 `json:"value,omitempty"`
	Unit       string   `json:"unit,omitempty"`
	Quality    string   `json:"quality"`
}

const reviewVersion = "readings/v1"
const maxReviewRows = 12
const maxSnapshotRows = 500

var readingID = regexp.MustCompile(`^ev_[0-9]{3,12}$`)

// The Manage bpf-event/v1 vocabulary plus the measured diagnostic fixtures.
// A known unit alone does not make it valid for this metric.
var readingUnits = map[string]string{
	"sched.runqlat":                      "nanoseconds",
	"blockio.latency":                    "microseconds",
	"blockio.error":                      "count",
	"net.tcp_retrans":                    "count",
	"memory.oom":                         "count",
	"vfs.read":                           "microseconds",
	"vfs.write":                          "microseconds",
	"vfs.open":                           "microseconds",
	"vfs.fsync":                          "microseconds",
	"memory.major_fault":                 "count",
	"memory.direct_reclaim":              "microseconds",
	"net.skb_drop":                       "count",
	"irq.hardirq":                        "microseconds",
	"irq.softirq":                        "microseconds",
	"sched.wakeup_latency":               "nanoseconds",
	"sched.migrations":                   "count",
	"disk.smart":                         "count",
	"memory.edac":                        "count",
	"cpu.throttling":                     "percent",
	"blockio.q2g":                        "microseconds",
	"blockio.q2d":                        "microseconds",
	"blockio.d2c":                        "microseconds",
	"blockio.io_size":                    "bytes",
	"kernel.hung_task":                   "count",
	"kernel.softlockup":                  "count",
	"profile.oncpu":                      "count",
	"cpu.max":                            "cores",
	"cpu.stat.throttled_periods":         "%",
	"host.cpu.utilization":               "%",
	"http.request.duration.p95":          "ms",
	"http.request.rate":                  "req/s",
	"memory.current":                     "B",
	"memory.max":                         "B",
	"memory.events.local.oom_kill.delta": "count",
	"process.exit_code":                  "code",
	"host.memory.available":              "KiB",
	"memory.events.local.oom_kill":       "count",
	"transaction.write.p99":              "ms",
	"sqlite.begin_immediate.p99":         "ms",
	"sqlite.commit.p99":                  "ms",
	"replica.sync_ack.p99":               "ms",
	"replica.fsync.p99":                  "ms",
	"transaction.rate":                   "txn/s",
}

func readingKindMatches(kind, unit string) bool {
	expected, ok := readingUnits[kind]
	return ok && expected == unit
}

func (r Reading) check() (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, r.ObservedAt)
	if err != nil || t.IsZero() || t.UTC().Format(time.RFC3339Nano) != r.ObservedAt || t.Year() < 1 ||
		!readingID.MatchString(r.ID) || r.Resource < 1 || r.Resource > maxSnapshotRows || !readingKindMatches(r.Kind, r.Unit) || !IsValidQuality(r.Quality) {
		return time.Time{}, false
	}
	if r.Quality != QualityValid {
		return t, r.Value == nil
	}
	return t, r.Value != nil && !math.IsNaN(*r.Value) && math.Abs(*r.Value) <= 9007199254740991
}

// Matches also applies to the second boundary: the response of a remote
// diagnostic agent. Recheck membership and order before retaining any rows.
func (c *CitationReview) Matches(ids []string) bool {
	if c == nil || c.Version != reviewVersion || len(c.Rows) == 0 || len(c.Rows) > maxReviewRows ||
		len(c.Rows) > c.Total || c.Total > len(ids) || len(ids) > maxSnapshotRows {
		return false
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !readingID.MatchString(id) || allowed[id] {
			return false
		}
		allowed[id] = true
	}
	var previous time.Time
	for _, r := range c.Rows {
		t, ok := r.check()
		if !ok || !allowed[r.ID] || t.Before(previous) {
			return false
		}
		delete(allowed, r.ID)
		previous = t
	}
	return true
}

func (c *CitationReview) Clone() *CitationReview {
	if c == nil {
		return nil
	}
	out := *c
	out.Rows = append([]Reading(nil), c.Rows...)
	for i, row := range out.Rows {
		if row.Value != nil {
			v := *row.Value
			out.Rows[i].Value = &v
		}
	}
	return &out
}

// NewCitationReview binds to the precise snapshot shown to the model. A
// malformed citation set, including an ambiguous ID, cannot populate a view.
func NewCitationReview(records []*Record, cited []string) *CitationReview {
	if len(records) == 0 || len(records) > maxSnapshotRows || len(cited) == 0 || len(cited) > maxSnapshotRows {
		return nil
	}
	wanted := make(map[string]bool, len(cited))
	for _, id := range cited {
		wanted[id] = true
	}
	review := &CitationReview{Version: reviewVersion, Total: len(wanted)}
	type target struct {
		agent    uint64
		resource string
	}
	resources := make(map[target]int)
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		if rec == nil {
			return nil
		}
		ids = append(ids, rec.EvidenceID)
		if !wanted[rec.EvidenceID] {
			continue
		}
		delete(wanted, rec.EvidenceID)
		if rec.Validate() != nil {
			continue
		}
		key := target{rec.AgentID, rec.ResourceID}
		if resources[key] == 0 {
			resources[key] = len(resources) + 1
		}
		t, _ := time.Parse(time.RFC3339Nano, rec.ObservedAt)
		row := Reading{ID: rec.EvidenceID, Resource: resources[key], ObservedAt: t.UTC().Format(time.RFC3339Nano), Kind: rec.Kind, Quality: rec.Quality, Unit: rec.Unit}
		if rec.Quality == QualityValid {
			// Manage returns JSON numbers, never parse model prose as a measurement.
			v, ok := rec.Value.(float64)
			if !ok {
				continue
			}
			row.Value = &v
		}
		if _, ok := row.check(); ok {
			review.Rows = append(review.Rows, row)
		}
	}
	if len(wanted) != 0 {
		return nil
	}
	sort.SliceStable(review.Rows, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, review.Rows[i].ObservedAt)
		b, _ := time.Parse(time.RFC3339Nano, review.Rows[j].ObservedAt)
		return a.Before(b)
	})
	if len(review.Rows) > maxReviewRows {
		review.Rows = review.Rows[:maxReviewRows]
	}
	if !review.Matches(ids) {
		return nil
	}
	return review
}
