package chat

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestTruncateToolResultKeepsValidJSON 回归「工具结果被腰斩」：
//
// 修复前是 result[:16000] + "…[截断]"，23 台主机的列表在 last_seen_at 处被切断，
// 模型拿到的是一段残缺 JSON，只能回「列表被截断了」再翻页重查——43 环境那次
// 会话因此连发 5 次工具调用，结论也被读窄成「只有 3 台」。
//
// 期望：超限结果替换成合法 JSON 信封，汇总字段透传 + 明细是可解析的完整记录。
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
	// 分页建议必须与上游 page_size 上限对齐（100），不能再引导用 20 把
	// 23 台拆成两页（issue #12 判据4）。
	if !strings.Contains(hint, "100") || strings.Contains(hint, "≤ 20") {
		t.Fatalf("分页指引未与上游上限对齐: %q", hint)
	}
	if _, ok := envelope["_original_bytes"].(float64); !ok {
		t.Fatalf("_original_bytes 缺失: %v", envelope["_original_bytes"])
	}
	// 明细必须是可解析的完整记录数组，不是按字节切的半截字符串。
	items, ok := envelope["_items_preview"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("_items_preview 缺失: %v", envelope["_items_preview"])
	}
	first, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("预览元素不是对象: %T", items[0])
	}
	if first["hostname"] != "worker22610" {
		t.Fatalf("预览首条不完整: %+v", first)
	}
	// 信封本身必须远小于上限，别把截断做成二次膨胀。
	if len(got) > toolResultLimit {
		t.Fatalf("envelope too large: %d", len(got))
	}
}

// TestTruncateToolResultKeepsTotalAndCount issue #12 判据1：截断信封必须
// 带 total/条数——43 环境的「多少台在线」要一次调用就能下结论。
//
// 同时验判据2：明细是字段裁剪后的完整记录（长字段丢掉），23 台全部装进
// 预算 ⇒ 模型数得清条数，不必翻页凑数。
func TestTruncateToolResultKeepsTotalAndCount(t *testing.T) {
	const hosts = 23
	rows := make([]string, 0, hosts)
	for i := 0; i < hosts; i++ {
		online := i%7 != 0
		status := "allowed"
		if !online {
			status = "blocked"
		}
		// 行里带一个 800 字节的长字段（现实里是 description/labels 之类），
		// 裁剪后才装得下全部 23 条。
		rows = append(rows, fmt.Sprintf(
			`{"id":%d,"hostname":"worker%04d","ip":"10.1.2.%d","status":"%s","online":%t,`+
				`"last_seen_at":"2026-12-14T09:20:00Z","note":"%s"}`,
			i+1, i+1, i+1, status, online, strings.Repeat("n", 800)))
	}
	big := `{"list":[` + strings.Join(rows, ",") +
		`],"total":23,"page":1,"page_size":50,"next_page":0}`
	if len(big) <= toolResultLimit {
		t.Fatalf("fixture too small: %d", len(big))
	}

	got := truncateToolResult(big)
	var env map[string]any
	if err := json.Unmarshal([]byte(got), &env); err != nil {
		t.Fatalf("信封不是合法 JSON: %v", err)
	}

	// 判据1：汇总字段原样透传。
	if env["total"] != float64(hosts) {
		t.Errorf("total = %v, want %d（总量被丢 = 模型只能翻页）", env["total"], hosts)
	}
	if env["page_size"] != float64(50) {
		t.Errorf("page_size = %v, want 50", env["page_size"])
	}
	if env["next_page"] != float64(0) {
		t.Errorf("next_page = %v, want 0", env["next_page"])
	}
	if env["_items_total"] != float64(hosts) {
		t.Errorf("_items_total = %v, want %d", env["_items_total"], hosts)
	}
	// 判据2：23 条完整记录全进预览 ⇒ 一次调用就够（returned = 预览条数）。
	items, ok := env["_items_preview"].([]any)
	if !ok {
		t.Fatalf("_items_preview 缺失: %v", env["_items_preview"])
	}
	if len(items) != hosts || env["returned"] != float64(hosts) {
		t.Fatalf("预览条数 = %d (returned=%v), want %d——装不下就还得翻页",
			len(items), env["returned"], hosts)
	}
	online := 0
	for _, it := range items {
		row, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("预览元素不是完整对象: %T", it)
		}
		if _, has := row["hostname"]; !has {
			t.Fatalf("预览记录缺 hostname: %+v", row)
		}
		if _, has := row["online"]; !has {
			t.Fatalf("预览记录缺 online（在线数没法数）: %+v", row)
		}
		if _, has := row["note"]; has {
			t.Fatalf("长字段 note 应被裁掉，否则 23 条装不进预算: %+v", row)
		}
		if v, ok := row["online"].(bool); ok && v {
			online++
		}
	}
	// i=0/7/14/21 离线 ⇒ 19 在线（23 条全在预览里，模型自己数得出来）。
	if online != 19 {
		t.Errorf("按预览数出的在线数 = %d, want 19（一次调用即可答）", online)
	}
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

// TestTruncateToolResultPlainTextFallback 非 JSON 回执（纯文本）也要给
// 合法信封 + 兜底预览，不能把截断做成非法 JSON。
func TestTruncateToolResultPlainTextFallback(t *testing.T) {
	big := strings.Repeat("说明文字", 5000)
	got := truncateToolResult(big)
	var env map[string]any
	if err := json.Unmarshal([]byte(got), &env); err != nil {
		t.Fatalf("非 JSON 回执的信封必须合法: %v", err)
	}
	if env["_truncated"] != true {
		t.Fatalf("_truncated = %v", env["_truncated"])
	}
	preview, _ := env["_preview"].(string)
	// 半个汉字被 json.Marshal 换成 U+FFFD（3 字节）会有轻微膨胀，留余量。
	if preview == "" || len(preview) > truncateFallbackPreview+16 {
		t.Fatalf("兜底预览不可用: len=%d", len(preview))
	}
}
