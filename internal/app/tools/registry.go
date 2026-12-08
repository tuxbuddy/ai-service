// Package tools 工具编排：注册表 + OpenAI tools 协议转换。
// 对齐上游 ToolRegistry：name→ToolDefinition，执行时注入请求上下文。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
)

// ToolContext 执行工具时可用的请求上下文。
type ToolContext struct {
	SessionID string
	UserID    string
	// MachineIP 可选（记忆归属 / 诊断目标默认值）。
	MachineIP string
	// RawJWT 用户原始令牌（转发上游时透传；ManagerClient 未配静态令牌时使用）。
	RawJWT string
	// ProjectID 控制台当前项目 ID（工具默认作用域，可能为空）。
	ProjectID string
}

// Tool 服务端工具接口。
type Tool interface {
	Name() string
	Description() string
	// Parameters JSON Schema（OpenAI function.parameters）。
	Parameters() json.RawMessage
	// Execute 执行；返回值会 JSON 序列化为 tool 消息 content。
	Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error)
}

// Registry 线程安全工具注册表。
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry 构造。
func NewRegistry() *Registry {
	return &Registry{tools: map[string]Tool{}}
}

// Register 注册工具；重名覆盖（与上游语义一致）。
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

// Unregister 注销工具（MCP server 断开时）。
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

// Get 按名取工具。
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names 返回全部工具名（稳定排序）。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ToOpenAIFormat 导出全部工具为 OpenAI tools 定义（按名字稳定排序）。
func (r *Registry) ToOpenAIFormat() []llm.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]llm.ToolDef, 0, len(names))
	for _, n := range names {
		t := r.tools[n]
		params := t.Parameters()
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, llm.ToolDef{
			Type: "function",
			Function: llm.ToolDefFunc{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  params,
			},
		})
	}
	return out
}

// Execute 调用工具并返回 JSON 化结果字符串。
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage, tctx *ToolContext) (string, error) {
	t, ok := r.Get(name)
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	result, err := t.Execute(ctx, args, tctx)
	if err != nil {
		return "", err
	}
	if s, ok := result.(string); ok {
		return s, nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("marshal tool result: %w", err)
	}
	return string(raw), nil
}
