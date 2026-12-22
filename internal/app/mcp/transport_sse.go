package mcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/retry"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/sse"
)

// SSETransport implements Transport for SSE (Server-Sent Events) communication
type SSETransport struct {
	config SSETransportConfig
	client *http.Client
	// sendClient is a shared HTTP client used for Send() POST requests.
	// Reusing one client (and its underlying *http.Transport) keeps the
	// TCP connection pool warm across frequent MCP tool calls, avoiding
	// repeated handshake cost. The SSE stream client (t.client) is kept
	// separate because it needs Timeout=0 for the long-lived stream.
	sendClient *http.Client
	resp       *http.Response
	frames     *sse.FrameReader
	mu         sync.Mutex
	connected  bool
	closed     bool

	// streamCtx is cancelled by Close() to interrupt the long-lived SSE
	// HTTP request and any goroutine blocked reading resp.Body.
	// Previously the request was created with context.Background(), which
	// made the stream impossible to cancel (issue IJZQ9B).
	streamCtx    context.Context
	streamCancel context.CancelFunc
	// lastActivity records the last time data was received (or the
	// connection was (re)established). The heartbeat watcher uses it to
	// detect a stale stream and trigger an automatic reconnect.
	lastActivity time.Time
	// heartbeatDone is closed by Close() to stop the keep-alive watcher
	// goroutine. It is recreated on each (re)connect.
	heartbeatDone chan struct{}

	// Message endpoint URL (received from server via 'endpoint' event)
	postURL string

	// Base URL for resolving relative endpoints
	baseURL string
}

// NewSSETransport creates a new SSE transport
func NewSSETransport(cfg SSETransportConfig) *SSETransport {
	// Parse base URL for resolving relative endpoints
	baseURL := cfg.URL
	if u, err := url.Parse(cfg.URL); err == nil {
		baseURL = fmt.Sprintf("%s://%s", u.Scheme, u.Host)
	}

	if cfg.MaxReconnectInterval <= 0 {
		cfg.MaxReconnectInterval = 30 * time.Second
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 10 * time.Second
	}

	return &SSETransport{
		config:     cfg,
		client:     netguard.GuardedHTTPClient(0),                // SPEC-B1: SSRF guard. 0 = no timeout for long-lived SSE.
		sendClient: netguard.GuardedHTTPClient(30 * time.Second), // SPEC-B1: SSRF guard. Shared across Send() calls to reuse keep-alive connections.
		connected:  false,
		baseURL:    baseURL,
	}
}

// Connect establishes the SSE connection and starts the keep-alive watcher.
//
// The connection request is bound to a Close()-cancellable context
// (streamCtx) rather than context.Background(), so the long-lived stream
// can be interrupted on shutdown (issue IJZQ9B). The caller-supplied ctx
// is still honoured for connection-setup timeout control.
func (t *SSETransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	if t.connected {
		t.mu.Unlock()
		return fmt.Errorf("already connected")
	}
	// (Re)create the Close()-cancellable stream context.
	if t.streamCancel != nil {
		t.streamCancel()
	}
	t.streamCtx, t.streamCancel = context.WithCancel(context.Background())
	t.mu.Unlock()

	if err := t.connectOnce(ctx); err != nil {
		return err
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return fmt.Errorf("transport closed")
	}
	t.lastActivity = time.Now()
	hb := t.config.HeartbeatInterval
	t.mu.Unlock()

	t.startHeartbeat(hb)
	return nil
}

// connectOnce performs a single SSE connection attempt. It is shared by
// Connect and Reconnect. The caller-supplied ctx controls setup timeout;
// the underlying request uses streamCtx so it can be cancelled by Close().
func (t *SSETransport) connectOnce(ctx context.Context) error {
	// Tear down any previous (broken) connection before re-dialing. Do not
	// hold t.mu across dialing/waitForEndpoint: Close() needs the lock to
	// cancel streamCtx, and waitForEndpoint also locks t.mu (holding it here
	// deadlocks every SSE connection).
	t.mu.Lock()
	if t.resp != nil && t.resp.Body != nil {
		_ = t.resp.Body.Close()
		t.resp = nil
		t.frames = nil
	}
	t.connected = false
	t.closed = false
	streamCtx := t.streamCtx
	t.mu.Unlock()

	// SPEC-B1 Layer 1: validate the configured stream URL before
	// dialing. The dialer-layer guard catches DNS-rebinding races,
	// but this catches static config errors (file://, literal
	// metadata IP, malformed URL) with a clearer message.
	if err := netguard.CheckOutboundURL(t.config.URL); err != nil {
		return fmt.Errorf("MCP SSE endpoint blocked by SSRF guard: %w", err)
	}

	if streamCtx == nil {
		// Defensive: should never happen after Connect, but keep
		// connectOnce usable in isolation.
		streamCtx = context.Background()
	}
	req, err := http.NewRequestWithContext(streamCtx, "GET", t.config.URL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")

	for key, value := range t.config.Headers {
		req.Header.Set(key, value)
	}

	// Use a channel to handle connection with timeout from ctx
	type connResult struct {
		resp *http.Response
		err  error
	}
	resultChan := make(chan connResult, 1)

	async.GoSafe(func() {
		resp, err := t.client.Do(req)
		resultChan <- connResult{resp, err}
	})

	// Wait for connection or timeout
	var resp *http.Response
	select {
	case result := <-resultChan:
		if result.err != nil {
			return fmt.Errorf("failed to connect: %w", result.err)
		}
		if result.resp.StatusCode != http.StatusOK {
			result.resp.Body.Close()
			return fmt.Errorf("unexpected status code: %d", result.resp.StatusCode)
		}
		resp = result.resp
	case <-ctx.Done():
		// Cancel the request by closing idle connections and make sure a
		// late response body does not leak.
		t.client.CloseIdleConnections()
		async.GoSafe(func() {
			result := <-resultChan
			if result.resp != nil && result.resp.Body != nil {
				_ = result.resp.Body.Close()
			}
		})
		return fmt.Errorf("connection timeout")
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = resp.Body.Close()
		return fmt.Errorf("transport closed")
	}
	t.resp = resp
	t.frames = sse.NewFrameReader(resp.Body)
	t.mu.Unlock()

	// Wait for the 'endpoint' event to get the POST URL. This is required
	// by the MCP SSE protocol; waitForEndpoint takes t.mu itself.
	if err := t.waitForEndpoint(ctx); err != nil {
		t.mu.Lock()
		if t.resp == resp {
			t.resp = nil
			t.frames = nil
		}
		t.connected = false
		t.mu.Unlock()
		_ = resp.Body.Close()
		return fmt.Errorf("failed to get endpoint: %w", err)
	}

	return nil
}

// Reconnect re-establishes the SSE connection with exponential backoff
// (1s -> 2s -> 4s -> ... -> MaxReconnectInterval). It retries until ctx
// is cancelled or a connection succeeds. Used both for explicit
// reconnection and by the heartbeat watcher when the stream goes stale.
func (t *SSETransport) Reconnect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Ensure a fresh stream context for the new request.
	t.mu.Lock()
	if t.streamCancel != nil {
		t.streamCancel()
	}
	t.streamCtx, t.streamCancel = context.WithCancel(context.Background())
	interval := t.config.MaxReconnectInterval
	hb := t.config.HeartbeatInterval
	t.mu.Unlock()
	if interval <= 0 {
		interval = 30 * time.Second
	}

	return retry.Do(ctx, retry.Config{
		Attempts:    retry.UnboundedAttempts,
		Delay:       time.Second,
		MaxDelay:    interval,
		Exponential: true,
	}, func(attempt int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := t.connectOnce(ctx)
		if err == nil {
			t.mu.Lock()
			if t.closed {
				t.mu.Unlock()
				return fmt.Errorf("transport closed")
			}
			t.lastActivity = time.Now()
			t.mu.Unlock()
			t.startHeartbeat(hb)
			return nil
		}
		logx.Warnf("SSE reconnect to %s failed (attempt %d): %v", t.config.URL, attempt, err)
		return err
	})
}

// startHeartbeat launches a keep-alive watcher goroutine. Every
// HeartbeatInterval it checks lastActivity; if no data has been received
// for 2x the interval the stream is considered stale and Reconnect is
// attempted. The goroutine exits when Close() closes heartbeatDone.
func (t *SSETransport) startHeartbeat(interval time.Duration) {
	if interval <= 0 {
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	if t.heartbeatDone != nil {
		// Signal any previous watcher to stop before starting a new one.
		close(t.heartbeatDone)
	}
	done := make(chan struct{})
	t.heartbeatDone = done
	t.mu.Unlock()

	async.GoSafe(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		staleThreshold := 2 * interval
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				t.mu.Lock()
				last := t.lastActivity
				connected := t.connected
				closed := t.closed
				t.mu.Unlock()
				if closed || !connected {
					continue
				}
				if time.Since(last) < staleThreshold {
					continue
				}
				logx.Warnf("SSE stream to %s stale (no data for %s); attempting reconnect",
					t.config.URL, time.Since(last))
				// Reconnect uses a context tied to the watcher lifecycle:
				// it stops retrying when heartbeatDone is closed (i.e. Close()).
				reconCtx, reconCancel := context.WithCancel(context.Background())
				async.GoSafe(func() {
					<-done
					reconCancel()
				})
				_ = t.Reconnect(reconCtx)
			}
		}
	})
}

// waitForEndpoint waits for the 'endpoint' event from the server.
//
// The previous implementation tried to set a 100ms read deadline on
// resp.Body via a type-assertion to SetReadDeadline. The http.Response
// body returned by net/http never satisfies that interface (it is
// wrapped in an internal bodyEOFSignal/gzipReader), so the assertion
// silently fell through and the loop blocked indefinitely on
// ReadString. We now run the parser on a dedicated goroutine and
// rely solely on ctx + Close() to abort it.
func (t *SSETransport) waitForEndpoint(ctx context.Context) error {
	endpointChan := make(chan string, 1)
	errChan := make(chan error, 1)
	t.mu.Lock()
	frames := t.frames
	t.mu.Unlock()
	if frames == nil {
		return fmt.Errorf("transport not connected")
	}

	async.GoSafe(func() {
		for {
			frame, err := frames.ReadFrame()
			if err != nil {
				select {
				case errChan <- fmt.Errorf("failed to read frame: %w", err):
				case <-ctx.Done():
				}
				return
			}
			if frame.Type != "endpoint" || !frame.HasData {
				continue
			}
			select {
			case endpointChan <- frame.Data:
			case <-ctx.Done():
			}
			return
		}
	})

	select {
	case endpoint := <-endpointChan:
		// Resolve relative URL
		resolved := endpoint
		if strings.HasPrefix(endpoint, "/") {
			resolved = t.baseURL + endpoint
		}
		t.mu.Lock()
		if t.closed || t.frames == nil {
			t.mu.Unlock()
			return fmt.Errorf("transport closed while waiting for endpoint")
		}
		t.postURL = resolved
		t.connected = true
		t.mu.Unlock()
		return nil
	case err := <-errChan:
		return err
	case <-ctx.Done():
		// Close the response body to unblock the goroutine that is
		// blocked reading t.frames. Without this, the goroutine remains
		// blocked even after ctx is cancelled — the outer select returns
		// but the parser keeps waiting for SSE data that will never arrive.
		t.mu.Lock()
		if t.resp != nil && t.resp.Body != nil {
			_ = t.resp.Body.Close()
		}
		t.mu.Unlock()
		return fmt.Errorf("timeout waiting for endpoint event")
	}
}

// Send sends a message to the server via HTTP POST
func (t *SSETransport) Send(ctx context.Context, message []byte) error {
	t.mu.Lock()
	connected := t.connected
	postURL := t.postURL
	t.mu.Unlock()

	if !connected {
		return fmt.Errorf("not connected")
	}

	// SPEC-B1 Layer 1: postURL is supplied by the *server* via the
	// SSE 'endpoint' event, so it is attacker-influenced even when
	// the configured stream URL was trusted. Re-validate on every
	// Send to refuse a malicious server's attempt to redirect POSTs
	// to an internal-only address (cloud metadata, RFC1918, etc.).
	if err := netguard.CheckOutboundURL(postURL); err != nil {
		return fmt.Errorf("MCP SSE post endpoint blocked by SSRF guard: %w", err)
	}

	// Create POST request to send the message
	req, err := http.NewRequestWithContext(ctx, "POST", postURL, strings.NewReader(string(message)))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	for key, value := range t.config.Headers {
		req.Header.Set(key, value)
	}

	// Send request using the shared sendClient so that TCP connections
	// are reused across Send() calls via the underlying transport's
	// keep-alive pool. Creating a new client per call (the previous
	// behaviour) built a fresh *http.Transport each time, discarding
	// pooled connections and paying full handshake cost on every MCP
	// tool invocation.
	resp, err := t.sendClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, mcpErrorBodyLimit))
		return fmt.Errorf("unexpected status code: %d, body: %s", resp.StatusCode, string(body))
	}

	return nil
}

// Receive receives a message from the SSE stream.
//
// The previous implementation polled with a 100ms "read deadline" that
// was never actually applied (http.Response.Body does not satisfy
// SetReadDeadline). That left ReadString blocked indefinitely whenever
// the server stopped emitting events, with ctx cancellation having no
// effect. We now perform each line read in a goroutine and select on
// ctx, mirroring the stdio transport pattern. A blocked goroutine is
// unblocked by Close() (which closes the response body) so leakage is
// bounded by the lifetime of the transport.
func (t *SSETransport) Receive(ctx context.Context) ([]byte, error) {
	t.mu.Lock()
	frames := t.frames
	connected := t.connected
	closed := t.closed
	t.mu.Unlock()

	if !connected || closed || frames == nil {
		return nil, fmt.Errorf("not connected")
	}

	type frameResult struct {
		frame sse.Frame
		err   error
	}

	for {
		// Fast path: bail out before launching a goroutine if ctx is
		// already done.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		ch := make(chan frameResult, 1)
		async.GoSafe(func() {
			f, err := frames.ReadFrame()
			ch <- frameResult{f, err}
		})

		var frame sse.Frame
		select {
		case r := <-ch:
			if r.err != nil {
				t.mu.Lock()
				wasClosed := t.closed
				t.mu.Unlock()
				if wasClosed {
					return nil, fmt.Errorf("connection closed")
				}
				return nil, fmt.Errorf("failed to read frame: %w", r.err)
			}
			frame = r.frame
		case <-ctx.Done():
			// Close the response body to unblock the goroutine that may
			// still be blocked in frames.ReadFrame; otherwise it leaks
			// when the caller cancels ctx. http.Response bodies cannot be
			// interrupted via SetReadDeadline, so closing the body is the
			// only way to release the blocked read. ch is buffered (cap 1),
			// so the goroutine can always send its result and exit.
			t.mu.Lock()
			if t.resp != nil && t.resp.Body != nil {
				t.resp.Body.Close()
			}
			t.closed = true
			t.connected = false
			t.mu.Unlock()
			return nil, ctx.Err()
		}

		if !frame.HasData {
			continue // comment / id-only / event-only frame carries no message
		}
		// SPEC-MCP: bound per-event size.
		if len(frame.Data) > MaxMessageBytes {
			return nil, fmt.Errorf("SSE event exceeds max size %d", MaxMessageBytes)
		}
		t.mu.Lock()
		t.lastActivity = time.Now()
		t.mu.Unlock()
		return []byte(frame.Data), nil
	}
}

// Close closes the transport.
//
// It always tears down the keep-alive watcher and cancels the stream
// context (issue IJZQ9B), even if the connection was already torn down
// by a failed Receive, so no goroutine outlives the transport.
func (t *SSETransport) Close() error {
	t.mu.Lock()
	if t.closed && t.heartbeatDone == nil && t.streamCancel == nil && t.resp == nil {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.connected = false
	streamCancel := t.streamCancel
	t.streamCancel = nil
	heartbeatDone := t.heartbeatDone
	t.heartbeatDone = nil
	resp := t.resp
	t.resp = nil
	t.frames = nil
	t.mu.Unlock()

	// Cancel the stream and stop the watcher without holding the lock,
	// so an in-flight Reconnect can observe cancellation and exit.
	if streamCancel != nil {
		streamCancel()
	}
	if heartbeatDone != nil {
		close(heartbeatDone)
	}

	var errs []error
	if resp != nil && resp.Body != nil {
		if err := resp.Body.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close response body: %w", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors closing transport: %v", errs)
	}

	return nil
}

// IsConnected checks if the transport is connected
func (t *SSETransport) IsConnected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}
