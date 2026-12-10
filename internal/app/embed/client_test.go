package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEmbedBatchesAndOrders(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("auth header = %q", got)
		}
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode: %v", err)
		}
		calls++
		// 故意倒序返回，验证按 index 排序。
		data := make([]map[string]any, 0, len(req.Input))
		for i := len(req.Input) - 1; i >= 0; i-- {
			data = append(data, map[string]any{
				"index": i, "embedding": []float64{float64(i), 1, 0},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "data": data})
	}))
	defer srv.Close()

	c := New(srv.URL+"/v1/", "m", "k", 5*time.Second)
	if !c.Enabled() {
		t.Fatal("should be enabled")
	}
	texts := make([]string, 40)
	for i := range texts {
		texts[i] = fmt.Sprintf("t%d", i)
	}
	vecs, err := c.Embed(context.Background(), texts)
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	if len(vecs) != 40 {
		t.Fatalf("got %d vectors", len(vecs))
	}
	if calls != 2 {
		t.Fatalf("expected 2 batches, got %d", calls)
	}
	if vecs[7][0] != 7 {
		t.Fatalf("order not preserved: %v", vecs[7])
	}
}

func TestEmbedHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	c := New(srv.URL, "m", "", 3*time.Second)
	if _, err := c.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestDisabledWithoutModel(t *testing.T) {
	c := New("http://x", "", "", 0)
	if c.Enabled() {
		t.Fatal("empty model must be disabled")
	}
	if _, err := c.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("expected error when disabled")
	}
}
