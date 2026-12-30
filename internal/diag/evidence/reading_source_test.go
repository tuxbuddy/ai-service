package evidence

import (
	"encoding/json"
	"testing"
)

func TestReadingSourceIsTheVerifiedSnapshot(t *testing.T) {
	const id = uint64(9007199254740993)
	src := CitationSource{ProjectID: id, AgentID: 7}
	r := &Record{AgentID: 7, EvidenceID: "ev_001", ResourceID: "host", Kind: "memory.oom", Unit: "count", ObservedAt: "2026-12-29T00:00:00Z", Quality: "valid", Value: 1.0}
	ids := []string{"ev_001"}
	data := []*Record{r}
	for _, bad := range []CitationSource{{}, {ProjectID: 3}, {AgentID: 7}, {AgentID: 1, ProjectID: 3}} {
		if bad.Review(data, ids) != nil {
			t.Fatal("invalid binding")
		}
	}
	var wire map[string]any
	raw, err := json.Marshal(src.Review(data, ids))
	if err != nil || json.Unmarshal(raw, &wire) != nil || wire["project_id"] != "9007199254740993" || wire["agent_id"] != "7" {
		t.Fatalf("%v %s", err, raw)
	}
}
