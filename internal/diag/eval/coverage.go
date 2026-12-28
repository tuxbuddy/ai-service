package eval

// A matrix separates replay, model inference, observed faults and complete drills.
// An omitted layer stays not_run regardless of the other three results.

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

const (
	NotRunReasonLive  = "本次没有模型评测报告"
	NotRunReasonFault = "本次没有真实故障记录"
	NotRunReasonE2E   = "本次没有完整流程演练记录"
)

// CoverageCell 覆盖矩阵的一个格子（某类 × 某层）。
type CoverageCell struct {
	// Status passed / failed / not_run / not_applicable。
	Status string `json:"status"`
	// Reason failed/not_run/not_applicable 时的说明（not_run 与
	// not_applicable 必填，Validate 强制）。
	Reason string `json:"reason,omitempty"`
}

// ClassCoverage 单类故障的四层覆盖。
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
	RealFault CoverageCell `json:"real_fault"`
	// E2E 端到端演练（真实环境，逐阶段留证）。
	E2E CoverageCell `json:"e2e"`
}

// CoverageCount counts individual cases or real exercises separately from
// all-pass classes. An empty layer has no success rate.
type CoverageCount struct {
	Run    int `json:"run"`
	Passed int `json:"passed"`
}

func (n CoverageCount) text() string {
	if n.Run == 0 {
		return "未执行"
	}
	return fmt.Sprintf("%d/%d", n.Passed, n.Run)
}

func caseCount(r *Report) CoverageCount {
	if r == nil {
		return CoverageCount{}
	}
	seen := map[string]bool{}
	for _, c := range r.Cases {
		_, dup := seen[c.ID]
		seen[c.ID] = !dup && c.Pass && c.Err == ""
	}
	out := CoverageCount{Run: len(seen)}
	for _, v := range seen {
		if v {
			out.Passed++
		}
	}
	return out
}

func drillCount(runs []DrillResult, layer string) CoverageCount {
	var count CoverageCount
	for _, run := range runs {
		if run.Layer != layer {
			continue
		}
		count.Run++
		if run.Status == CoveragePassed {
			count.Passed++
		}
	}
	return count
}

// CoverageMatrix 完整覆盖矩阵。
type CoverageMatrix struct {
	Counts                 map[string]CoverageCount `json:"counts"`
	LiveMode               string                   `json:"live_mode,omitempty"`
	GeneratedAt            time.Time                `json:"generated_at"`
	CorpusSize             int                      `json:"corpus_size"`
	ClassCount             int                      `json:"class_count"`
	Classes                []ClassCoverage          `json:"classes"`
	Drills                 []DrillResult            `json:"drills,omitempty"`
	RealFaultClassesPassed int                      `json:"real_fault_classes_passed"`
	// *ClassesPassed 已跑且全绿的类数（口径：该层格子 = passed）。
	ReplayClassesPassed int `json:"replay_classes_passed"`
	LiveClassesPassed   int `json:"live_model_classes_passed"`
	E2EClassesPassed    int `json:"e2e_classes_passed"`
}

// BuildCoverage only uses the explicitly provided reports and checked drill results.
func BuildCoverage(cases []FaultCase, replay, live *Report, drills *DrillSet) *CoverageMatrix {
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
	if drills != nil {
		m.Drills = append(m.Drills, drills.runs...)
	}
	m.Counts = map[string]CoverageCount{"replay": caseCount(replay), "live_model": caseCount(live), RealFaultLayer: drillCount(m.Drills, RealFaultLayer), E2ELayer: drillCount(m.Drills, E2ELayer)}
	if live != nil {
		m.LiveMode = live.Mode
	}
	for _, class := range classes {
		ids := byClass[class]
		sort.Strings(ids)
		cc := ClassCoverage{
			Class:     class,
			Cases:     ids,
			Positives: positive[class],
			Negatives: negative[class],
			Replay:    cellFromReport(replay, ids, "回放"),
			LiveModel: cellFromReport(live, ids, "实测模型"),
			RealFault: drillCell(m.Drills, class, RealFaultLayer),
			E2E:       drillCell(m.Drills, class, E2ELayer),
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
		if cc.RealFault.Status == CoveragePassed {
			m.RealFaultClassesPassed++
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
	classes := map[string]bool{}
	ids := map[string]bool{}
	passed := map[string]int{}
	for i := range m.Classes {
		cc := &m.Classes[i]
		if cc.Class == "" || classes[cc.Class] {
			return fmt.Errorf("空或重复类别 %q", cc.Class)
		}
		classes[cc.Class] = true
		for _, id := range cc.Cases {
			if id == "" || ids[id] {
				return fmt.Errorf("空或重复样本 %q", id)
			}
			ids[id] = true
		}
		if (cc.LiveModel.Status == CoveragePassed || cc.LiveModel.Status == CoverageFailed) && m.LiveMode == "" {
			return fmt.Errorf("类别 %s 的 live_model 缺少测评模式", cc.Class)
		}
		if len(cc.Cases) != cc.Positives+cc.Negatives {
			return fmt.Errorf("类别 %s: 用例数 %d ≠ 正 %d + 负 %d", cc.Class, len(cc.Cases), cc.Positives, cc.Negatives)
		}
		if cc.Positives == 0 {
			return fmt.Errorf("类别 %s 缺正样本（每类至少 1 个正向真相源）", cc.Class)
		}
		// 固定顺序遍历（replay → live_model → real_fault → e2e）：map 遍历顺序随机，会让
		// 「先报哪一层的错」不确定——同一份矩阵两次校验可能报出不同的层，
		// 依赖它的测试也随之偶发失败。
		for _, layer := range []struct {
			name string
			cell CoverageCell
		}{{"replay", cc.Replay}, {"live_model", cc.LiveModel}, {RealFaultLayer, cc.RealFault}, {E2ELayer, cc.E2E}} {
			switch layer.cell.Status {
			case CoveragePassed, CoverageFailed:
				if layer.cell.Status == CoveragePassed {
					passed[layer.name]++
				}
			case CoverageNotRun, CoverageNotApplicable:
				if strings.TrimSpace(layer.cell.Reason) == "" {
					return fmt.Errorf("类别 %s 层 %s 状态 %s 必须写明原因", cc.Class, layer.name, layer.cell.Status)
				}
			default:
				return fmt.Errorf("类别 %s 层 %s 非法状态: %q", cc.Class, layer.name, layer.cell.Status)
			}
		}
		for _, observed := range []struct {
			name string
			cell CoverageCell
		}{{RealFaultLayer, cc.RealFault}, {E2ELayer, cc.E2E}} {
			expected := drillCell(m.Drills, cc.Class, observed.name)
			if expected.Status == CoverageNotRun && (observed.cell.Status == CoverageNotRun || observed.cell.Status == CoverageNotApplicable) {
				continue
			}
			if expected != observed.cell {
				return fmt.Errorf("类别 %s 的演练结果与明细不一致", cc.Class)
			}
		}
	}
	runIDs, hashes := map[string]bool{}, map[string]bool{}
	for _, run := range m.Drills {
		if !classes[run.Class] || !drillID.MatchString(run.ID) || runIDs[run.ID] || hashes[run.SHA256] || run.SHA256 == "" || len(drillPhases[run.Layer]) == 0 || (run.Status != CoveragePassed && run.Status != CoverageFailed) {
			return fmt.Errorf("无效或重复的演练 %q", run.ID)
		}
		runIDs[run.ID], hashes[run.SHA256] = true, true
	}
	if len(m.Counts) != 4 {
		return fmt.Errorf("四层记录计数不完整")
	}
	for _, layer := range []string{"replay", "live_model", RealFaultLayer, E2ELayer} {
		count, found := m.Counts[layer]
		if !found || count.Passed < 0 || count.Run < count.Passed || count.Passed < passed[layer] {
			return fmt.Errorf("层 %s 记录计数不合法", layer)
		}
		if layer == RealFaultLayer || layer == E2ELayer {
			if count != drillCount(m.Drills, layer) {
				return fmt.Errorf("层 %s 演练计数与记录不一致", layer)
			}
		} else if count.Run > m.CorpusSize || layer == "live_model" && count.Run > 0 && m.LiveMode == "" {
			return fmt.Errorf("层 %s 样本计数超出范围", layer)
		}
	}
	if len(ids) != m.CorpusSize || m.ReplayClassesPassed != passed["replay"] || m.LiveClassesPassed != passed["live_model"] || m.RealFaultClassesPassed != passed[RealFaultLayer] || m.E2EClassesPassed != passed[E2ELayer] {
		return fmt.Errorf("覆盖计数与明细不一致")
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
	fmt.Fprintf(&b, "# 诊断覆盖矩阵\n\n本次共 %d 条样本，覆盖 %d 类机制。只有同类内的全部记录通过，该类才计入通过数。\n\n", m.CorpusSize, m.ClassCount)
	label := "实测模型（llm）"
	desc := "本次未提供模型结果"
	switch m.LiveMode {
	case ModeBlind:
		label = "模型盲测（blind）"
		desc = "模型只看到匿名观测，未提供故障名、注入方式和参考答案"
	case ModeLLM:
		label = "带提示模型（llm）"
		desc = "模型能看到现象、环境、注入方式和预设"
	}
	fmt.Fprintln(&b, "| 评测层 | 依据 | 通过记录 / 已执行 | 通过类别 / 全部 |")
	fmt.Fprintln(&b, "| --- | --- | --- | --- |")
	row := func(key, title, source string, passed int) {
		count := m.Counts[key]
		classes := "未执行"
		if count.Run > 0 {
			classes = fmt.Sprintf("%d/%d", passed, m.ClassCount)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", title, source, count.text(), classes)
	}
	row("replay", "回放（fake）", "按夹具检查渲染、引用和判分", m.ReplayClassesPassed)
	row("live_model", label, desc, m.LiveClassesPassed)
	row(RealFaultLayer, "真实故障", "实际目标、负载、原始观测和前后窗口", m.RealFaultClassesPassed)
	row(E2ELayer, "端到端（e2e）", "发现、定位、采集、分析、规划、审批、执行、验证的逐阶段记录", m.E2EClassesPassed)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 逐类覆盖")
	fmt.Fprintf(&b, "\n| 类别 | 样本（正/负） | 回放 | %s | 真实故障 | 端到端 |\n", label)
	fmt.Fprintln(&b, "| --- | --- | --- | --- | --- | --- |")
	for _, cc := range m.Classes {
		fmt.Fprintf(&b, "| %s | %d（%d/%d） | %s | %s | %s | %s |\n",
			markdownText(cc.Class), len(cc.Cases), cc.Positives, cc.Negatives, cellText(cc.Replay), cellText(cc.LiveModel), cellText(cc.RealFault), cellText(cc.E2E))
	}
	if len(m.Drills) > 0 {
		fmt.Fprintln(&b, "\n## 演练明细")
		fmt.Fprintln(&b, "\n| 编号 | 机制 | 评测层 | 结果 | 产物 SHA-256 |")
		fmt.Fprintln(&b, "| --- | --- | --- | --- | --- |")
		for _, r := range m.Drills {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", r.ID, markdownText(r.Class), r.Layer, r.Status, r.SHA256)
		}
		fmt.Fprintln(&b, "\n演练结果取自产物。工具核对文件摘要和阶段字段，因果判断仍需人工复核。")
	}
	fmt.Fprintln(&b, "\n未跑的项目保留 not_run 和原因。四层分别统计。")
	return b.String()
}

// cellText 格子的单行文本形态。
func cellText(c CoverageCell) string {
	switch c.Status {
	case CoveragePassed:
		return "passed"
	case CoverageFailed:
		return "failed（" + markdownText(c.Reason) + "）"
	case CoverageNotApplicable:
		return "not_applicable（" + markdownText(c.Reason) + "）"
	default:
		return "not_run（" + markdownText(c.Reason) + "）"
	}
}
