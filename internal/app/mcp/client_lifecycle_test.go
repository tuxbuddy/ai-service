package mcp

import (
	"context"
	"sync"
	"testing"
	"time"
)

// blockingCallTransport 让 Call 完成 Send 后停在等待响应的状态，用于验证
// Client.Close/连接丢弃时待处理 RPC 不会永久挂起。
type blockingCallTransport struct {
	sent     chan struct{}
	sentOnce sync.Once
	closed   chan struct{}
	closeOne sync.Once
}

func newBlockingCallTransport() *blockingCallTransport {
	return &blockingCallTransport{sent: make(chan struct{}), closed: make(chan struct{})}
}

func (t *blockingCallTransport) Connect(context.Context) error { return nil }
func (t *blockingCallTransport) Send(context.Context, []byte) error {
	t.sentOnce.Do(func() { close(t.sent) })
	return nil
}
func (t *blockingCallTransport) Receive(context.Context) ([]byte, error) {
	<-t.closed
	return nil, context.Canceled
}
func (t *blockingCallTransport) Close() error {
	t.closeOne.Do(func() { close(t.closed) })
	return nil
}
func (t *blockingCallTransport) IsConnected() bool { return true }

func TestClientCallUnblocksWhenClientClosed(t *testing.T) {
	tr := newBlockingCallTransport()
	client := NewClient(tr)

	done := make(chan error, 1)
	go func() {
		var out map[string]any
		done <- client.Call(context.Background(), "ping", nil, &out)
	}()

	select {
	case <-tr.sent:
	case <-time.After(2 * time.Second):
		t.Fatal("Call never sent request")
	}

	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Call returned nil after client close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Call hung after client close")
	}
}
