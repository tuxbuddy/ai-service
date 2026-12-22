package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSSETransportConnectSendClose(t *testing.T) {
	posted := make(chan string, 1)
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			started <- struct{}{}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/messages":
			body, _ := io.ReadAll(r.Body)
			posted <- string(body)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tr := NewSSETransport(SSETransportConfig{
		ServerName:        "sse-test",
		URL:               srv.URL + "/sse",
		HeartbeatInterval: time.Hour,
	})
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done <- tr.Connect(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE Connect deadlocked or timed out")
	}
	<-started
	if !tr.IsConnected() {
		t.Fatal("transport not connected after endpoint event")
	}

	if err := tr.Send(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case got := <-posted:
		if got == "" {
			t.Fatal("empty POST body")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("POST never reached messages endpoint")
	}

	if err := tr.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if tr.IsConnected() {
		t.Fatal("transport still connected after Close")
	}
}

func TestSSETransportCloseCancelsConnectWaitingForEndpoint(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	tr := NewSSETransport(SSETransportConfig{
		ServerName:        "sse-close-test",
		URL:               srv.URL + "/sse",
		HeartbeatInterval: time.Hour,
	})
	done := make(chan error, 1)
	go func() { done <- tr.Connect(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("server never received SSE request")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- tr.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked while Connect was waiting for endpoint")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Connect did not unblock after Close")
	}
}
