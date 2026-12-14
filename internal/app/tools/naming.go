// naming.go — 工具命名单源（issue #11：工具目录命名前缀不一致）。
//
// # 根因
//
// 早期改名（ocm_* → manage_*）只覆盖了 manager 组，附属工具（memory /
// spill / probe / skill / diag / msg_etl）保留裸名或 ai_ 前缀：同一份目录里
// 三种词形混排，模型没有稳定的前缀线索，只能猜——43 环境实测它第一步就猜了
// 个不存在的 `list_projects`，白跑一个往返才改用 `manage_list_projects`。
//
// # 判据（issue #11）
//
//  1. 统一命名：同一次改名把**所有**内置工具覆盖到 NamePrefix（manage_）
//     之下，目录里前缀线索恒定；
//  2. 旧词形不作废：改名前的裸名 / ocm_* / ai_* 经 Resolve 归一到现名——
//     存量会话历史、长期记忆、Profile toolset、permgate 配置里的旧写法照常
//     命中（等价于「迁移」，比逐条标失效更彻底）；真正查无此名的调用返回
//     结构化 {"error":"unknown_tool","candidates":[...]} 纠正建议，而不是
//     一句中文；
//  3. 漂移门：naming_test.go 双向对账 目录 ↔ 注册表（同 risk matrix 口径），
//     并逐个空参执行断言不出现「工具未注册」。
//
// MCP 工具名由 server 前缀（server_tool）动态给定，不进本词形约定。
package tools

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// NamePrefix 内置工具统一前缀（模型可见目录的唯一前缀词形）。
const NamePrefix = "manage_"

// legacyPrefixes 改名前的历史前缀（归一顺序：先剥旧前缀，再补现前缀）。
// ocm_ 是 manager 组的上一代词形；ai_ 是 msg_etl 组的旧词形。
var legacyPrefixes = []string{"ocm_", "ai_"}

// legacyToolNames 改名前的旧工具名 → 现名（显式钉死非对称改名，以及
// Resolve 的前缀规则覆盖不到的词形）。RewriteLegacyNames 用它做文本迁移；
// 执行面的归一走 Registry.Resolve 的前缀规则（能兜住模型自造的裸名猜测）。
//
//nolint:gochecknoglobals // 旧名→现名是只读常量表。
var legacyToolNames = map[string]string{
	// memory / spill / probe / skill（原裸名）
	"update_memory": "manage_update_memory",
	"list_memories": "manage_list_memories",
	"read_spill":    "manage_read_spill",
	"confirm_probe": "manage_confirm_probe",
	"use_skill":     "manage_use_skill",
	// diag（原裸名）
	"diagnose_machine":               "manage_diagnose_machine",
	"get_diagnosis_session":          "manage_get_diagnosis_session",
	"list_recent_diagnosis_sessions": "manage_list_recent_diagnosis_sessions",
	"list_diagnosis_presets":         "manage_list_diagnosis_presets",
	"search_diagnosis_kb":            "manage_search_diagnosis_kb",
	"collect_kernel_evidence":        "manage_collect_kernel_evidence",
	// msg_etl（原 ai_ 前缀）
	"ai_metrics_overview": "manage_metrics_overview",
	"ai_metrics_query":    "manage_metrics_query",
	"ai_metrics_series":   "manage_metrics_series",
	// manager 组：ocm_ 时代词形 + 无前缀词形（issue #11 判据4 认定的「旧名」）
	"ocm_list_instance_ips":         "manage_list_instance_ips",
	"ocm_describe_instance":         "manage_describe_instance",
	"ocm_list_instance_packages":    "manage_list_instance_packages",
	"ocm_list_instance_system_args": "manage_list_instance_system_args",
	"ocm_list_instance_patches":     "manage_list_instance_patches",
	"ocm_list_metrics_meta":         "manage_list_metrics_meta",
	"ocm_list_projects":             "manage_list_projects",
	"ocm_list_instances":            "manage_list_instances",
	"list_instance_ips":             "manage_list_instance_ips",
	"describe_instance":             "manage_describe_instance",
	"list_instance_packages":        "manage_list_instance_packages",
	"list_instance_system_args":     "manage_list_instance_system_args",
	"list_instance_patches":         "manage_list_instance_patches",
	"list_metrics_meta":             "manage_list_metrics_meta",
	"list_projects":                 "manage_list_projects",
	"list_instances":                "manage_list_instances",
	// diag evidence（无前缀词形）
	"list_diagnosis_templates": "manage_list_diagnosis_templates",
	"start_kernel_diagnostic":  "manage_start_kernel_diagnostic",
	"get_kernel_diagnostic":    "manage_get_kernel_diagnostic",
	"cancel_kernel_diagnostic": "manage_cancel_kernel_diagnostic",
	// msg_etl（剥掉 ai_ 前缀的词形）
	"metrics_overview": "manage_metrics_overview",
	"metrics_query":    "manage_metrics_query",
	"metrics_series":   "manage_metrics_series",
}

// toolNameToken 蛇形词元（工具名的词法形态）；RewriteLegacyNames 据此定位。
var toolNameToken = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]*`)

// RewriteLegacyNames 把文本里的旧工具名词元换成现名（issue #11 判据4：
// 存量长期记忆 / 依赖库写死的 hint 文案里还留着旧词形，读取面做一次迁移，
// 模型不再照抄一个「已改名」的写法）。
//
// 只替换整词元且命中原名的（词边界由正则切词保证），现名本身原样保留。
func RewriteLegacyNames(text string) string {
	if text == "" || !strings.Contains(text, "_") {
		return text
	}
	return toolNameToken.ReplaceAllStringFunc(text, func(tok string) string {
		if to, ok := legacyToolNames[tok]; ok {
			return to
		}
		return tok
	})
}

// SuggestCandidates 未注册工具名的纠正建议（判据2）：按编辑距离取最接近的
// 已注册名，最多 maxCandidates 个；无近邻返回空切片。
func SuggestCandidates(name string, registered []string, max int) []string {
	name = strings.TrimSpace(name)
	if name == "" || len(registered) == 0 || max <= 0 {
		return nil
	}
	// 阈值随长度放宽：短名要求严格（避免把不相干的短名都算成近邻）。
	limit := 3
	if len(name) < 8 {
		limit = 2
	}
	type scored struct {
		name string
		dist int
	}
	hits := make([]scored, 0, 4)
	for _, cand := range registered {
		if cand == name {
			continue
		}
		d := levenshtein(name, cand, limit+1)
		if d <= limit {
			hits = append(hits, scored{name: cand, dist: d})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].dist != hits[j].dist {
			return hits[i].dist < hits[j].dist
		}
		return hits[i].name < hits[j].name
	})
	if len(hits) > max {
		hits = hits[:max]
	}
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.name)
	}
	return out
}

// UnknownToolResult 未注册工具的结构化回执（判据2）：机器可读的
// error/candidates + 人可读 hint，替代原先那句裸中文「工具未注册：X」。
func UnknownToolResult(name string, candidates []string) string {
	if candidates == nil {
		candidates = []string{}
	}
	raw, err := json.Marshal(map[string]any{
		"error":      "unknown_tool",
		"tool":       name,
		"candidates": candidates,
		"hint":       "工具名不合法：请从 candidates 里选一个，或对照可用工具目录（/tools）重新调用；不要重复请求同一个未注册的名字。",
	})
	if err != nil {
		// 映射只有标量与字符串切片，Marshal 不会失败；兜底保持可解析。
		return `{"error":"unknown_tool","candidates":[]}`
	}
	return string(raw)
}

// levenshtein 有上限的编辑距离：超过 max 直接返回 max+1（早停，省掉
// 完整矩阵——目录规模下调用频繁，不必算全）。
func levenshtein(a, b string, max int) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) > len(rb)+max || len(rb) > len(ra)+max {
		return max + 1
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if cur[j] < rowMin {
				rowMin = cur[j]
			}
		}
		if rowMin > max {
			return max + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
