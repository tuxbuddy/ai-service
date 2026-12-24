package eval

// report.go 评测产物：JSON（机读，CI/留档）+ Markdown（人读，报告留档）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// CaseResult 单用例评测结果（报告行）。
type CaseResult struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// RootCauseHit 根因命中（exact/别名/互含，待复核不计入，#19）。
	RootCauseHit bool `json:"root_cause_hit"`
	// RootCauseStatus 判定三态：hit / miss / review（review=信息不足待复核，
	// 不计入命中；#19 验收 2）。序列化为字符串便于人读。
	RootCauseStatus string `json:"root_cause_status"`
	// RootCauseVerdictReason 判定依据（#19 验收 3：逐用例可解释）。
	RootCauseVerdictReason string `json:"root_cause_verdict_reason,omitempty"`
	// RootCauseSimilarity 字符 bigram Dice 相似度（0~1，部分得分参考）。
	RootCauseSimilarity float64 `json:"root_cause_similarity"`
	// Evidence 证据覆盖评分。
	Evidence EvidenceScore `json:"evidence"`
	// ConclusionValid 结论通过 evidence_id 强制校验（#8 口径）。
	ConclusionValid bool `json:"conclusion_valid"`
	// CitesEvidence 结论引用了 ≥1 evidence_id（可追溯率分子口径）。
	CitesEvidence bool `json:"cites_evidence"`
	// InvalidReason 结论不合格原因。
	InvalidReason string `json:"invalid_reason,omitempty"`
	// ActualRootCause / ActualEvidenceIDs 实际产出（报告对比用）。
	ActualRootCause   string   `json:"actual_root_cause"`
	ActualEvidenceIDs []string `json:"actual_evidence_ids,omitempty"`
	// Pass 综合通过（命中 ∧ 合格 ∧ 证据召回达标 ∧ 无运行错误）。
	Pass bool `json:"pass"`
	// FailReasons 不通过原因（逐条，报告直接展示）。
	FailReasons []string `json:"fail_reasons,omitempty"`
	// Err 运行级错误（llm 调用失败/未配置等；非评分问题）。
	Err string `json:"error,omitempty"`
}

// Report 一次评测的完整产物。
type Report struct {
	GeneratedAt time.Time `json:"generated_at"`
	Mode        string    `json:"mode"`
	CorpusSize  int       `json:"corpus_size"`
	Passed      int       `json:"passed"`
	PassRate    float64   `json:"pass_rate"`
	// RootCauseHits / RootCauseHitRate 根因命中数与命中率（#9 核心指标；
	// 待复核不计入命中，#19）。
	RootCauseHits    int     `json:"root_cause_hits"`
	RootCauseHitRate float64 `json:"root_cause_hit_rate"`
	// RootCauseReviews 待复核用例数（候选仅以存疑/列举措辞出现；#19）。
	RootCauseReviews int `json:"root_cause_reviews"`
	// RootCauseHitRuleVersion 根因命中评分规则版本（#19 验收 3：
	// 分数口径可追溯，规则升级时新旧报告可对比）。
	RootCauseHitRuleVersion string `json:"root_cause_hit_rule_version"`
	// Mean* 平均相似度 / 证据覆盖。
	MeanRootCauseSimilarity float64 `json:"mean_root_cause_similarity"`
	MeanEvidenceRecall      float64 `json:"mean_evidence_recall"`
	MeanEvidencePrecision   float64 `json:"mean_evidence_precision"`
	// TraceabilityRate 可追溯率：合格且引用 evidence_id 的结论占比（#8 门槛 100% 同口径）。
	TraceabilityRate float64 `json:"traceability_rate"`
	// InvalidConclusions 不合格结论数（拒收/缺 conclusion 都计入）。
	InvalidConclusions int          `json:"invalid_conclusions"`
	Cases              []CaseResult `json:"cases"`
}

// buildReport 汇总逐用例结果（单源：Run 收尾统一走这里）。
func buildReport(mode string, at time.Time, results []CaseResult) *Report {
	r := &Report{
		GeneratedAt: at.UTC(),
		Mode:        mode,
		CorpusSize:  len(results),
		Cases:       results,
	}
	if len(results) == 0 {
		return r
	}
	var simSum, recSum, precSum float64
	traced := 0
	for _, c := range results {
		if c.Pass {
			r.Passed++
		}
		if c.RootCauseHit {
			r.RootCauseHits++
		}
		if c.RootCauseStatus == "review" {
			r.RootCauseReviews++
		}
		if !c.ConclusionValid {
			r.InvalidConclusions++
		}
		if c.ConclusionValid && c.CitesEvidence {
			traced++
		}
		simSum += c.RootCauseSimilarity
		recSum += c.Evidence.Recall
		precSum += c.Evidence.Precision
	}
	n := float64(len(results))
	r.PassRate = float64(r.Passed) / n
	r.RootCauseHitRate = float64(r.RootCauseHits) / n
	r.RootCauseHitRuleVersion = RootCauseHitRuleVersion
	r.MeanRootCauseSimilarity = simSum / n
	r.MeanEvidenceRecall = recSum / n
	r.MeanEvidencePrecision = precSum / n
	r.TraceabilityRate = float64(traced) / n
	return r
}

// JSON 产物（缩进、稳定字段序——同一集多次评测可 diff 对比）。
func (r *Report) JSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// Markdown 产物（报告留档的人读形态）。
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 诊断故障集评测报告\n\n")
	fmt.Fprintf(&b, "- 生成时间: %s\n", r.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- 模式: %s（%s）\n", r.Mode, modeNote(r.Mode))
	fmt.Fprintf(&b, "- 故障集: %d 条\n\n", r.CorpusSize)

	b.WriteString("## 汇总\n\n")
	fmt.Fprintf(&b, "| 指标 | 值 |\n| --- | --- |\n")
	fmt.Fprintf(&b, "| 通过率 | %d/%d (%.0f%%) |\n", r.Passed, r.CorpusSize, r.PassRate*100)
	fmt.Fprintf(&b, "| 根因命中率 | %d/%d (%.0f%%)（规则 %s，待复核 %d 条不计入命中） |\n", r.RootCauseHits, r.CorpusSize, r.RootCauseHitRate*100, r.RootCauseHitRuleVersion, r.RootCauseReviews)
	fmt.Fprintf(&b, "| 平均根因相似度 | %.3f |\n", r.MeanRootCauseSimilarity)
	fmt.Fprintf(&b, "| 平均证据召回 | %.3f |\n", r.MeanEvidenceRecall)
	fmt.Fprintf(&b, "| 平均证据精确率 | %.3f |\n", r.MeanEvidencePrecision)
	fmt.Fprintf(&b, "| 可追溯率（合格且引用 evidence_id） | %.0f%% |\n", r.TraceabilityRate*100)
	fmt.Fprintf(&b, "| 不合格结论数 | %d |\n", r.InvalidConclusions)

	b.WriteString("\n## 逐用例\n\n")
	b.WriteString("| ID | 根因命中 | 判定依据 | 相似度 | 证据召回 | 结论合格 | 通过 | 失败原因 |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range r.Cases {
		hit := c.RootCauseStatus
		if hit == "" {
			hit = mark(c.RootCauseHit)
		}
		valid := mark(c.ConclusionValid)
		pass := mark(c.Pass)
		reason := strings.Join(c.FailReasons, "；")
		if c.Err != "" {
			reason = "运行错误: " + c.Err
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %.2f | %.2f | %s | %s | %s |\n",
			c.ID, hit, c.RootCauseVerdictReason, c.RootCauseSimilarity, c.Evidence.Recall, valid, pass, reason)
	}
	return b.String()
}

func modeNote(mode string) string {
	if mode == ModeFake {
		return "脚本化结论，测管线与评分，确定性可复跑"
	}
	return "真实模型，手动基线采集"
}

func mark(ok bool) string {
	if ok {
		return "✅"
	}
	return "❌"
}
