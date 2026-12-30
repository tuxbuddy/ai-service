package evidence

import (
	"encoding/json"
	"testing"
)

func TestMissingScalarMustNotBecomeZero(t *testing.T) {
	for _, test := range []struct {
		name, fields string
		valid        bool
	}{
		{"absent", `"quality":"valid"`, false},
		{"null", `"quality":"valid","value":null`, false},
		{"unknown", `"value":0`, false},
		{"empty", `"value":32,"quality":"   "`, false},
		{"explicit zero", `"quality":"valid","value":0`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var src upstreamEvent
			blob := `{"observed_at":"2026-12-13T00:00:05Z","kind":"memory.oom","agent_id":1,"resource_id":"host","unit":"count",` + test.fields + `}`
			if err := json.Unmarshal([]byte(blob), &src); err != nil {
				t.Fatal(err)
			}
			row := NormalizeEvents([]upstreamEvent{src}, "5m")[0]
			if test.valid {
				if row.Value != float64(0) || row.Quality != QualityValid || row.Validate() != nil {
					t.Fatal(row)
				}
			} else if row.Value != nil || row.Quality != QualityError || row.Reason == "" || row.Validate() != nil {
				t.Fatalf("missing values promoted to valid: %v %s %s", row.Value, row.Quality, row.Reason)
			}
		})
	}
}
