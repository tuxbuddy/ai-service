package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ServerConfig represents configuration for an MCP server
type ServerConfig struct {
	Name     string            `json:"name"`
	Type     TransportType     `json:"type"` // "stdio", "sse", or "http"
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

// MCPConfig represents the complete MCP configuration
type MCPConfig struct {
	Servers []ServerConfig `json:"servers"`
}

// DefaultConfigPath returns the default path for the MCP configuration file
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}

	// 服务端与 ai-agent 的配置目录约定一致（~/.ai_agent/mcp.json）。
	return filepath.Join(home, ".ai_agent", "mcp.json"), nil
}

// LoadConfig loads the MCP configuration from a file
func LoadConfig(path string) (*MCPConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Return default empty config if file doesn't exist
			return &MCPConfig{
				Servers: []ServerConfig{},
			}, nil
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var config MCPConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	return &config, nil
}

// UnmarshalJSON 兼容两种形态：标准 {"servers":[...]} 与 Claude Desktop
// 的 {"mcpServers":{name:{command,args,env,url,...}}}（上游 ai-service 要求）。
func (c *MCPConfig) UnmarshalJSON(data []byte) error {
	var standard struct {
		Servers []ServerConfig `json:"servers"`
	}
	if err := json.Unmarshal(data, &standard); err == nil && standard.Servers != nil {
		c.Servers = standard.Servers
		return nil
	}
	var compat struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &compat); err != nil {
		return fmt.Errorf(`mcp config must be {"servers":[...]} or {"mcpServers":{...}}: %w`, err)
	}
	for name, raw := range compat.MCPServers {
		var sc ServerConfig
		if err := json.Unmarshal(raw, &sc); err != nil {
			return fmt.Errorf("parse mcpServers.%s: %w", name, err)
		}
		if sc.Name == "" {
			sc.Name = name
		}
		if sc.Type == "" {
			if sc.URL != "" {
				sc.Type = TransportSSE
			} else {
				sc.Type = TransportStdio
			}
		}
		c.Servers = append(c.Servers, sc)
	}
	return nil
}

// SaveConfig saves the MCP configuration to a file
func (c *MCPConfig) SaveConfig(path string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	if err := writePrivateFile(path, data); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	defer func() {
		_ = os.Remove(tmpName)
		if !closed {
			_ = tmp.Close()
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("set config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("close temporary config: %w", err)
	}
	closed = true
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// CreateTransport creates a transport based on the server configuration
func CreateTransport(config ServerConfig) (Transport, error) {
	switch config.Type {
	case TransportStdio:
		return NewStdioTransport(StdioTransportConfig{
			ServerName: config.Name,
			Command:    config.Command,
			Args:       config.Args,
			Env:        config.Env,
		}), nil

	case TransportSSE:
		if config.URL == "" {
			return nil, fmt.Errorf("URL is required for SSE transport")
		}
		return NewSSETransport(SSETransportConfig{
			ServerName: config.Name,
			URL:        config.URL,
			Headers:    config.Headers,
		}), nil

	case TransportHTTP:
		if config.URL == "" {
			return nil, fmt.Errorf("URL is required for HTTP transport")
		}
		return NewHTTPTransport(HTTPTransportConfig{
			ServerName: config.Name,
			URL:        config.URL,
			Headers:    config.Headers,
		}), nil

	default:
		return nil, fmt.Errorf("unsupported transport type: %s", config.Type)
	}
}

// CreateClient creates an MCP client based on the server configuration
func CreateClient(config ServerConfig) (*Client, error) {
	transport, err := CreateTransport(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create transport: %w", err)
	}

	return NewClient(transport), nil
}
