// Package eval 标准故障集与根因命中率评测（ai-service #9）：
//
//	故障集（YAML/JSON 夹具：现象 prompt + 注入/mock 证据集 + 期望根因 + 期望 evidence_ids）
//	→ 回放（fake：脚本化结论测管线；llm：真实模型，手动）→ 评分
//	→ 评测产物（JSON + Markdown 报告：逐用例通过与否、根因命中率、证据覆盖、可追溯率）。
//
// 评分口径（单源，测试锚定）：
//   - 根因命中：归一化后 exact / 别名 / 互含（命中 = Hit）；
//     另出字符 bigram Dice 相似度（0~1）作部分得分参考；
//   - 证据覆盖：期望 evidence_id 集的 precision / recall / F1；
//   - 通过条件：根因命中 ∧ 结论合格（Seal 通过）∧ evidence recall ≥ 阈值。
//
// 确定性：fake 模式不依赖网络与模型（CI 跑这条），同一故障集多次评测
// 结果可比；llm 模式为手动基线采集，不进 CI。
package eval

import (
	"fmt"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/diag/catalog"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// MinEvidenceRecall 通过所需的最低证据召回率（期望 evidence_id 被引用的比例）。
// 放宽到 0.5：允许结论多引/少引一条边，但关键证据至少命中一半。
const MinEvidenceRecall = 0.5

// FaultCase 一条标准故障用例（corpus 夹具的 schema）。
type FaultCase struct {
	// ID 用例唯一标识（kebab-case，报告/留档按此对齐）。
	ID string `json:"id"`
	// Title 人类可读标题。
	Title string `json:"title"`
	// Scenario 故障场景描述（背景）。
	Scenario string `json:"scenario"`
	// Environment 环境（节点角色/拓扑/内核版本等）。
	Environment string `json:"environment"`
	// Injection 注入方式（如何复现该故障：真实注入 / 现场案例回放）。
	Injection string `json:"injection"`
	// Phenomenon 现象 prompt（喂给诊断的用户问题）。
	Phenomenon string `json:"phenomenon"`
	// Presets 期望采集的 diaglite catalog preset（与 internal/diag/catalog 对齐）。
	Presets []string `json:"presets"`
	// Evidence 注入/mock 证据集（Evidence Contract 形态，逐条过 Record.Validate）。
	Evidence []*evidence.Record `json:"evidence"`
	// ExpectedRootCause 期望根因（评测比对的真相源）。
	ExpectedRootCause string `json:"expected_root_cause"`
	// ExpectedAliases 期望根因的别名集（大小写/措辞变体，命中任一即 Hit）。
	ExpectedAliases []string `json:"expected_aliases"`
	// ExpectedEvidenceIDs 期望结论引用的 evidence_id（关键证据子集）。
	ExpectedEvidenceIDs []string `json:"expected_evidence_ids"`
	// Tags 分类标签（oom/io/net/fs/…，报告分组与检索用）。
	Tags []string `json:"tags,omitempty"`
}

// AvailableEvidenceIDs 该用例注入的证据编号集（结论校验的 available 口径）。
func (c *FaultCase) AvailableEvidenceIDs() []string {
	out := make([]string, 0, len(c.Evidence))
	for _, r := range c.Evidence {
		if r != nil && strings.TrimSpace(r.EvidenceID) != "" {
			out = append(out, r.EvidenceID)
		}
	}
	return out
}

// ValidateCase 故障集 schema 校验（加载时逐条执行；错误带用例 id）。
func ValidateCase(c *FaultCase) error {
	if c == nil {
		return fmt.Errorf("用例为空")
	}
	id := strings.TrimSpace(c.ID)
	if id == "" {
		return fmt.Errorf("id 不能为空")
	}
	bad := func(format string, args ...any) error {
		return fmt.Errorf("用例 %s: %s", id, fmt.Sprintf(format, args...))
	}
	for name, v := range map[string]string{
		"title": c.Title, "scenario": c.Scenario, "environment": c.Environment,
		"injection": c.Injection, "phenomenon": c.Phenomenon,
	} {
		if strings.TrimSpace(v) == "" {
			return bad("%s 不能为空", name)
		}
	}
	// preset 必须存在于 diag catalog（故障集与真实采集面同源，防止悬空引用）。
	if len(c.Presets) == 0 {
		return bad("presets 至少 1 个")
	}
	for _, p := range c.Presets {
		if _, ok := catalog.ToolByID(strings.TrimSpace(p)); !ok {
			return bad("preset %q 不在 diag catalog 中", p)
		}
	}
	// 证据集：≥1 条，逐条过 Evidence Contract，编号唯一且 ev_ 形态。
	if len(c.Evidence) == 0 {
		return bad("evidence 至少 1 条")
	}
	seen := map[string]bool{}
	for i, r := range c.Evidence {
		if r == nil {
			return bad("evidence[%d] 为空", i)
		}
		if err := r.Validate(); err != nil {
			return bad("evidence[%d]（%s）违反契约: %v", i, r.EvidenceID, err)
		}
		if seen[r.EvidenceID] {
			return bad("evidence_id 重复: %s", r.EvidenceID)
		}
		seen[r.EvidenceID] = true
	}
	// 期望根因 + 至少 1 个别名（别名匹配是命中口径的一部分）。
	if strings.TrimSpace(c.ExpectedRootCause) == "" {
		return bad("expected_root_cause 不能为空")
	}
	if len(c.ExpectedAliases) == 0 {
		return bad("expected_aliases 至少 1 个（命中依赖别名匹配）")
	}
	for _, a := range c.ExpectedAliases {
		if strings.TrimSpace(a) == "" {
			return bad("expected_aliases 含空串")
		}
	}
	// 期望证据：≥1、ev_ 形态、必须落在夹具证据集内（不许引用不存在的编号）。
	if len(c.ExpectedEvidenceIDs) == 0 {
		return bad("expected_evidence_ids 至少 1 个")
	}
	for _, e := range c.ExpectedEvidenceIDs {
		if !strings.HasPrefix(e, "ev_") {
			return bad("expected_evidence_id 需形如 ev_001: %q", e)
		}
		if !seen[e] {
			return bad("expected_evidence_id %q 不在夹具证据集内", e)
		}
	}
	return nil
}
