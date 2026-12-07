// Package mcp 轻量 MCP（Model Context Protocol）客户端：stdio 传输 +
// tools/list + tools/call。配置兼容 Claude Desktop 的 mcp.json 形态。
// SSE / streamable-HTTP 传输留作后续扩展（上游支持，stdio 覆盖最常见场景）。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// ServerConfig 单个 MCP server（mcp.json 形态）。
type ServerConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// Disabled 跳过连接。
	Disabled bool `json:"disabled,omitempty"`
}

// Config mcp.json 的顶层结构。
type Config struct {
	MCPServers map[string]ServerConfig `json:"mcpServers"`
}

// LoadConfig 读取 mcp.json；文件不存在返回空配置。
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{MCPServers: map[string]ServerConfig{}}, nil
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.MCPServers == nil {
		cfg.MCPServers = map[string]ServerConfig{}
	}
	return &cfg, nil
}

// DefaultConfigPath 服务端 MCP 配置默认位置（与 tuxai-agent 的配置目录约定一致）。
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mcp.json"
	}
	return filepath.Join(home, ".tuxai_agent", "mcp.json")
}

// Tool 上游 MCP 工具描述。
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// CallResult tools/call 结果（text 内容拼接）。
type CallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError,omitempty"`
}

// Text 拼接全部 text 片段。
func (r *CallResult) Text() string {
	out := ""
	for _, c := range r.Content {
		out += c.Text
	}
	return out
}

// Client 单个 MCP server 连接（stdio 子进程）。
type Client struct {
	name   string
	cfg    ServerConfig
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	mu       sync.Mutex // 序列化请求写 + 响应配对
	nextID   atomic.Int64
	pending  map[int64]chan rpcResponse
	pendingMu sync.Mutex
	toolsMu  sync.RWMutex
	tools    []Tool

	closed atomic.Bool
}

// rpcResponse JSON-RPC 响应。
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message) }

// Start 启动子进程并完成 initialize 握手。
func Start(ctx context.Context, name string, cfg ServerConfig) (*Client, error) {
	if cfg.Command == "" {
		return nil, fmt.Errorf("mcp server %s: command is required", name)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.Env != nil {
		env := os.Environ()
		for k, v := range cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mcp server %s (%s): %w", name, cfg.Command, err)
	}

	c := &Client{
		name:    name,
		cfg:     cfg,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReaderSize(stdout, 64*1024),
		pending: map[int64]chan rpcResponse{},
	}

	// 读循环：按行读 JSON-RPC 响应，派发到 pending。
	go c.readLoop()

	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.call(initCtx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "tuxai-service", "version": "1.0"},
	}, &initResult); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp %s initialize: %w", name, err)
	}
	// initialized 通知。
	_ = c.notify("notifications/initialized", nil)
	return c, nil
}

// Name 服务名。
func (c *Client) Name() string { return c.name }

func (c *Client) writeLine(payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.stdin.Write(append(payload, '\n'))
	return err
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if err != nil {
		return err
	}
	ch := make(chan rpcResponse, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()
	if err := c.writeLine(req); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return err
	}
	select {
	case resp := <-ch:
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ctx.Err()
	}
}

func (c *Client) notify(method string, params any) error {
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	if err != nil {
		return err
	}
	return c.writeLine(req)
}

func (c *Client) readLoop() {
	for !c.closed.Load() {
		line, err := c.stdout.ReadString('\n')
		if err != nil {
			break
		}
		if line == "\n" || line == "\r\n" {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[resp.ID]
		c.pendingMu.Unlock()
		if ok {
			select {
			case ch <- resp:
			default:
			}
		}
	}
}

// ListTools tools/list（结果缓存）。
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	c.toolsMu.RLock()
	if len(c.tools) > 0 {
		defer c.toolsMu.RUnlock()
		return c.tools, nil
	}
	c.toolsMu.RUnlock()
	c.toolsMu.Lock()
	defer c.toolsMu.Unlock()
	var result struct {
		Tools []Tool `json:"tools"`
	}
	if err := c.call(ctx, "tools/list", map[string]any{}, &result); err != nil {
		return nil, err
	}
	c.tools = result.Tools
	return c.tools, nil
}

// CallTool tools/call。
func (c *Client) CallTool(ctx context.Context, tool string, args json.RawMessage) (*CallResult, error) {
	var result CallResult
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if err := c.call(ctx, "tools/call", map[string]any{
		"name": tool, "arguments": args,
	}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Close 关闭子进程（幂等）。
func (c *Client) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	return c.cmd.Wait()
}

// Manager 全部 MCP server 连接管理。
type Manager struct {
	mu      sync.Mutex
	clients map[string]*Client
}

// NewManager 构造。
func NewManager() *Manager { return &Manager{clients: map[string]*Client{}} }

// ConnectAll 连接配置中全部启用的 server；失败的服务跳过并返回错误列表。
func (m *Manager) ConnectAll(ctx context.Context, cfg *Config) []error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for name, sc := range cfg.MCPServers {
		if sc.Disabled {
			continue
		}
		client, err := Start(ctx, name, sc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		m.clients[name] = client
	}
	return errs
}

// Get 取连接。
func (m *Manager) Get(name string) (*Client, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[name]
	return c, ok
}

// Names 已连接的服务名。
func (m *Manager) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.clients))
	for n := range m.clients {
		out = append(out, n)
	}
	return out
}

// CloseAll 关闭全部连接。
func (m *Manager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		_ = c.Close()
	}
	m.clients = map[string]*Client{}
}
