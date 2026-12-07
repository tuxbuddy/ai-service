package diagagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDiagliteClientUsesBearerTokenFromEnvironment(t *testing.T) {
	t.Setenv("DIAGLITE_API_TOKEN", "test-token")
	var gotAuthorization string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"preset_quick_ref":[]}`))
	}))
	defer srv.Close()

	client := NewDiagliteClient(srv.URL)
	if _, err := client.CatalogPresetSummary(context.Background()); err != nil {
		t.Fatalf("CatalogPresetSummary() error = %v", err)
	}
	if gotAuthorization != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want %q", gotAuthorization, "Bearer test-token")
	}
}
