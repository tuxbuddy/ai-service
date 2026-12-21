package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestHTTPTransport(t *testing.T, handler http.HandlerFunc) *HTTPTransport {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tr := NewHTTPTransport(HTTPTransportConfig{URL: srv.URL})
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func TestHTTPTransportSendAndWaitLimitsResponse(t *testing.T) {
	payload := []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	tr := newTestHTTPTransport(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
	got, err := tr.SendAndWait(context.Background(), []byte(`{}`), 5*time.Second)
	if err != nil {
		t.Fatalf("SendAndWait success: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}

	huge := strings.Repeat("x", MaxMessageBytes+16)
	trBig := newTestHTTPTransport(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(huge))
	})
	_, err = trBig.SendAndWait(context.Background(), []byte(`{}`), 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "response exceeds max size") {
		t.Fatalf("oversized response err = %v, want max size error", err)
	}
}

func TestHTTPTransportErrorBodiesAreTruncated(t *testing.T) {
	big := strings.Repeat("E", 1<<20)
	tr := newTestHTTPTransport(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(big))
	})
	// Send（流式路径）错误体截断
	if err := tr.Send(context.Background(), []byte(`{}`)); err == nil ||
		!strings.Contains(err.Error(), "unexpected status code: 500") {
		t.Fatalf("Send err = %v, want status error", err)
	} else if len(err.Error()) > mcpErrorBodyLimit+200 {
		t.Fatalf("Send error body not truncated: len=%d", len(err.Error()))
	}
	// SendAndWait 错误体截断
	if _, err := tr.SendAndWait(context.Background(), []byte(`{}`), 5*time.Second); err == nil ||
		!strings.Contains(err.Error(), "unexpected status code: 500") {
		t.Fatalf("SendAndWait err = %v, want status error", err)
	} else if len(err.Error()) > mcpErrorBodyLimit+200 {
		t.Fatalf("SendAndWait error body not truncated: len=%d", len(err.Error()))
	}
}

func TestHTTPTransportConcurrentStateAccess(t *testing.T) {
	tr := newTestHTTPTransport(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = tr.SendAndWait(context.Background(), []byte(`{}`), 2*time.Second)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = tr.IsConnected()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = tr.Close()
		}
	}()
	wg.Wait()
}
