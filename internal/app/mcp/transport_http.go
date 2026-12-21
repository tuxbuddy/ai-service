package mcp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"

	"github.com/oekit/concurrency/async"
)

// HTTPTransport implements Transport for HTTP streaming communication.
//
// Concurrency note: this transport does NOT support concurrent Send
// calls. The current design opens a fresh streaming response for each
// Send and replaces the body the previous Send was reading from.
// Issuing two Send calls in parallel would close one party's reader
// underneath them and cause response/request misattribution. The MCP
// Client serialises Calls via the response-channel pattern, so this
// transport is safe inside a single Client; do not share it across
// Clients or call Send from multiple goroutines.
type HTTPTransport struct {
	config    HTTPTransportConfig
	client    *http.Client
	mu        sync.Mutex
	connected bool

	// For bidirectional streaming, we maintain request/response pairs
	currentResp *http.Response
	reader      *bufio.Reader
}

// NewHTTPTransport creates a new HTTP transport
func NewHTTPTransport(cfg HTTPTransportConfig) *HTTPTransport {
	return &HTTPTransport{
		config:    cfg,
		client:    netguard.GuardedHTTPClient(0), // SPEC-B1: SSRF guard. 0 = no timeout for streaming.
		connected: false,
	}
}

// Connect establishes HTTP streaming connection
func (t *HTTPTransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.connected {
		return fmt.Errorf("already connected")
	}

	// SPEC-B1 Layer 1: validate the configured endpoint URL once at
	// connect time so a malformed / SSRF-bait MCP server URL fails
	// loud at startup instead of silently every request. The
	// dialer-layer guard still re-checks every actual connect.
	if err := netguard.CheckOutboundURL(t.config.URL); err != nil {
		return fmt.Errorf("MCP HTTP endpoint blocked by SSRF guard: %w", err)
	}

	// HTTP transport is considered "connected" once initialized
	// Actual connections are made per request
	t.connected = true

	return nil
}

// Send sends a message to the server via HTTP POST and handles streaming response
func (t *HTTPTransport) Send(ctx context.Context, message []byte) error {
	t.mu.Lock()
	connected := t.connected
	t.mu.Unlock()

	if !connected {
		return fmt.Errorf("not connected")
	}

	// Create POST request with the message
	req, err := http.NewRequestWithContext(ctx, "POST", t.config.URL, bytes.NewReader(message))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	for key, value := range t.config.Headers {
		req.Header.Set(key, value)
	}

	// Send request and keep response open for streaming
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, mcpErrorBodyLimit))
		resp.Body.Close()
		return fmt.Errorf("unexpected status code: %d, body: %s", resp.StatusCode, string(body))
	}

	// Store the response for receiving
	t.mu.Lock()
	// Close previous response if exists
	if t.currentResp != nil && t.currentResp.Body != nil {
		t.currentResp.Body.Close()
	}
	t.currentResp = resp
	t.reader = bufio.NewReader(resp.Body)
	t.mu.Unlock()

	return nil
}

// Receive receives a message from the HTTP stream.
//
// Honours ctx: the underlying ReadBytes is dispatched to a goroutine
// and the call returns ctx.Err() when the caller cancels. The blocked
// goroutine is unblocked later by Close() (which shuts the response
// body) or by Send replacing the stream — so it leaks at most one
// goroutine per outstanding Receive on shutdown, which is bounded.
//
// We also enforce a maximum line size so a peer that streams data
// without delimiters cannot exhaust memory.
func (t *HTTPTransport) Receive(ctx context.Context) ([]byte, error) {
	t.mu.Lock()
	reader := t.reader
	resp := t.currentResp
	connected := t.connected
	t.mu.Unlock()

	if !connected {
		return nil, fmt.Errorf("not connected")
	}

	if reader == nil || resp == nil {
		return nil, fmt.Errorf("no active response stream")
	}

	type readResult struct {
		data []byte
		err  error
	}
	resCh := make(chan readResult, 1)

	async.GoSafe(func() {
		// bufio.Reader.ReadBytes will buffer until newline; if a peer
		// never emits one we want to fail loudly rather than silently
		// growing the buffer. We therefore read byte-by-byte through a
		// length-limited helper for the unbounded case.
		data, err := readLineLimited(reader, MaxMessageBytes)
		resCh <- readResult{data, err}
	})

	select {
	case r := <-resCh:
		if r.err != nil {
			if r.err == io.EOF {
				// Stream ended, close the response
				t.mu.Lock()
				if t.currentResp != nil && t.currentResp.Body != nil {
					t.currentResp.Body.Close()
					t.currentResp = nil
					t.reader = nil
				}
				t.mu.Unlock()
			}
			return nil, fmt.Errorf("failed to read message: %w", r.err)
		}
		// Remove trailing newline
		return bytes.TrimRight(r.data, "\r\n"), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// mcpErrorBodyLimit 错误响应体读取上限（错误文案只需状态码与短错误体，
// 防止异常服务端用超大 body 撑爆内存）。
const mcpErrorBodyLimit = 4 << 10

// readLineLimited reads a single newline-terminated line from r but
// returns an error once it has buffered limit bytes without seeing a
// newline. This is the bufio.Reader equivalent of MaxMessageBytes.
func readLineLimited(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if len(out) > 0 && err == io.EOF {
				return out, nil
			}
			return nil, err
		}
		out = append(out, b)
		if b == '\n' {
			return out, nil
		}
		if len(out) > limit {
			return nil, fmt.Errorf("message exceeds max size %d", limit)
		}
	}
}

// Close closes the transport
func (t *HTTPTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.connected {
		return nil
	}

	var errs []error

	// Close current response if exists
	if t.currentResp != nil && t.currentResp.Body != nil {
		if err := t.currentResp.Body.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close response body: %w", err))
		}
		t.currentResp = nil
		t.reader = nil
	}

	t.connected = false

	if len(errs) > 0 {
		return fmt.Errorf("errors closing transport: %v", errs)
	}

	return nil
}

// IsConnected checks if the transport is connected
func (t *HTTPTransport) IsConnected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}

// SendAndWait sends a message and waits for a single response (for request-response pattern)
func (t *HTTPTransport) SendAndWait(ctx context.Context, message []byte, timeout time.Duration) ([]byte, error) {
	t.mu.Lock()
	connected := t.connected
	t.mu.Unlock()
	if !connected {
		return nil, fmt.Errorf("not connected")
	}

	// Create context with timeout
	reqCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// Create POST request
	req, err := http.NewRequestWithContext(reqCtx, "POST", t.config.URL, bytes.NewReader(message))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	for key, value := range t.config.Headers {
		req.Header.Set(key, value)
	}

	// Send request
	client := netguard.GuardedHTTPClient(timeout) // SPEC-B1: SSRF guard on per-request client too.
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, mcpErrorBodyLimit))
		return nil, fmt.Errorf("unexpected status code: %d, body: %s", resp.StatusCode, string(body))
	}

	// Read response body with the same MaxMessageBytes cap as streaming
	// Receive: a misbehaving server must not be able to exhaust memory.
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxMessageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if len(body) > MaxMessageBytes {
		return nil, fmt.Errorf("response exceeds max size %d", MaxMessageBytes)
	}

	return body, nil
}
