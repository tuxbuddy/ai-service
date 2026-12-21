package mcp

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

func TestStdioCloseReapsProcessWithoutDoubleWait(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	tr := NewStdioTransport(StdioTransportConfig{
		ServerName: "close-test",
		Command:    sh,
		Args:       []string{"-c", "sleep 30"},
	})
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- tr.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close timed out")
	}
	if tr.IsConnected() {
		t.Fatal("transport still connected after Close")
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}
