package mcp

import (
	"context"
	"fmt"
)

// MCPManagerInterface defines the interface for MCP manager operations
type MCPManagerInterface interface {
	GetAllTools(ctx context.Context) (map[string][]Tool, error)
	CallTool(ctx context.Context, serverName, toolName string, params map[string]interface{}) (*CallToolResult, error)
	GetAllResources(ctx context.Context) (map[string][]Resource, error)
	ReadResource(ctx context.Context, serverName, uri string) (*ReadResourceResult, error)
	GetAllPrompts(ctx context.Context) (map[string][]Prompt, error)
	GetPrompt(ctx context.Context, serverName, promptName string, arguments map[string]string) (*GetPromptResult, error)
	ListServers() []string
	Close() error
}

// MCPManager manages MCP servers using the new MCP implementation
type MCPManager struct {
	manager MCPManagerInterface
}

// NewMCPManager creates a new MCP manager
func NewMCPManager() *MCPManager {
	return &MCPManager{
		manager: NewManager(ImplementationInfo{
			Name:    "ai-service",
			Version: "1.0.0",
		}),
	}
}

// LoadFromConfig loads MCP servers from configuration
func (m *MCPManager) LoadFromConfig(ctx context.Context, configPath string) error {
	// Get the underlying Manager
	mgr, ok := m.manager.(*Manager)
	if !ok {
		return fmt.Errorf("invalid manager type")
	}

	// Load MCP configuration
	var config *MCPConfig
	var err error

	if configPath != "" {
		config, err = LoadConfig(configPath)
	} else {
		// Use default config path
		defaultPath, pathErr := DefaultConfigPath()
		if pathErr != nil {
			return fmt.Errorf("failed to get default config path: %w", pathErr)
		}
		config, err = LoadConfig(defaultPath)
	}

	if err != nil {
		return fmt.Errorf("failed to load MCP config: %w", err)
	}

	// Load servers from config
	if err := mgr.LoadFromConfig(ctx, config); err != nil {
		return fmt.Errorf("failed to load MCP servers: %w", err)
	}

	return nil
}

// StartServer starts an MCP server
func (m *MCPManager) StartServer(ctx context.Context, cfg ServerConfig) error {
	// Get the underlying Manager
	mgr, ok := m.manager.(*Manager)
	if !ok {
		return fmt.Errorf("invalid manager type")
	}

	// Determine transport type
	var transportType TransportType
	switch cfg.Type {
	case "stdio":
		transportType = TransportStdio
	case "sse":
		transportType = TransportSSE
	case "http":
		transportType = TransportHTTP
	case "":
		// Auto-detect: if URL is set, use SSE; otherwise use stdio
		if cfg.URL != "" {
			transportType = TransportSSE
		} else {
			transportType = TransportStdio
		}
	default:
		return fmt.Errorf("unsupported transport type: %s", cfg.Type)
	}

	// Convert config.MCPServerConfig to ServerConfig
	mcpConfig := ServerConfig{
		Name:     cfg.Name,
		Type:     transportType,
		Command:  cfg.Command,
		Args:     cfg.Args,
		Env:      cfg.Env,
		URL:      cfg.URL,
		Headers:  cfg.Headers,
		Disabled: cfg.Disabled,
	}

	return mgr.AddServer(ctx, mcpConfig)
}

// StopServer stops an MCP server
func (m *MCPManager) StopServer(name string) error {
	// Get the underlying Manager
	mgr, ok := m.manager.(*Manager)
	if !ok {
		return fmt.Errorf("invalid manager type")
	}

	return mgr.RemoveServer(name)
}

// GetAllTools returns all tools from all MCP servers（tools 适配由
// internal/app/tools.MCPTool 承担，避免循环依赖）。
func (m *MCPManager) GetAllTools(ctx context.Context) (map[string][]Tool, error) {
	return m.manager.GetAllTools(ctx)
}

// CallTool calls a tool on an MCP server
func (m *MCPManager) CallTool(ctx context.Context, serverName, toolName string, params map[string]interface{}) (string, error) {
	result, err := m.manager.CallTool(ctx, serverName, toolName, params)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("tool '%s' timeout, please check if MCP server '%s' is responding", toolName, serverName)
		}
		return "", fmt.Errorf("failed to call tool '%s': %v", toolName, err)
	}

	// Convert result to string
	if result.IsError {
		// Try to extract error message from content
		var errMsg string
		for _, content := range result.Content {
			if content.Text != "" {
				errMsg += content.Text
			}
		}
		if errMsg == "" {
			errMsg = "unknown error"
		}
		return "", fmt.Errorf("tool '%s' execution error: %s", toolName, errMsg)
	}

	// Combine all content
	var output string
	for _, content := range result.Content {
		if content.Text != "" {
			output += content.Text + "\n"
		}
	}

	return output, nil
}

// GetResources returns all resources from all MCP servers
func (m *MCPManager) GetResources(ctx context.Context) (map[string][]Resource, error) {
	return m.manager.GetAllResources(ctx)
}

// ReadResource reads a resource from a specific server
func (m *MCPManager) ReadResource(ctx context.Context, serverName, uri string) (*ReadResourceResult, error) {
	return m.manager.ReadResource(ctx, serverName, uri)
}

// GetPrompts returns all prompts from all MCP servers
func (m *MCPManager) GetPrompts(ctx context.Context) (map[string][]Prompt, error) {
	return m.manager.GetAllPrompts(ctx)
}

// GetPrompt gets a prompt from a specific server
func (m *MCPManager) GetPrompt(ctx context.Context, serverName, promptName string, arguments map[string]string) (*GetPromptResult, error) {
	return m.manager.GetPrompt(ctx, serverName, promptName, arguments)
}

// ListServers returns the names of all connected servers
func (m *MCPManager) ListServers() []string {
	return m.manager.ListServers()
}

// StopAll stops all MCP servers
func (m *MCPManager) StopAll() error {
	return m.manager.Close()
}

// MCPToolCall represents a tool call in MCP format
type MCPToolCall struct {
	Server string                 `json:"server"`
	Tool   string                 `json:"tool"`
	Params map[string]interface{} `json:"params"`
}
