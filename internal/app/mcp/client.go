package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/retry"
)

// Client represents an MCP protocol client
type Client struct {
	transport Transport
	mu        sync.RWMutex
	nextID    atomic.Int64
	pending   map[interface{}]chan *JSONRPCResponse
	pendingMu sync.RWMutex

	// Server information from initialization
	serverInfo  *InitializeResult
	initialized bool

	// Notification handlers
	notificationHandlers map[string]func(json.RawMessage)
	notificationMu       sync.RWMutex

	// Context for background operations
	ctx    context.Context
	cancel context.CancelFunc

	// Error channel for async errors
	errChan chan error

	// Connection state
	disconnected atomic.Bool
}

// NewClient creates a new MCP client with the given transport
func NewClient(transport Transport) *Client {
	ctx, cancel := context.WithCancel(context.Background())

	return &Client{
		transport:            transport,
		pending:              make(map[interface{}]chan *JSONRPCResponse),
		notificationHandlers: make(map[string]func(json.RawMessage)),
		ctx:                  ctx,
		cancel:               cancel,
		errChan:              make(chan error, 10),
	}
}

// Connect connects to the MCP server
func (c *Client) Connect(ctx context.Context) error {
	// Connect transport
	if err := c.transport.Connect(ctx); err != nil {
		return err
	}

	// Start receiving messages in background
	async.GoSafe(c.receiveLoop)

	return nil
}

// Initialize performs the MCP initialization handshake
func (c *Client) Initialize(ctx context.Context, clientInfo ImplementationInfo) (*InitializeResult, error) {
	c.mu.Lock()
	if c.initialized {
		c.mu.Unlock()
		return c.serverInfo, nil
	}
	c.mu.Unlock()

	// Prepare initialization parameters
	params := InitializeParams{
		ProtocolVersion: "2024-11-05",
		Capabilities: ClientCapabilities{
			Roots: &RootsCapability{
				ListChanged: true,
			},
		},
		ClientInfo: clientInfo,
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal params: %w", err)
	}

	// Send initialize request
	var result InitializeResult
	if err := c.Call(ctx, MethodInitialize, paramsJSON, &result); err != nil {
		return nil, fmt.Errorf("initialize failed: %w", err)
	}

	// Send initialized notification
	if err := c.Notify(ctx, MethodInitialized, nil); err != nil {
		return nil, fmt.Errorf("failed to send initialized notification: %w", err)
	}

	c.mu.Lock()
	c.serverInfo = &result
	c.initialized = true
	c.mu.Unlock()

	return &result, nil
}

// Call makes a synchronous RPC call
func (c *Client) Call(ctx context.Context, method string, params json.RawMessage, result interface{}) error {
	id := c.nextID.Add(1)

	request := JSONRPCRequest{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  params,
	}

	reqJSON, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	// Create response channel
	respChan := make(chan *JSONRPCResponse, 1)

	c.pendingMu.Lock()
	c.pending[id] = respChan
	c.pendingMu.Unlock()

	// Clean up on exit
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	// Send request
	if err := c.transport.Send(ctx, reqJSON); err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}

	// Wait for response
	select {
	case resp := <-respChan:
		if resp.Error != nil {
			return fmt.Errorf("RPC error %d: %s", resp.Error.Code, resp.Error.Message)
		}

		if result != nil && resp.Result != nil {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("failed to unmarshal result: %w", err)
			}
		}

		return nil

	case <-c.ctx.Done():
		return fmt.Errorf("client closed: %w", c.ctx.Err())
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Notify sends a notification (no response expected)
func (c *Client) Notify(ctx context.Context, method string, params json.RawMessage) error {
	notification := JSONRPCNotification{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  params,
	}

	notifJSON, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("failed to marshal notification: %w", err)
	}

	if err := c.transport.Send(ctx, notifJSON); err != nil {
		return fmt.Errorf("failed to send notification: %w", err)
	}

	return nil
}

// OnNotification registers a handler for a notification method
func (c *Client) OnNotification(method string, handler func(json.RawMessage)) {
	c.notificationMu.Lock()
	defer c.notificationMu.Unlock()

	c.notificationHandlers[method] = handler
}

// receiveLoop receives messages from the transport
func (c *Client) receiveLoop() {
	// Configuration for retry behavior
	const maxConsecutiveErrors = 5 // Stop retrying after 5 consecutive errors

	// Exponential backoff for consecutive errors to prevent busy loop
	consecutiveErrors := 0
	maxBackoff := 5 * time.Second
	baseBackoff := 100 * time.Millisecond

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		message, err := c.transport.Receive(c.ctx)
		if err != nil {
			consecutiveErrors++

			// Send error to channel (non-blocking)
			select {
			case c.errChan <- fmt.Errorf("receive error: %w", err):
			default:
			}

			// Check if we should give up after too many consecutive errors
			if consecutiveErrors >= maxConsecutiveErrors {
				c.disconnected.Store(true)
				select {
				case c.errChan <- fmt.Errorf("MCP server connection lost after %d consecutive errors, giving up", consecutiveErrors):
				default:
				}
				// Cancel the client context so in-flight Call()s fail fast
				// instead of waiting forever for a response that cannot arrive.
				c.cancel()
				return // Exit the loop - connection is considered dead
			}

			// Exponential backoff before retry
			backoff := retry.SaturatedBackoff(2*baseBackoff, maxBackoff, consecutiveErrors)
			if err := retry.Wait(c.ctx, backoff); err != nil {
				return
			}
			continue
		}

		// Reset error counter on successful receive
		consecutiveErrors = 0
		c.handleMessage(message)
	}
}

// handleMessage handles a received message
func (c *Client) handleMessage(message []byte) {
	// Try to parse as response first
	var resp JSONRPCResponse
	if err := json.Unmarshal(message, &resp); err == nil && resp.ID != nil {
		// Convert ID to the correct type (JSON unmarshals numbers as float64)
		var lookupID interface{} = resp.ID
		if f, ok := resp.ID.(float64); ok {
			lookupID = int64(f)
		}

		// This is a response
		c.pendingMu.RLock()
		respChan, ok := c.pending[lookupID]
		c.pendingMu.RUnlock()

		if ok {
			select {
			case respChan <- &resp:
			default:
			}
		}
		return
	}

	// Try to parse as notification
	var notif JSONRPCNotification
	if err := json.Unmarshal(message, &notif); err == nil && notif.Method != "" {
		// This is a notification
		c.notificationMu.RLock()
		handler, ok := c.notificationHandlers[notif.Method]
		c.notificationMu.RUnlock()

		if ok {
			async.GoSafe(func() {
				handler(notif.Params)
			})
		}
		return
	}
}

// Close closes the client and transport
func (c *Client) Close() error {
	c.cancel()
	return c.transport.Close()
}

// IsInitialized checks if the client has been initialized
func (c *Client) IsInitialized() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initialized
}

// IsDisconnected checks if the client has been disconnected due to errors
func (c *Client) IsDisconnected() bool {
	return c.disconnected.Load()
}

// GetServerInfo returns the server information from initialization
func (c *Client) GetServerInfo() *InitializeResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

// High-level API methods

// ListTools lists available tools from the server
func (c *Client) ListTools(ctx context.Context) (*ListToolsResult, error) {
	var result ListToolsResult
	if err := c.Call(ctx, MethodListTools, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CallTool calls a tool on the server
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*CallToolResult, error) {
	params := CallToolParams{
		Name:      name,
		Arguments: arguments,
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal params: %w", err)
	}

	var result CallToolResult
	if err := c.Call(ctx, MethodCallTool, paramsJSON, &result); err != nil {
		return nil, err
	}

	return &result, nil
}

// ListResources lists available resources from the server
func (c *Client) ListResources(ctx context.Context) (*ListResourcesResult, error) {
	var result ListResourcesResult
	if err := c.Call(ctx, MethodListResources, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ReadResource reads a resource from the server
func (c *Client) ReadResource(ctx context.Context, uri string) (*ReadResourceResult, error) {
	params := ReadResourceParams{
		URI: uri,
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal params: %w", err)
	}

	var result ReadResourceResult
	if err := c.Call(ctx, MethodReadResource, paramsJSON, &result); err != nil {
		return nil, err
	}

	return &result, nil
}

// ListPrompts lists available prompts from the server
func (c *Client) ListPrompts(ctx context.Context) (*ListPromptsResult, error) {
	var result ListPromptsResult
	if err := c.Call(ctx, MethodListPrompts, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetPrompt gets a prompt from the server
func (c *Client) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*GetPromptResult, error) {
	params := GetPromptParams{
		Name:      name,
		Arguments: arguments,
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal params: %w", err)
	}

	var result GetPromptResult
	if err := c.Call(ctx, MethodGetPrompt, paramsJSON, &result); err != nil {
		return nil, err
	}

	return &result, nil
}

// Ping sends a ping to the server
func (c *Client) Ping(ctx context.Context) error {
	var result PingResult
	return c.Call(ctx, MethodPing, nil, &result)
}
