package target_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/manage"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// Exercise every consumer. Never start any actual task in these tests.
func TestExactIPLookupAcrossConsumers(t *testing.T) {
	const addr = "192.0.2.7"
	row := func(n, p int, ip string) map[string]any {
		return map[string]any{"id": n, "project_id": p, "ip": ip, "hostname": "near"}
	}
	good := row(1, 3, addr)
	other := row(2, 3, addr+"0")
	full := []any{good}
	for i := 1; i < 20; i++ {
		full = append(full, row(i+2, 3, fmt.Sprintf("192.0.2.%d", i+90)))
	}
	for _, tc := range []struct {
		name             string
		exact, ambiguous any
		list             []any
		ok               bool
	}{
		{"current", true, false, []any{good}, true},
		{"legacy exact", nil, nil, []any{other, good}, true},
		{"equivalent", true, false, []any{row(1, 3, "::ffff:c000:207")}, true},
		{"empty", true, false, []any{}, false},
		{"only similar", nil, nil, []any{other}, false},
		{"legacy partial", nil, nil, full, false},
		{"ambiguous", true, true, []any{good, row(3, 4, addr)}, false},
		{"legacy ambiguous", nil, nil, []any{good, row(3, 3, addr)}, false},
		{"legacy alias ambiguity", nil, nil, []any{good, row(3, 3, "::ffff:c000:207")}, false},
		{"bad id", nil, nil, []any{row(0, 3, addr)}, false},
		{"missing scope", nil, nil, []any{row(1, 0, addr)}, false},
		{"mislabeled", true, false, []any{other, good}, false},
		{"partial response", true, true, []any{good}, false},
		{"repeated", true, false, []any{good, good}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/instances/quick-search" || r.URL.Query().Get("keyword") != addr || r.Method != http.MethodGet {
					t.Error("unexpected operation")
					w.WriteHeader(400)
					return
				}
				if r.URL.Query().Get("exact_ip") == "true" {
					count.Add(1)
				}
				data := map[string]any{"list": tc.list}
				if tc.exact != nil {
					data["exact_ip"] = tc.exact
					data["ambiguous"] = tc.ambiguous
					switch len(tc.list) {
					case 0:
						delete(data, "list")
					case 1:
						data["match"] = tc.list[0]
						delete(data, "list")
					default:
						data["match"] = tc.list[0]
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
			}))
			defer h.Close()
			a, e := evidence.NewClient(h.URL, "", h.Client()).ResolveAgent(t.Context(), addr)
			b, f := manage.NewClient(h.URL, "", h.Client()).ResolveAgentID(t.Context(), addr)
			c, p, g := probes.NewClient(h.URL, "", h.Client()).ResolveAgent(t.Context(), addr)
			if tc.ok {
				if e != nil || f != nil || g != nil || a == nil || b == nil || a.ID != 1 || a.ProjectID != 3 || b.ID != 1 || b.ProjectID != 3 || c != 1 || p != 3 {
					t.Fatalf("unexpected exact result %v %v %d %d: %v %v %v", a, b, c, p, e, f, g)
				}
			} else if e == nil || f == nil || g == nil || a != nil || b != nil || c != 0 || p != 0 {
				t.Fatalf("ambiguous or wrong target accepted: %v %v %d %d", a, b, c, p)
			}
			if count.Load() != 3 {
				t.Fatalf("%d clients requested strict matching", count.Load())
			}
		})
	}
}

func TestExactIPRejectsInconsistentScopeBeforeFetch(t *testing.T) {
	var reads atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "quick-search") {
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":7,"ip":"192.0.2.7","project_id":3}]}}`))
			return
		}
		reads.Add(1)
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
	}))
	defer h.Close()
	c := evidence.NewClient(h.URL, "", h.Client())
	for _, sc := range []evidence.Scope{{AgentID: 22}, {ProjectID: 12}, {AgentID: 7, ProjectID: 5}} {
		if out, err := c.SnapshotForIP(t.Context(), "192.0.2.7", sc); err == nil || out != nil {
			t.Fatal("overrode target")
		}
	}
	if reads.Load() != 0 {
		t.Fatal("already queried the wrong target")
	}
}
