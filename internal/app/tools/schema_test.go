package tools

import (
	"encoding/json"
	"testing"
)

// 回归：required 为 nil 时必须输出 []，不能是 null。
// qwen3.8-flash-2 上游按 JSON Schema 严格校验，required:null 会 400，
// 导致 ai-service 带工具调用时整轮对话失败（见 43 环境复测记录）。
func TestSchemaObjectNilRequiredSerializesAsEmptyArray(t *testing.T) {
	raw := SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string"},
	})
	var got struct {
		Required json.RawMessage `json:"required"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal schema: %v (%s)", err, raw)
	}
	if string(got.Required) != "[]" {
		t.Fatalf("required = %s, want [] (schema=%s)", got.Required, raw)
	}
}

func TestSchemaObjectKeepsProvidedRequired(t *testing.T) {
	raw := SchemaObject([]string{"title", "content"}, map[string]any{
		"title":   map[string]any{"type": "string"},
		"content": map[string]any{"type": "string"},
	})
	var got struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	if len(got.Required) != 2 || got.Required[0] != "title" || got.Required[1] != "content" {
		t.Fatalf("required = %v, want [title content]", got.Required)
	}
}
