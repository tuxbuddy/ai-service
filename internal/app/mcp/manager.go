package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
)

// Manager manages multiple MCP server connections
type Manager struct {
	clients map[string]*Client
	configs map[string]ServerConfig
	mu      sync.RWMutex

	// Client info for initialization
	clientInfo ImplementationInfo
}

// NewManager creates a new MCP manager
func NewManager(clientInfo ImplementationInfo) *Manager {
	return &Manager{
		clients:    make(map[string]*Client),
		configs:    make(map[string]ServerConfig),
		clientInfo: clientInfo,
	}
}

// MCP connection timeout - keep it short to avoid blocking startup
const MCPConnectTimeout = 3 * time.Second

// AddServer adds and connects to a new MCP server
func (m *Manager) AddServer(ctx context.Context, config ServerConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Validate config early
	if config.Name == "" {
		return fmt.Errorf("missing server name")
	}

	if config.Disabled {
		return fmt.Errorf("disabled")
	}

	if _, exists := m.clients[config.Name]; exists {
		return fmt.Errorf("duplicate name")
	}

	// Validate transport config
	if config.Command == "" && config.URL == "" {
		return fmt.Errorf("missing command or url")
	}

	// Create client
	client, err := CreateClient(config)
	if err != nil {
		return simplifyError(err)
	}

	// Create timeout context for connection and initialization
	connectCtx, cancel := context.WithTimeout(ctx, MCPConnectTimeout)
	defer cancel()

	// Connect with timeout
	if err := client.Connect(connectCtx); err != nil {
		if connectCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("connection timeout%s", clientDiag(client))
		}
		return simplifyError(err)
	}

	// Initialize with timeout
	if _, err := client.Initialize(connectCtx, m.clientInfo); err != nil {
		// Capture diagnostics BEFORE Close (Close kills the subprocess
		// and races with the stderr drainer / monitorProcess).
		diag := clientDiag(client)
		client.Close()
		if connectCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("initialization timeout%s", diag)
		}
		return simplifyError(err)
	}

	m.clients[config.Name] = client
	m.configs[config.Name] = config

	return nil
}

// clientDiag returns " (<diagnostic>)" if the underlying transport
// captured useful failure context (subprocess exit + stderr tail),
// else returns "". The leading space lets callers append it directly
// after a short message: "initialization timeout" -> "initialization
// timeout (subprocess exited (status=1); stderr tail: ImportError: ...)".
func clientDiag(c *Client) string {
	if c == nil {
		return ""
	}
	type diagger interface{ LastDiagnostics() string }
	if d, ok := c.transport.(diagger); ok {
		if s := d.LastDiagnostics(); s != "" {
			return " (" + s + ")"
		}
	}
	return ""
}

// simplifyError tags a startup error with a short category prefix so
// the UI can group failures, while always preserving the original
// message for debugging.
//
// The previous version replaced long messages with a generic
// "startup failed" string, which made it impossible to tell why a
// stdio MCP server failed to initialise (missing dependency vs.
// crashed script vs. wrong protocol version). We now keep the
// original error chain intact via fmt.Errorf("...: %w", err) so that
// errors.Is / errors.As keep working and downstream %v includes the
// full text.
func simplifyError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()

	switch {
	case strings.Contains(msg, "command not found"):
		return fmt.Errorf("command not found: %w", err)
	case strings.Contains(msg, "target file not found"):
		return fmt.Errorf("file not found: %w", err)
	case strings.Contains(msg, "connection refused"):
		return fmt.Errorf("connection refused: %w", err)
	case strings.Contains(msg, "no such host"):
		return fmt.Errorf("host not found: %w", err)
	case strings.Contains(msg, "permission denied"):
		return fmt.Errorf("permission denied: %w", err)
	case strings.Contains(msg, "timeout"):
		return fmt.Errorf("timeout: %w", err)
	default:
		return err
	}
}

// RemoveServer removes an MCP server
func (m *Manager) RemoveServer(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	client, exists := m.clients[name]
	if !exists {
		return fmt.Errorf("server %s not found", name)
	}

	if err := client.Close(); err != nil {
		return fmt.Errorf("failed to close server %s: %w", name, err)
	}

	delete(m.clients, name)
	delete(m.configs, name)

	return nil
}

// GetClient returns a client by name
func (m *Manager) GetClient(name string) (*Client, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	client, exists := m.clients[name]
	if !exists {
		return nil, fmt.Errorf("server %s not found", name)
	}

	return client, nil
}

// ListServers returns the names of all connected servers
// Servers that have been disconnected due to errors are excluded
func (m *Manager) ListServers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.clients))
	for name, client := range m.clients {
		// Only include servers that are still connected
		if !client.IsDisconnected() {
			names = append(names, name)
		}
	}

	return names
}

// GetAllTools returns all tools from all connected servers
func (m *Manager) GetAllTools(ctx context.Context) (map[string][]Tool, error) {
	m.mu.RLock()
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		// Skip disconnected clients
		if client.IsDisconnected() {
			continue
		}
		clients[name] = client
	}
	m.mu.RUnlock()

	result := make(map[string][]Tool)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error

	for name, client := range clients {
		wg.Add(1)
		serverName, c := name, client
		async.GoSafe(func() {
			defer wg.Done()

			toolsResult, err := c.ListTools(ctx)
			if err != nil {
				mu.Lock()
				// Simplify error message
				if ctx.Err() == context.DeadlineExceeded {
					errs = append(errs, fmt.Errorf("%s: timeout", serverName))
				} else {
					errs = append(errs, fmt.Errorf("%s: %v", serverName, err))
				}
				mu.Unlock()
				return
			}

			mu.Lock()
			result[serverName] = toolsResult.Tools
			mu.Unlock()
		})
	}

	wg.Wait()

	if len(errs) > 0 {
		// Simplify error messages
		var simplifiedErrs []string
		for _, e := range errs {
			simplifiedErrs = append(simplifiedErrs, e.Error())
		}
		if len(simplifiedErrs) == 1 {
			return result, fmt.Errorf("%s", simplifiedErrs[0])
		}
		return result, fmt.Errorf("%d servers failed", len(simplifiedErrs))
	}

	return result, nil
}

// CallTool calls a tool on a specific server
func (m *Manager) CallTool(ctx context.Context, serverName, toolName string, arguments map[string]interface{}) (*CallToolResult, error) {
	client, err := m.GetClient(serverName)
	if err != nil {
		return nil, err
	}

	return client.CallTool(ctx, toolName, arguments)
}

// GetAllResources returns all resources from all connected servers
func (m *Manager) GetAllResources(ctx context.Context) (map[string][]Resource, error) {
	m.mu.RLock()
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		// Skip disconnected clients
		if client.IsDisconnected() {
			continue
		}
		clients[name] = client
	}
	m.mu.RUnlock()

	result := make(map[string][]Resource)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error

	for name, client := range clients {
		wg.Add(1)
		serverName, c := name, client
		async.GoSafe(func() {
			defer wg.Done()

			resourcesResult, err := c.ListResources(ctx)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("failed to list resources from %s: %w", serverName, err))
				mu.Unlock()
				return
			}

			mu.Lock()
			result[serverName] = resourcesResult.Resources
			mu.Unlock()
		})
	}

	wg.Wait()

	if len(errs) > 0 {
		return result, fmt.Errorf("errors listing resources: %v", errs)
	}

	return result, nil
}

// ReadResource reads a resource from a specific server
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*ReadResourceResult, error) {
	client, err := m.GetClient(serverName)
	if err != nil {
		return nil, err
	}

	return client.ReadResource(ctx, uri)
}

// GetAllPrompts returns all prompts from all connected servers
func (m *Manager) GetAllPrompts(ctx context.Context) (map[string][]Prompt, error) {
	m.mu.RLock()
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		// Skip disconnected clients
		if client.IsDisconnected() {
			continue
		}
		clients[name] = client
	}
	m.mu.RUnlock()

	result := make(map[string][]Prompt)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error

	for name, client := range clients {
		wg.Add(1)
		serverName, c := name, client
		async.GoSafe(func() {
			defer wg.Done()

			promptsResult, err := c.ListPrompts(ctx)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("failed to list prompts from %s: %w", serverName, err))
				mu.Unlock()
				return
			}

			mu.Lock()
			result[serverName] = promptsResult.Prompts
			mu.Unlock()
		})
	}

	wg.Wait()

	if len(errs) > 0 {
		return result, fmt.Errorf("errors listing prompts: %v", errs)
	}

	return result, nil
}

// GetPrompt gets a prompt from a specific server
func (m *Manager) GetPrompt(ctx context.Context, serverName, promptName string, arguments map[string]string) (*GetPromptResult, error) {
	client, err := m.GetClient(serverName)
	if err != nil {
		return nil, err
	}

	return client.GetPrompt(ctx, promptName, arguments)
}

// Close closes all server connections
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var errs []error

	for name, client := range m.clients {
		if err := client.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close %s: %w", name, err))
		}
	}

	m.clients = make(map[string]*Client)
	m.configs = make(map[string]ServerConfig)

	if len(errs) > 0 {
		return fmt.Errorf("errors closing servers: %v", errs)
	}

	return nil
}

// LoadFromConfig loads servers from a configuration
func (m *Manager) LoadFromConfig(ctx context.Context, config *MCPConfig) error {
	var errs []error

	for _, serverConfig := range config.Servers {
		if serverConfig.Disabled {
			continue
		}

		if err := m.AddServer(ctx, serverConfig); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors loading servers: %v", errs)
	}

	return nil
}
