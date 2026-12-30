package target_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/manage"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

func TestExactIPRejectsIncompleteEnvelopes(t *testing.T) {
	for _, response := range []string{
		`{"code":0,"data":{"match":null,"list":[{"id":7,"project_id":3,"ip":"192.0.2.7"}]}}`,
		`{"code":0,"data":{"exact_ip":true,"ambiguous":false,"list":null,"match":{"id":7,"project_id":3,"ip":"192.0.2.7"}}}`,
		`{"data":{"list":[{"id":7,"project_id":3,"ip":"192.0.2.7"}]}}`,
		`{"code":null,"data":{"list":[{"id":7,"project_id":3,"ip":"192.0.2.7"}]}}`,
		`{"code":0,"data":{"exact_ip":null,"ambiguous":null,"list":[{"id":7,"project_id":3,"ip":"192.0.2.7"}]}}`,
		`{"code":0,"data":{"exact_ip":true,"match":{"id":7,"project_id":3,"ip":"192.0.2.7"}}}`,
	} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(response)) }))
		_, a := evidence.NewClient(h.URL, "", h.Client()).ResolveAgent(t.Context(), "192.0.2.7")
		_, b := manage.NewClient(h.URL, "", h.Client()).ResolveAgentID(t.Context(), "192.0.2.7")
		_, _, c := probes.NewClient(h.URL, "", h.Client()).ResolveAgent(t.Context(), "192.0.2.7")
		h.Close()
		if a == nil || b == nil || c == nil {
			t.Errorf("ambiguous transport accepted %s", response)
		}
	}
}
