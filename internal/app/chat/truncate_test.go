package chat

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestTruncateToolResultKeepsValidJSON 回归「工具结果被腰斩」：
//
// 修复前是 result[:16000] + "…[截断]"，23 台主机的列表在 last_seen_at 处被切断，
// 模型拿到的是一段残缺 JSON，只能回「列表被截断了」再翻页重查——43 环境那次
// 会话因此连发 5 次工具调用，结论也被读窄成「只有 3 台」。
//
// 期望：超限结果替换成合法 JSON 信封，带 _hint 指引分页，且 _preview 可读。
func TestTruncateToolResultKeepsValidJSON(t *testing.T) {
	row := `{"id":1,"hostname":"worker22610","last_seen_at":"2026-12-14T09:20:00Z","cluster_id":124},`
	big := `{"list":[` + strings.Repeat(row, 400) + `{"id":999}],"total":401}`
	if len(big) <= toolResultLimit {
		t.Fatalf("fixture too small: %d", len(big))
	}

	got := truncateToolResult(big)
	var envelope map[string]any
	if err := json.Unmarshal([]byte(got), &envelope); err != nil {
		t.Fatalf("截断结果不是合法 JSON: %v", err)
	}
	if envelope["_truncated"] != true {
		t.Fatalf("_truncated = %v, want true", envelope["_truncated"])
	}
	hint, _ := envelope["_hint"].(string)
	if !strings.Contains(hint, "page_size") {
		t.Fatalf("缺少分页指引: %q", hint)
	}
	if _, ok := envelope["_original_bytes"].(float64); !ok {
		t.Fatalf("_original_bytes 缺失: %v", envelope["_original_bytes"])
	}
	preview, _ := envelope["_preview"].(string)
	if !strings.Contains(preview, "hostname") || len(preview) > 2000 {
		t.Fatalf("preview 不可用: len=%d", len(preview))
	}
	// 信封本身必须远小于上限，别把截断做成二次膨胀。
	if len(got) > toolResultLimit {
		t.Fatalf("envelope too large: %d", len(got))
	}
}

// TestTruncateToolResultHandlesBrokenUTF8 确认按字节切断产生的半个汉字不会
// 让信封变成非法 JSON（json.Marshal 会把无效字节替换成 U+FFFD）。
func TestTruncateToolResultHandlesBrokenUTF8(t *testing.T) {
	big := `{"list":["` + strings.Repeat("主机", 3000) + `"]}`
	got := truncateToolResult(big)
	if !json.Valid([]byte(got)) {
		t.Fatalf("invalid JSON after truncation")
	}
}
