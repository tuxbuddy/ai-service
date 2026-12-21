// truncate.go — 超长工具结果的截断信封（issue #12）。
//
// # 根因
//
// 只按字节硬切 + 半截 `_preview` 字符串，原结果里的 total/条数/分页字段
// 全被丢掉：43 环境问「多少台在线」，模型拿不到总量只能继续翻页，一次提问
// 烧了 9 次工具调用、35KB 输出（其中 2 次是内容完全相同的 27KB 截断信封）。
//
// # 现在的信封
//
//	{"_truncated":true,"_original_bytes":27726,
//	 "total":23,"returned":23,"next_page":0,        ← 顶层标量原样透传
//	 "_items_field":"list","_items_total":23,       ← 列表字段与本页总条数
//	 "_items_fields_trimmed":true,                  ← 明细做过字段裁剪
//	 "_items_preview":[{...完整记录...},...],        ← 合法 JSON，不是半截串
//	 "_hint":"..."}
//
// 判据：
//  1. 汇总字段（total/count/returned/next_page…）原样透传——模型一次调用
//     就能下总量结论，不必翻页凑数；
//  2. `_items_preview` 是**字段裁剪后的完整记录**（只留短标量：id/hostname/
//     ip/status…），不是按字节切的字符串——既可解析又能数条数；
//  3. `_hint` 的分页建议与上游 page_size 上限（100）对齐，不再引导用 20
//     把 23 台拆成两页。
package chat

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/oekit/pkg/stringx"
)

// toolResultLimit 是回灌给模型的单个工具结果上限（字节）。
const toolResultLimit = 16000

// truncateHeaderBudget 信封头部（顶层标量透传）的字节预算。
const truncateHeaderBudget = 2000

// truncateItemsBudget 明细预览（_items_preview）的字节预算——信封总长仍受
// toolResultLimit 约束，这里留出头部与 _hint 的余量。
const truncateItemsBudget = 8000

// truncateFieldCap 明细字段裁剪阈值：超过该字节数的字符串字段不进预览
// （长正文/大 blob 会把 23 条记录挤出预算，模型又数不清条数）。
const truncateFieldCap = 96

// truncateFallbackPreview 兜底字节切预览的长度（只在抽不出结构化明细时用）。
const truncateFallbackPreview = 2000

// truncateToolResult 把超长工具结果换成「可解析且带汇总」的截断信封。
//
// 直接按字节切会把 JSON 腰斩：43 环境实测，23 台主机的列表在 "last_seen_at"
// 处被切断，模型拿到的是一段残缺 JSON，只能回一句「列表被截断了」再翻页重查
// （那次会话因此连发 5 次工具调用，结论也被读窄成「k3s43 只有 3 台」）。
// 这里保证回给模型的仍是合法 JSON，且总量字段一个不丢。
func truncateToolResult(result string) string {
	envelope := map[string]any{
		"_truncated":      true,
		"_original_bytes": len(result),
	}
	fillTruncateEnvelope(envelope, result)
	envelope["_hint"] = truncateHint(envelope)

	encoded, err := json.Marshal(envelope)
	if err == nil && len(encoded) <= toolResultLimit {
		return string(encoded)
	}
	// 兜底：信封自身超限（头部字段异常肥）或序列化失败——砍掉明细预览，
	// 汇总字段是判据核心，必须保住。
	delete(envelope, "_items_preview")
	delete(envelope, "_preview")
	delete(envelope, "returned")
	if b, e := json.Marshal(envelope); e == nil && len(b) <= toolResultLimit {
		return string(b)
	}
	if len(result) > toolResultLimit {
		return clipString(result, toolResultLimit)
	}
	return result
}

// fillTruncateEnvelope 从原结果抽取「顶层汇总标量 + 列表明细预览」进信封。
func fillTruncateEnvelope(env map[string]any, result string) {
	var doc any
	if err := json.Unmarshal([]byte(result), &doc); err != nil {
		// 非 JSON（纯文本回执）：退回字节切预览，信封本身仍是合法 JSON。
		env["_preview"] = clipString(result, truncateFallbackPreview)
		return
	}

	var (
		scalars   map[string]any
		items     []any
		listField string
	)
	switch v := doc.(type) {
	case map[string]any:
		scalars = make(map[string]any, len(v))
		for k, val := range v {
			if strings.HasPrefix(k, "_") {
				continue // 信封自己的键不回灌，避免与 _truncated 等打架。
			}
			switch val.(type) {
			case map[string]any, []any:
				// 容器字段里挑最大的数组当明细列表（list/rows/items…）。
				if arr, ok := val.([]any); ok && len(arr) > len(items) {
					items, listField = arr, k
				}
			default:
				scalars[k] = val
			}
		}
	case []any:
		items = v
	default:
		// 顶层数字/布尔/字符串（巨大的 JSON 字符串回执）：字符串走兜底预览，
		// 标量当汇总字段透传——不能整段塞进信封，否则信封自己超限。
		if s, ok := v.(string); ok {
			env["_preview"] = clipString(s, truncateFallbackPreview)
		} else {
			env["value"] = v
		}
		return
	}

	// 顶层标量按稳定序 + 字节预算透传（total/count/returned/next_page…）。
	if len(scalars) > 0 {
		keys := make([]string, 0, len(scalars))
		for k := range scalars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		used := 0
		for _, k := range keys {
			raw, err := json.Marshal(scalars[k])
			if err != nil {
				continue
			}
			if used+len(raw) > truncateHeaderBudget {
				break
			}
			used += len(raw)
			env[k] = scalars[k]
		}
	}

	if len(items) == 0 {
		return
	}
	preview, kept, trimmed := trimItems(items, truncateItemsBudget)
	if kept == 0 {
		// 一条都放不下（超长字符串行等）：退回字节切预览，别让模型两眼一抹黑。
		env["_preview"] = clipString(result, truncateFallbackPreview)
		return
	}
	if listField != "" {
		env["_items_field"] = listField
	}
	env["_items_total"] = len(items)
	env["returned"] = kept
	env["_items_fields_trimmed"] = trimmed
	env["_items_preview"] = preview
}

// trimItems 取预算内能放下的**连续前缀**记录（每条都是完整可解析的 JSON）。
// 单条本身不可用（超长裸字符串）的元素跳过，不占预算。
func trimItems(items []any, budget int) (preview []any, kept int, trimmed bool) {
	preview = make([]any, 0, len(items))
	size := 2 // []
	for _, it := range items {
		clean, usable, did := trimItem(it)
		if !usable {
			continue
		}
		raw, err := json.Marshal(clean)
		if err != nil {
			continue
		}
		if did {
			trimmed = true
		}
		if size+len(raw)+1 > budget {
			break
		}
		preview = append(preview, clean)
		size += len(raw) + 1
		kept++
	}
	return preview, kept, trimmed
}

// trimItem 裁单条明细：对象只留短标量字段（数字/布尔/短字符串），数组与
// 超长字符串丢弃——预览的目的是让模型数得清条数、看得见关键标识。
// 返回 (裁剪结果, 是否可用, 是否发生过裁剪)。
func trimItem(v any) (any, bool, bool) {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		did := false
		for k, sub := range val {
			switch s := sub.(type) {
			case map[string]any, []any:
				did = true // 嵌套结构不进预览
				continue
			case string:
				if len(s) > truncateFieldCap {
					did = true
					continue
				}
				out[k] = s
			default:
				out[k] = s // number / bool / nil
			}
		}
		return out, true, did
	case string:
		if len(val) > truncateFieldCap {
			return nil, false, true
		}
		return val, true, false
	default:
		return v, true, false
	}
}

// truncateHint 组装给模型的截断指引（分页上限与上游 page_size 对齐：
// 100，而不是把 23 台拆成两页的 20）。
func truncateHint(env map[string]any) string {
	var b strings.Builder
	b.WriteString("工具结果超过 ")
	b.WriteString(strconv.Itoa(toolResultLimit))
	b.WriteString(" 字节，已截断：")
	if _, ok := env["total"]; ok {
		b.WriteString("总量/分页字段（total/returned/next_page…）已原样透传在本信封顶层，先据此下结论，不要靠翻页凑数。")
	}
	if _, ok := env["_items_preview"]; ok {
		b.WriteString("_items_preview 是字段裁剪后的前 N 条完整记录（_items_total 为本页总条数、returned 为预览条数），可直接解析与计数，但不是全量。")
	}
	if _, ok := env["_preview"]; ok {
		b.WriteString("_preview 是字节切的文本预览，不是完整结果。")
	}
	b.WriteString("确需完整明细时用 page_size 分页（上游上限 100，别用 20 这种过小值），" +
		"或加 keyword / project_id 收窄范围后重查；不要在缺数据时下「只有 N 条」的结论。")
	return b.String()
}

// clipString 按字节预算截断（rune 对齐，不产生非法 UTF-8 尾字节）。
func clipString(s string, n int) string {
	out, _ := stringx.TruncBytes(s, n)
	return out
}
