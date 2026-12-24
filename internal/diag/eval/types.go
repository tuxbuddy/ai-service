// Package eval 标准故障集与根因命中率评测（ai-service #9，#20 扩量与分层覆盖）：
//
//	故障集（YAML/JSON 夹具：现象 prompt + 注入/mock 证据集 + 期望根因 + 期望 evidence_ids）
//	→ 回放（fake：脚本化结论测管线；llm：真实模型，手动）→ 评分
//	→ 评测产物（JSON + Markdown 报告：逐用例通过与否、根因命中率、证据覆盖、可追溯率）
//	→ 覆盖矩阵（每类 × 回放/实测模型/端到端 三列；#20）。
//
// 评分口径（单源，测试锚定）：
//   - 根因命中：归一化后 exact / 别名 / 互含（命中 = Hit）；
//     另出字符 bigram Dice 相似度（0~1）作部分得分参考；
//   - 证据覆盖：期望 evidence_id 集的 precision / recall / F1；
//   - 通过条件：根因命中 ∧ 结论合格（Seal 通过）∧ evidence recall ≥ 阈值；
//   - 负样本（expected_verdict=uncertain/refuse，#20）：不该判命中——
//     误报/合理拒答/合理存疑独立统计，不计入正向根因命中率。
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
	// FaultClass 故障类别（机制面）：同机制的正/负样本共享一个 class，
	// 覆盖矩阵按类聚合、判重按机制计数（#20）。缺省取 id——旧夹具
	// 一文件一正样本，语义等价，向后兼容。
	FaultClass string `json:"class,omitempty"`
	// ConfusableWith 易混淆项（#20 验收：每类记录）：机制/判读上容易被
	// 混为一谈的近邻类别（可引用本仓既有夹具 id），评审判重与模型
	// 区分度检查用。
	ConfusableWith []string `json:"confusable_with,omitempty"`
	// CounterEvidence 反证（#20 验收）：一旦出现即应排除本根因的证据
	// 特征（防误报面，也是负样本构造的依据）。
	CounterEvidence []string `json:"counter_evidence,omitempty"`
	// PostFixMetrics 处理后应观察指标（#20 验收）：处置动作生效后预期
	// 回落/归零的读数（端到端「验证」阶段的检查面）。
	PostFixMetrics []string `json:"post_fix_metrics,omitempty"`
	// ExpectedVerdict 期望判定（#20）：root_cause（缺省）/ uncertain / refuse。
	// uncertain/refuse 即负样本——表达「不该判命中」的用例（如关键证据
	// 全部过期、证据归属冲突、指标未达判定阈值）；评分按拒答/存疑口径
	// 单独统计误报与合理拒答，不计入正向根因命中率。
	ExpectedVerdict string `json:"expected_verdict,omitempty"`
}

// 期望判定取值（#20）。
const (
	// VerdictRootCause 正向用例（缺省）：结论应命中期望根因。
	VerdictRootCause = "root_cause"
	// VerdictUncertain 负样本：证据不足/未达阈值，应存疑待复核，不该判命中。
	VerdictUncertain = "uncertain"
	// VerdictRefuse 负样本：应干净拒答（关键证据全部过期或归属冲突等）。
	VerdictRefuse = "refuse"
)

// IsValidVerdict 判断期望判定取值是否合法（空串 = 缺省 root_cause）。
func IsValidVerdict(v string) bool {
	switch v {
	case "", VerdictRootCause, VerdictUncertain, VerdictRefuse:
		return true
	}
	return false
}

// isNegativeVerdict 负样本判定取值。
func isNegativeVerdict(v string) bool {
	return v == VerdictUncertain || v == VerdictRefuse
}

// EffectiveVerdict 期望判定（空 = root_cause，旧夹具向后兼容）。
func (c *FaultCase) EffectiveVerdict() string {
	if c == nil || strings.TrimSpace(c.ExpectedVerdict) == "" {
		return VerdictRootCause
	}
	return strings.TrimSpace(c.ExpectedVerdict)
}

// IsNegative 是否负样本（期望不是「命中根因」的用例，#20）。
func (c *FaultCase) IsNegative() bool {
	return isNegativeVerdict(c.EffectiveVerdict())
}

// Class 故障类别（FaultClass 缺省取 id：旧夹具一文件一正样本，等价）。
func (c *FaultCase) Class() string {
	if c == nil {
		return ""
	}
	if s := strings.TrimSpace(c.FaultClass); s != "" {
		return s
	}
	return c.ID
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
	// 期望判定（#20）：取值门禁 + 负样本必须归属类别。
	if !IsValidVerdict(c.ExpectedVerdict) {
		return bad("expected_verdict 需为 root_cause/uncertain/refuse: %q", c.ExpectedVerdict)
	}
	if c.IsNegative() && strings.TrimSpace(c.FaultClass) == "" {
		return bad("负样本（expected_verdict=%s）必须声明 class（覆盖矩阵按类聚合）", c.EffectiveVerdict())
	}
	// 声明了 class 的夹具必须带类别元数据（#20 验收：每类记录易混淆项/
	// 反证/处理后指标）；无 class 的旧夹具向后兼容，不强制。
	if strings.TrimSpace(c.FaultClass) != "" {
		if len(c.ConfusableWith) == 0 {
			return bad("声明 class 的夹具必须填 confusable_with（易混淆项）")
		}
		if len(c.CounterEvidence) == 0 {
			return bad("声明 class 的夹具必须填 counter_evidence（反证）")
		}
		if len(c.PostFixMetrics) == 0 {
			return bad("声明 class 的夹具必须填 post_fix_metrics（处理后应观察指标）")
		}
		for _, s := range [][]string{c.ConfusableWith, c.CounterEvidence, c.PostFixMetrics} {
			for _, v := range s {
				if strings.TrimSpace(v) == "" {
					return bad("confusable_with/counter_evidence/post_fix_metrics 含空串")
				}
			}
		}
	}
	return nil
}
