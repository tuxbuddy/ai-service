package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/tuxbuddy/ai-service/internal/app/memory"
)

// SchemaObject 组装 JSON Schema。
// required 为 nil 时必须序列化成 [] 而非 null：DeepSeek/GLM 容忍 null，
// 但 qwen3.8-flash-2 会按 JSON Schema 严格校验并直接返回 400
// （Tool function has invalid 'parameters' schema: None is not of type 'array'），
// 导致带工具的整轮对话失败。
func SchemaObject(required []string, props map[string]any) json.RawMessage {
	if required == nil {
		required = []string{}
	}
	raw, _ := json.Marshal(map[string]any{
		"type":       "object",
		"properties": props,
		"required":   required,
	})
	return raw
}

// UpdateMemoryTool 写入/更新用户长期记忆（对齐上游 agent_manager 内置 memory 工具）。
type UpdateMemoryTool struct {
	Store *memory.Store
}

func (t *UpdateMemoryTool) Name() string { return "manage_update_memory" }

// RiskLevel 变更类（写入/覆盖长期记忆）→ 高危（issue #10 矩阵）。
func (t *UpdateMemoryTool) RiskLevel() RiskLevel { return RiskHigh }

func (t *UpdateMemoryTool) Description() string {
	return "保存或更新一条长期记忆（同标题覆盖）。用于记住用户环境、偏好、机器信息等事实。"
}

func (t *UpdateMemoryTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"title", "content"}, map[string]any{
		"title":   map[string]any{"type": "string", "description": "记忆标题（唯一键）"},
		"content": map[string]any{"type": "string", "description": "记忆正文"},
		"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "标签"},
	})
}

func (t *UpdateMemoryTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Title   string   `json:"title"`
		Content string   `json:"content"`
		Tags    []string `json:"tags"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if in.Title == "" || in.Content == "" {
		return nil, fmt.Errorf("title and content are required")
	}
	entry := &memory.Entry{
		UserID:    tctx.UserID,
		MachineIP: tctx.MachineIP,
		Title:     in.Title,
		Content:   in.Content,
		Tags:      in.Tags,
	}
	if err := t.Store.Upsert(ctx, entry); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "title": in.Title}, nil
}

// ListMemoriesTool 列出/检索用户记忆。
type ListMemoriesTool struct {
	Store *memory.Store
}

func (t *ListMemoriesTool) Name() string { return "manage_list_memories" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *ListMemoriesTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ListMemoriesTool) Description() string {
	return "列出当前用户的长期记忆；可提供 keyword 检索。"
}

func (t *ListMemoriesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"keyword": map[string]any{"type": "string", "description": "可选关键词过滤"},
		"limit":   map[string]any{"type": "integer", "description": "最多返回条数，默认 50"},
	})
}

func (t *ListMemoriesTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Keyword string `json:"keyword"`
		Limit   int    `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if in.Limit <= 0 {
		in.Limit = 50
	}
	var (
		entries []*memory.Entry
		err     error
	)
	if in.Keyword != "" {
		entries, err = t.Store.Search(ctx, tctx.UserID, in.Keyword, in.Limit)
	} else {
		entries, err = t.Store.List(ctx, tctx.UserID, in.Limit)
	}
	if err != nil {
		return nil, err
	}
	// 存量记忆里可能写着改名前的工具词形（ocm_* / 裸名 / ai_*）：读取面做
	// 一次迁移（issue #11 判据4），模型照抄旧名时不会又撞一次「未注册」。
	for _, e := range entries {
		if e == nil {
			continue
		}
		e.Content = RewriteLegacyNames(e.Content)
	}
	return entries, nil
}

// RegisterMemoryTools 把 memory 工具组装进注册表。
func RegisterMemoryTools(r *Registry, store *memory.Store) {
	r.Register(&UpdateMemoryTool{Store: store})
	r.Register(&ListMemoriesTool{Store: store})
}
