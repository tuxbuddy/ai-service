package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/fanout"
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
	return fanoutList(ctx, m.connectedClients(), "tools",
		func(ctx context.Context, c *Client) ([]Tool, error) {
			list, err := c.ListTools(ctx)
			if err != nil {
				return nil, err
			}
			return list.Tools, nil
		})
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
	return fanoutList(ctx, m.connectedClients(), "resources",
		func(ctx context.Context, c *Client) ([]Resource, error) {
			list, err := c.ListResources(ctx)
			if err != nil {
				return nil, err
			}
			return list.Resources, nil
		})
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
	return fanoutList(ctx, m.connectedClients(), "prompts",
		func(ctx context.Context, c *Client) ([]Prompt, error) {
			list, err := c.ListPrompts(ctx)
			if err != nil {
				return nil, err
			}
			return list.Prompts, nil
		})
}

// connectedClients 快照当前已连接的客户端（并发安全；断连服务端不参与扇出）。
func (m *Manager) connectedClients() map[string]*Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		if !client.IsDisconnected() {
			clients[name] = client
		}
	}
	return clients
}

// fanoutList 限并发扇出对每个已连服务端调 fetch，聚合 server→清单。
// 部分失败不丢弃整体：返回已成功结果 + 汇总错误（含各服务端原因）；
// fetch 的 panic 由 fanout 收编为逐项错误，不再可能打崩进程。
func fanoutList[T any](ctx context.Context, clients map[string]*Client, kind string,
	fetch func(context.Context, *Client) ([]T, error),
) (map[string][]T, error) {
	names := make([]string, 0, len(clients))
	for name := range clients {
		names = append(names, name)
	}
	sort.Strings(names) // 结果与错误顺序确定

	results, mapErr := fanout.Map(ctx, names, len(names),
		func(ctx context.Context, name string) ([]T, error) {
			list, err := fetch(ctx, clients[name])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			return list, nil
		})

	out := make(map[string][]T, len(names))
	for i, name := range names {
		if results[i] != nil {
			out[name] = results[i]
		}
	}
	if mapErr != nil {
		return out, fmt.Errorf("listing %s: %w", kind, mapErr)
	}
	return out, nil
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
