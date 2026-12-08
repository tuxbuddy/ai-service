package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/app/mcp"

	"github.com/oagentkit/toolname"
)

// MCPTool 把 MCP server 工具包装为服务端 Tool，命名 "{server}_{tool}"
// （对齐上游 ai-service 的 MCP 工具命名；MCP 协议实现移植自 ai-agent，
// 支持 stdio / SSE / streamable-HTTP 传输，出站经 netguard SSRF 防护）。
type MCPTool struct {
	Manager *mcp.Manager
	Server  string
	Tool    mcp.Tool
}

func (t *MCPTool) Name() string { return t.Server + "_" + t.Tool.Name }

func (t *MCPTool) Description() string {
	if t.Tool.Description != "" {
		return t.Tool.Description
	}
	return "MCP tool " + t.Tool.Name
}

func (t *MCPTool) Parameters() json.RawMessage {
	if len(t.Tool.InputSchema) > 0 {
		return t.Tool.InputSchema
	}
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

func (t *MCPTool) Execute(ctx context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	var argsMap map[string]any
	if len(args) > 0 {
		if err := json.Unmarshal(args, &argsMap); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	result, err := t.Manager.CallTool(ctx, t.Server, t.Tool.Name, argsMap)
	if err != nil {
		return nil, err
	}
	if result.IsError {
		return nil, fmt.Errorf("mcp tool error: %s", joinTexts(result))
	}
	return joinTexts(result), nil
}

func joinTexts(result *mcp.CallToolResult) string {
	var out strings.Builder
	for _, c := range result.Content {
		if c.Text != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(c.Text)
		}
	}
	return out.String()
}

// RegisterMCPTools 把已连接 MCP server 的全部工具注册进 registry
// （GetAllTools → map[server][]Tool）。返回注册的工具数。
func RegisterMCPTools(r *Registry, mgr *mcp.Manager) int {
	count := 0
	toolsMap, err := mgr.GetAllTools(context.Background())
	if err != nil {
		return 0
	}
	for server, mcpTools := range toolsMap {
		for _, t := range mcpTools {
			r.Register(&MCPTool{Manager: mgr, Server: server, Tool: t})
			count++
		}
	}
	return count
}

// SanitizeMCPToolName 工具名净化（oagentkit/toolname 单源：JS 标识符规整）。
// 返回空串表示名字完全不可用，调用方必须按「无效名」处理而非继续拼接。
func SanitizeMCPToolName(server, tool string) string {
	return toolname.Normalize(server + "_" + tool)
}
