package evidence

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestKernelEventSourceMustMatchAgent(t *testing.T) {
	for _, data := range []string{
		`{"list":[{"agent_id":7},{"agent_id":8}]}`,
		`{"list":[{}]}`,
		`{}`,
		`null`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":0,"data":` + data + "}"))
		}))
		client := NewClient(srv.URL, "", srv.Client())
		now := time.Now()
		rows, err := client.FetchKernelEvents(t.Context(), Scope{ProjectID: 3, AgentID: 7}, now.Add(-time.Minute), now)
		srv.Close()
		if err == nil || len(rows) > 0 {
			t.Errorf("accepted %s", data)
		}
	}
}
