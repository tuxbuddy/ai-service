package eval

// coverage.go 覆盖矩阵（ai-service #20）：每类故障 × 回放（fake）/实测
// 模型（llm）/端到端 三列，机读（JSON）+ 人读（Markdown）双产物。
//
// 口径（验收：没有执行样本的格子明确标「未跑」，不得填成功）：
//   - 回放列由真实评测报告推导（BuildCoverage 不接受手填的回放状态）；
//   - 实测模型列只有显式传入 llm 或 blind 报告才按报告推导，否则一律 not_run；
//   - 端到端列只有显式传入演练结论才标已跑，否则一律 not_run——
//     离线回放分数不折算成端到端成功率；
//   - not_run / not_applicable 必须带原因（Validate 强制）。

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 覆盖格子的状态取值。
const (
	CoveragePassed        = "passed"         // 已跑且全部通过
	CoverageFailed        = "failed"         // 已跑但有失败/错误
	CoverageNotRun        = "not_run"        // 未跑（必须带原因）
	CoverageNotApplicable = "not_applicable" // 不适用（必须带原因）
)

// 缺省「未跑」原因（诚实口径：本机跑不了的层明确说明，不填成功；
// 「未跑：」前缀由 cellText 统一加，这里不重复）。
const (
	NotRunReasonLive = "llm 实测档需 DIAGEVAL_LLM_API_KEY 与脱敏数据配置（手动基线采集），本机未配置，离线回放分数不折算"
	NotRunReasonE2E  = "端到端需真实环境演练并逐阶段（发现/定位/采集/分析/规划/审批/执行/验证）留证，本机无演练环境，离线回放分数不折算"
)

// CoverageCell 覆盖矩阵的一个格子（某类 × 某层）。
type CoverageCell struct {
	// Status passed / failed / not_run / not_applicable。
	Status string `json:"status"`
	// Reason failed/not_run/not_applicable 时的说明（not_run 与
	// not_applicable 必填，Validate 强制）。
	Reason string `json:"reason,omitempty"`
}

// ClassCoverage 单类故障的三层覆盖。
type ClassCoverage struct {
	// Class 故障类别（机制面，判重按机制计数；#20）。
	Class string   `json:"class"`
	Cases []string `json:"cases"`
	// Positives / Negatives 该类正/负样本数（负样本 = uncertain/refuse）。
	Positives int `json:"positive_cases"`
	Negatives int `json:"negative_cases"`
	// Replay 离线管线回放（fake，CI 门禁）。
	Replay CoverageCell `json:"replay"`
	// LiveModel 实测模型，提示条件由矩阵的 LiveMode 给出。
	LiveModel CoverageCell `json:"live_model"`
	// E2E 端到端演练（真实环境，逐阶段留证）。
	E2E CoverageCell `json:"e2e"`
}

// CoverageMatrix 完整覆盖矩阵。
type CoverageMatrix struct {
	LiveMode    string          `json:"live_mode,omitempty"`
	GeneratedAt time.Time       `json:"generated_at"`
	CorpusSize  int             `json:"corpus_size"`
	ClassCount  int             `json:"class_count"`
	Classes     []ClassCoverage `json:"classes"`
	// *ClassesPassed 已跑且全绿的类数（口径：该层格子 = passed）。
	ReplayClassesPassed int `json:"replay_classes_passed"`
	LiveClassesPassed   int `json:"live_model_classes_passed"`
	E2EClassesPassed    int `json:"e2e_classes_passed"`
}

// BuildCoverage 由夹具集 + 真实评测报告构建覆盖矩阵。
//
//	replay：fake 回放报告（未跑传 nil）；
//	live：llm 或 blind 模式报告（未跑传 nil → not_run + 缺省原因）；
//	e2e：按故障类别提供端到端演练结论（未跑传 nil → not_run + 缺省原因）。
func BuildCoverage(cases []FaultCase, replay, live *Report, e2e map[string]CoverageCell) *CoverageMatrix {
	// Missing or swapped reports never count as runs for another layer.
	if replay != nil && replay.Mode != ModeFake {
		replay = nil
	}
	if live != nil && live.Mode != ModeLLM && live.Mode != ModeBlind {
		live = nil
	}
	byClass := map[string][]string{}
	positive := map[string]int{}
	negative := map[string]int{}
	classes := make([]string, 0, len(cases))
	for i := range cases {
		c := &cases[i]
		class := c.Class()
		if _, ok := byClass[class]; !ok {
			classes = append(classes, class)
		}
		byClass[class] = append(byClass[class], c.ID)
		if c.IsNegative() {
			negative[class]++
		} else {
			positive[class]++
		}
	}
	sort.Strings(classes)

	m := &CoverageMatrix{
		GeneratedAt: time.Now().UTC(),
		CorpusSize:  len(cases),
		ClassCount:  len(classes),
		Classes:     make([]ClassCoverage, 0, len(classes)),
	}
	if live != nil {
		m.LiveMode = live.Mode
	}
	for _, class := range classes {
		e2eCell, ok := e2e[class]
		if !ok {
			e2eCell = CoverageCell{Status: CoverageNotRun, Reason: NotRunReasonE2E}
		}
		ids := byClass[class]
		sort.Strings(ids)
		cc := ClassCoverage{
			Class:     class,
			Cases:     ids,
			Positives: positive[class],
			Negatives: negative[class],
			Replay:    cellFromReport(replay, ids, "回放"),
			LiveModel: cellFromReport(live, ids, "实测模型"),
			E2E:       e2eCell,
		}
		if live == nil {
			cc.LiveModel = CoverageCell{Status: CoverageNotRun, Reason: NotRunReasonLive}
		}
		m.Classes = append(m.Classes, cc)
		if cc.Replay.Status == CoveragePassed {
			m.ReplayClassesPassed++
		}
		if cc.LiveModel.Status == CoveragePassed {
			m.LiveClassesPassed++
		}
		if cc.E2E.Status == CoveragePassed {
			m.E2EClassesPassed++
		}
	}
	return m
}

// cellFromReport 从评测报告推导某层覆盖（报告缺失 = 未跑，不填成功）。
func cellFromReport(rep *Report, ids []string, layer string) CoverageCell {
	if rep == nil {
		return CoverageCell{Status: CoverageNotRun, Reason: layer + "层无评测报告"}
	}
	byID := make(map[string]*CaseResult, len(rep.Cases))
	for i := range rep.Cases {
		id := rep.Cases[i].ID
		if _, duplicate := byID[id]; duplicate {
			return CoverageCell{Status: CoverageFailed, Reason: "重复的评测编号 " + id}
		}
		byID[id] = &rep.Cases[i]
	}
	var errs, fails []string
	for _, id := range ids {
		c, ok := byID[id]
		if !ok {
			fails = append(fails, id+": 报告缺该用例")
			continue
		}
		if c.Err != "" {
			errs = append(errs, id+": "+c.Err)
		} else if !c.Pass {
			reason := strings.Join(c.FailReasons, "；")
			if reason == "" {
				reason = "未通过"
			}
			fails = append(fails, id+": "+reason)
		}
	}
	if len(errs) > 0 {
		return CoverageCell{Status: CoverageFailed, Reason: "运行错误：" + strings.Join(errs, "；")}
	}
	if len(fails) > 0 {
		return CoverageCell{Status: CoverageFailed, Reason: "未全绿：" + strings.Join(fails, "；")}
	}
	return CoverageCell{Status: CoveragePassed}
}

// Validate 矩阵自洽校验：状态取值合法；not_run / not_applicable 必须带
// 原因（验收：未跑的格子不得留白或冒充已跑）。
func (m *CoverageMatrix) Validate() error {
	if m.LiveMode != "" && m.LiveMode != ModeBlind && m.LiveMode != ModeLLM {
		return fmt.Errorf("live_mode %q 无效", m.LiveMode)
	}
	if m.ClassCount != len(m.Classes) {
		return fmt.Errorf("class_count=%d 与 classes 行数 %d 不一致", m.ClassCount, len(m.Classes))
	}
	for i := range m.Classes {
		cc := &m.Classes[i]
		if (cc.LiveModel.Status == CoveragePassed || cc.LiveModel.Status == CoverageFailed) && m.LiveMode == "" {
			return fmt.Errorf("类别 %s 的 live_model 缺少测评模式", cc.Class)
		}
		if len(cc.Cases) != cc.Positives+cc.Negatives {
			return fmt.Errorf("类别 %s: 用例数 %d ≠ 正 %d + 负 %d", cc.Class, len(cc.Cases), cc.Positives, cc.Negatives)
		}
		if cc.Positives == 0 {
			return fmt.Errorf("类别 %s 缺正样本（每类至少 1 个正向真相源）", cc.Class)
		}
		// 固定顺序遍历（replay → live_model → e2e）：map 遍历顺序随机，会让
		// 「先报哪一层的错」不确定——同一份矩阵两次校验可能报出不同的层，
		// 依赖它的测试也随之偶发失败。
		for _, layer := range []struct {
			name string
			cell CoverageCell
		}{{"replay", cc.Replay}, {"live_model", cc.LiveModel}, {"e2e", cc.E2E}} {
			switch layer.cell.Status {
			case CoveragePassed, CoverageFailed:
			case CoverageNotRun, CoverageNotApplicable:
				if strings.TrimSpace(layer.cell.Reason) == "" {
					return fmt.Errorf("类别 %s 层 %s 状态 %s 必须写明原因", cc.Class, layer.name, layer.cell.Status)
				}
			default:
				return fmt.Errorf("类别 %s 层 %s 非法状态: %q", cc.Class, layer.name, layer.cell.Status)
			}
		}
	}
	return nil
}

// JSON 机读产物（缩进、稳定字段序）。
func (m *CoverageMatrix) JSON() ([]byte, error) {
	return json.MarshalIndent(m, "", "  ")
}

// Markdown 人读产物（无时间戳：同一夹具集多次生成逐字节一致，
// 便于 golden 锚定与 diff 对比）。
func (m *CoverageMatrix) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 故障夹具覆盖矩阵（issue #20）\n\n")
	fmt.Fprintf(&b, "- 故障集：%d 条样本 / %d 类机制（每类含正样本，负样本独立统计）\n", m.CorpusSize, m.ClassCount)
	label := "实测模型（llm）"
	desc := "真实模型对同一夹具作答打基线，需 DIAGEVAL_LLM_API_KEY 与脱敏数据"
	switch m.LiveMode {
	case ModeBlind:
		label = "模型盲测（blind）"
		desc = "仅提供匿名观测，隐藏故障名、预设、注入过程及参考答案"
	case ModeLLM:
		label = "带提示模型（llm）"
		desc = "模型可见现象、环境、注入方式和预设"
	default:
		fmt.Fprintf(&b, "- 本文件由测试锚定（TestCoverageDocSnapshot），与内嵌夹具一致；复跑命令：`go run ./cmd/diageval -mode=fake -coverage-out logs/eval-coverage.json -coverage-md docs/eval-coverage.md`\n\n")
	}
	if m.LiveMode != "" {
		fmt.Fprintf(&b, "- 本次实测方式为 %s。回放与端到端列分别统计。\n\n", label)
	}

	b.WriteString("## 分层口径\n\n")
	b.WriteString("| 层 | 含义 |\n| --- | --- |\n")
	b.WriteString("| 回放（fake） | 内嵌管线回放：证据注入渲染 → 结论强制校验 → 评分，确定性，CI 门禁 |\n")
	fmt.Fprintf(&b, "| %s | %s |\n", label, desc)
	b.WriteString("| 端到端（e2e） | 真实环境演练，按发现/定位/采集/分析/规划/审批/执行/验证逐阶段留证 |\n\n")

	b.WriteString("## 逐类覆盖\n\n")
	fmt.Fprintf(&b, "| 类别 | 样本（正/负） | 回放（fake） | %s | 端到端（e2e） |\n", label)
	b.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, cc := range m.Classes {
		fmt.Fprintf(&b, "| %s | %d（%d/%d） | %s | %s | %s |\n",
			markdownText(cc.Class), len(cc.Cases), cc.Positives, cc.Negatives,
			cellText(cc.Replay), cellText(cc.LiveModel), cellText(cc.E2E))
	}

	b.WriteString("\n## 汇总\n\n")
	fmt.Fprintf(&b, "- 回放（fake）已跑且全绿：%d/%d 类\n", m.ReplayClassesPassed, m.ClassCount)
	fmt.Fprintf(&b, "- %s已跑且全绿：%d/%d 类\n", label, m.LiveClassesPassed, m.ClassCount)
	fmt.Fprintf(&b, "- 端到端（e2e）已走通：%d/%d 类\n\n", m.E2EClassesPassed, m.ClassCount)
	b.WriteString("> 未跑的层明确标注 not_run 与原因；离线回放分数不折算成实测/端到端成功率（#20 验收）。\n")
	return b.String()
}

// cellText 格子的单行文本形态。
func cellText(c CoverageCell) string {
	switch c.Status {
	case CoveragePassed:
		return "passed（已跑，全绿）"
	case CoverageFailed:
		return "failed（已跑，未全绿：" + markdownText(c.Reason) + "）"
	case CoverageNotApplicable:
		return "not_applicable（不适用：" + markdownText(c.Reason) + "）"
	default:
		return "not_run（未跑：" + markdownText(c.Reason) + "）"
	}
}
