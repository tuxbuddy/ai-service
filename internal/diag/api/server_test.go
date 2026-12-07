package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewRejectsEmptyAPIToken(t *testing.T) {
	if _, err := New(nil, nil, 0, "  ", nil); err == nil {
		t.Fatal("New() error = nil, want empty API token rejected")
	}
}

func TestRegisterRequiresBearerTokenForBusinessRoutes(t *testing.T) {
	srv, err := New(nil, nil, 0, "test-token", nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mux := http.NewServeMux()
	srv.Register(mux)

	businessRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/tasks"},
		{http.MethodPost, "/open/v1/diag/tasks"},
		{http.MethodGet, "/v1/tasks/task-id"},
		{http.MethodGet, "/open/v1/diag/tasks/task-id"},
		{http.MethodGet, "/v1/tasks"},
		{http.MethodGet, "/v1/catalog"},
		{http.MethodGet, "/v1/catalog/system_quick"},
		{http.MethodPost, "/v1/tasks/bundle"},
		{http.MethodGet, "/v1/ansible/inventory-groups"},
		{http.MethodPost, "/v1/rag/index"},
		{http.MethodGet, "/v1/rag/search?q=test"},
	}
	for _, route := range businessRoutes {
		t.Run(route.method+" "+route.path+" without token", func(t *testing.T) {
			req := httptest.NewRequest(route.method, route.path, nil)
			res := httptest.NewRecorder()

			mux.ServeHTTP(res, req)

			if res.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d; body=%q", res.Code, http.StatusUnauthorized, res.Body.String())
			}
		})
	}

	tests := []struct {
		name       string
		authHeader string
		wantStatus int
	}{
		{name: "wrong token", authHeader: "Bearer wrong-token", wantStatus: http.StatusUnauthorized},
		{name: "correct bearer token", authHeader: "Bearer test-token", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/catalog?compact=1", nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			res := httptest.NewRecorder()

			mux.ServeHTTP(res, req)

			if res.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%q", res.Code, tt.wantStatus, res.Body.String())
			}
		})
	}
}

func TestRegisterKeepsHealthzPublic(t *testing.T) {
	srv, err := New(nil, nil, 0, "test-token", nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mux := http.NewServeMux()
	srv.Register(mux)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	res := httptest.NewRecorder()

	mux.ServeHTTP(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
	}
}

func TestNewRetainsConfiguredRAGRoots(t *testing.T) {
	roots := []string{"/srv/rag"}
	srv, err := New(nil, nil, 0, "test-token", roots)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if len(srv.allowedRAGRoots) != 1 || srv.allowedRAGRoots[0] != roots[0] {
		t.Fatalf("allowedRAGRoots = %v, want %v", srv.allowedRAGRoots, roots)
	}
}
