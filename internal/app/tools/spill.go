package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/app/spillstore"
)

// ReadSpillTool 分页取回被上下文预算截断存档的工具结果原文。
// textx/spill 姊妹机制：spill 管「输出超预算被截断」的落盘，read_spill
// 管取回——hint（TruncHint）里的 spill:<name> 定位符就是本工具的入参。
type ReadSpillTool struct {
	Store *spillstore.Store
}

func (t *ReadSpillTool) Name() string { return "manage_read_spill" }

// RiskLevel 只读分页取回 → 低危（issue #10 矩阵）。
func (t *ReadSpillTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ReadSpillTool) Description() string {
	return "分页取回此前因上下文预算被截断存档的工具结果原文。" +
		"当历史里的工具结果带「输出超预算已截断…spill:<name>」提示时，" +
		"用 name（可带或不带 spill: 前缀）分页读取，offset/limit 续页；" +
		"优先仍建议用采集工具的过滤/分页参数缩小范围重查。"
}

func (t *ReadSpillTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"name"}, map[string]any{
		"name":   map[string]any{"type": "string", "description": "存档定位符（spill:<name> 或裸文件名）"},
		"offset": map[string]any{"type": "integer", "description": "字节偏移，默认 0；用返回的 next_offset 续页"},
		"limit":  map[string]any{"type": "integer", "description": "本页最大字节数，默认 8192，最大 16384"},
	})
}

func (t *ReadSpillTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Name   string `json:"name"`
		Offset int64  `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	// 模型可能照抄 hint 里的 spill:<name> 定位符——前缀剥掉再解析。
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(in.Name), "spill:"))
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if t.Store == nil || !t.Store.Enabled() {
		return nil, fmt.Errorf("spill 面未装配，无存档可取")
	}
	if tctx == nil || tctx.SessionID == "" {
		// 会话归属是隔离判据：缺 session 标识拒绝执行（不猜归属）。
		return nil, fmt.Errorf("无法归属会话（缺 session 标识），拒绝执行")
	}
	page, err := t.Store.Page(tctx.SessionID, name, in.Offset, in.Limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":        page.Name,
		"offset":      page.Offset,
		"bytes":       page.Bytes,
		"total":       page.Total,
		"eof":         page.EOF,
		"next_offset": page.NextOffset,
		"content":     page.Content,
	}, nil
}

// RegisterReadSpill 挂 read_spill（存档面未装配时不注册，避免模型拿到
// 恒失败的工具）。
func RegisterReadSpill(reg *Registry, store *spillstore.Store) bool {
	if store == nil || !store.Enabled() {
		return false
	}
	reg.Register(&ReadSpillTool{Store: store})
	return true
}
