package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tuxbuddy/tuxai-service/internal/app/mcp"
)

// MCPTool 把 MCP server 工具包装为服务端 Tool，命名 "{server}_{tool}"（对齐上游）。
type MCPTool struct {
	Server *mcp.Client
	Tool   mcp.Tool
}

func (t *MCPTool) Name() string { return t.Server.Name() + "_" + t.Tool.Name }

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
	result, err := t.Server.CallTool(ctx, t.Tool.Name, args)
	if err != nil {
		return nil, err
	}
	if result.IsError {
		return nil, fmt.Errorf("mcp tool error: %s", result.Text())
	}
	return result.Text(), nil
}

// RegisterMCPTools 把已连接 MCP server 的工具注册进 registry。
// 返回注册的工具数。
func RegisterMCPTools(r *Registry, mgr *mcp.Manager) int {
	count := 0
	ctx := context.Background()
	for _, name := range mgr.Names() {
		client, ok := mgr.Get(name)
		if !ok {
			continue
		}
		tools, err := client.ListTools(ctx)
		if err != nil {
			continue
		}
		for _, t := range tools {
			r.Register(&MCPTool{Server: client, Tool: t})
			count++
		}
	}
	return count
}

// SanitizeMCPToolName 上游工具名 defensively 清理（禁止注入分隔符）。
func SanitizeMCPToolName(server, tool string) string {
	return strings.ReplaceAll(server+"_"+tool, " ", "_")
}
