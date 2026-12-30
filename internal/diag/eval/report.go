package eval

// report.go 评测产物：JSON（机读，CI/留档）+ Markdown（人读，报告留档）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// 判定结果分类（#20：正向命中/漏报 + 负样本误报/合理拒答/合理存疑分列）。
const (
	OutcomeTruePositive        = "true_positive"        // 正向：命中期望根因
	OutcomeFalseNegative       = "false_negative"       // 正向：未命中（漏报）
	OutcomeFalsePositive       = "false_positive"       // 负样本：命中了不该命中的答案（误报）
	OutcomeReasonableRefusal   = "reasonable_refusal"   // 负样本（refuse）：干净拒答
	OutcomeReasonableUncertain = "reasonable_uncertain" // 负样本（uncertain）：存疑待复核
	OutcomeMismatch            = "mismatch"             // 正向观测冲突，或负样本未达拒答/存疑口径且非误报
	OutcomeError               = "error"                // 运行级错误（调用失败/解析失败等）
)

// CaseResult 单用例评测结果（报告行）。
type CaseResult struct {
	DurationMS           int64  `json:"duration_ms,omitempty"`
	AnswerStatus         string `json:"answer_status,omitempty"`
	IncorrectAttribution bool   `json:"incorrect_attribution"`
	ReferenceSupported   bool   `json:"reference_supported"`
	ID                   string `json:"id"`
	Title                string `json:"title"`
	// RootCauseHit 根因命中（exact/别名/互含，待复核不计入，#19）。
	// 负样本命中即误报（false_positive），不计入正向命中数。
	RootCauseHit bool `json:"root_cause_hit"`
	// RootCauseStatus 判定三态：hit / miss / review（review=信息不足待复核，
	// 不计入命中；#19 验收 2）。序列化为字符串便于人读。
	RootCauseStatus string `json:"root_cause_status"`
	// RootCauseVerdictReason 判定依据（#19 验收 3：逐用例可解释）。
	RootCauseVerdictReason string `json:"root_cause_verdict_reason,omitempty"`
	// ExpectedVerdict 期望判定（#20）：root_cause/uncertain/refuse，
	// 空串 = root_cause（旧夹具/旧报告向后兼容）。
	ExpectedVerdict string `json:"expected_verdict,omitempty"`
	// VerdictOutcome 判定结果分类（#20）：true_positive/false_negative/
	// false_positive/reasonable_refusal/reasonable_uncertain/mismatch/error。
	VerdictOutcome string `json:"verdict_outcome,omitempty"`
	// FalsePositive 负样本误报标记（#20：独立统计误报）。
	FalsePositive bool `json:"false_positive,omitempty"`
	// RootCauseSimilarity 字符 bigram Dice 相似度（0~1，部分得分参考）。
	RootCauseSimilarity float64 `json:"root_cause_similarity"`
	// Evidence 证据覆盖评分。
	Evidence EvidenceScore `json:"evidence"`
	// ConclusionValid 结论通过 evidence_id 强制校验（#8 口径）。
	ConclusionValid bool `json:"conclusion_valid"`
	// CitesEvidence 结论引用了 ≥1 evidence_id（可追溯率分子口径）。
	CitesEvidence bool `json:"cites_evidence"`
	// InvalidReason 结论不合格原因。
	InvalidReason       string `json:"invalid_reason,omitempty"`
	ObservationConflict string `json:"observation_conflict,omitempty"`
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
	ObservationConflicts     int       `json:"observation_conflicts"`
	ObservationRuleVersion   string    `json:"observation_rule_version"`
	PromptVersion            string    `json:"prompt_version,omitempty"`
	Model                    string    `json:"model,omitempty"`
	ExecutionErrors          int       `json:"execution_errors"`
	IncorrectAttributions    int       `json:"incorrect_attributions"`
	UnsupportedVerifications int       `json:"unsupported_verifications"`
	ReferenceSupported       int       `json:"reference_supported"`
	GeneratedAt              time.Time `json:"generated_at"`
	Mode                     string    `json:"mode"`
	CorpusSize               int       `json:"corpus_size"`
	Passed                   int       `json:"passed"`
	PassRate                 float64   `json:"pass_rate"`
	// PositiveCases / NegativeCases 正/负样本数（#20；负样本 =
	// expected_verdict 为 uncertain/refuse 的用例）。
	PositiveCases int `json:"positive_cases"`
	NegativeCases int `json:"negative_cases"`
	// RootCauseHits / RootCauseHitRate 根因命中数与命中率（#9 核心指标；
	// 待复核不计入命中，#19）。#20 起分母只取正样本——负样本不该判命中，
	// 命中即误报（FalsePositives），不应稀释正向命中率。
	RootCauseHits    int     `json:"root_cause_hits"`
	RootCauseHitRate float64 `json:"root_cause_hit_rate"`
	// RootCauseReviews 待复核用例数（候选仅以存疑/列举措辞出现；#19）。
	// 只统计正向用例：负样本（#20）存疑是期望行为，单独计数。
	RootCauseReviews int `json:"root_cause_reviews"`
	// 负样本独立统计（#20 验收：独立统计误报和合理拒答）。
	FalsePositives      int     `json:"false_positives"`
	FalsePositiveRate   float64 `json:"false_positive_rate"`
	ReasonableRefusals  int     `json:"reasonable_refusals"`
	ReasonableUncertain int     `json:"reasonable_uncertain"`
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
		ObservationRuleVersion: model.ObservationRuleVersion,
		GeneratedAt:            at.UTC(),
		Mode:                   mode,
		CorpusSize:             len(results),
		Cases:                  results,
	}
	if len(results) == 0 {
		return r
	}
	var simSum, recSum, precSum float64
	traced := 0
	for _, c := range results {
		if c.Err != "" {
			r.ExecutionErrors++
		}
		if c.IncorrectAttribution {
			r.IncorrectAttributions++
		}
		if c.AnswerStatus == model.ConclusionStatusVerified {
			r.UnsupportedVerifications++
		}
		if c.ObservationConflict != "" {
			r.ObservationConflicts++
		}
		if c.ReferenceSupported {
			r.ReferenceSupported++
		}
		neg := isNegativeVerdict(c.ExpectedVerdict)
		if neg {
			r.NegativeCases++
		} else {
			r.PositiveCases++
		}
		if c.Pass {
			r.Passed++
		}
		if c.RootCauseHit {
			if neg {
				r.FalsePositives++ // 负样本命中 = 误报（#20），不计入正向命中
			} else {
				r.RootCauseHits++
			}
		}
		if !neg && c.RootCauseStatus == "review" {
			r.RootCauseReviews++
		}
		if neg && c.VerdictOutcome == OutcomeReasonableRefusal {
			r.ReasonableRefusals++
		}
		if neg && c.VerdictOutcome == OutcomeReasonableUncertain {
			r.ReasonableUncertain++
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
	if r.PositiveCases > 0 {
		r.RootCauseHitRate = float64(r.RootCauseHits) / float64(r.PositiveCases)
	}
	if r.NegativeCases > 0 {
		r.FalsePositiveRate = float64(r.FalsePositives) / float64(r.NegativeCases)
	}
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
	if r.Model != "" {
		fmt.Fprintf(&b, "- 模型 %s\n", markdownText(r.Model))
	}
	if r.ObservationRuleVersion != "" {
		fmt.Fprintf(&b, "- 观测校验规则 %s\n", markdownText(r.ObservationRuleVersion))
	}
	if r.PromptVersion != "" {
		fmt.Fprintf(&b, "- 提示版本 %s\n", markdownText(r.PromptVersion))
	}
	fmt.Fprintf(&b, "- 故障集: %d 条\n\n", r.CorpusSize)

	b.WriteString("## 汇总\n\n")
	fmt.Fprintf(&b, "| 指标 | 值 |\n| --- | --- |\n")
	fmt.Fprintf(&b, "| 通过率 | %d/%d (%.0f%%)（含负样本，负样本按拒答/存疑口径判定） |\n", r.Passed, r.CorpusSize, r.PassRate*100)
	fmt.Fprintf(&b, "| 根因命中率 | %d/%d (%.0f%%)（正样本分母；规则 %s，待复核 %d 条不计入命中） |\n", r.RootCauseHits, r.PositiveCases, r.RootCauseHitRate*100, r.RootCauseHitRuleVersion, r.RootCauseReviews)
	if r.NegativeCases > 0 {
		fmt.Fprintf(&b, "| 负样本 | %d 条：误报 %d（误报率 %.0f%%）、合理拒答 %d、合理存疑 %d |\n",
			r.NegativeCases, r.FalsePositives, r.FalsePositiveRate*100, r.ReasonableRefusals, r.ReasonableUncertain)
	}
	fmt.Fprintf(&b, "| 错误归因 | %d |\n| 正向根因命中且引用有效关键证据 | %d/%d |\n| 执行错误 | %d |\n", r.IncorrectAttributions, r.ReferenceSupported, r.PositiveCases, r.ExecutionErrors)
	fmt.Fprintf(&b, "| 观测冲突 | %d |\n", r.ObservationConflicts)
	fmt.Fprintf(&b, "| 未经独立复核却声称已验证 | %d |\n", r.UnsupportedVerifications)
	fmt.Fprintf(&b, "| 平均根因相似度 | %.3f |\n", r.MeanRootCauseSimilarity)
	fmt.Fprintf(&b, "| 平均证据召回 | %.3f |\n", r.MeanEvidenceRecall)
	fmt.Fprintf(&b, "| 平均证据精确率 | %.3f |\n", r.MeanEvidencePrecision)
	fmt.Fprintf(&b, "| 可追溯率（合格且引用 evidence_id） | %.0f%% |\n", r.TraceabilityRate*100)
	fmt.Fprintf(&b, "| 不合格结论数 | %d |\n", r.InvalidConclusions)

	b.WriteString("\n根因命中率按文字匹配计算。出现可核对的观测冲突时保留原始命中记录，整题不通过，相关引用不计入支持结论的证据。\n\n## 逐用例\n\n")
	b.WriteString("| ID | 期望 | 根因判定 | 结果 | 判定依据 | 相似度 | 证据召回 | 结论合格 | 通过 | 失败原因 |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range r.Cases {
		verdict := c.ExpectedVerdict
		if verdict == "" {
			verdict = VerdictRootCause
		}
		outcome := c.VerdictOutcome
		if outcome == "" {
			if c.RootCauseHit {
				outcome = OutcomeTruePositive
			} else {
				outcome = OutcomeFalseNegative
			}
		}
		status := c.RootCauseStatus
		if status == "" {
			status = mark(c.RootCauseHit)
		}
		valid := mark(c.ConclusionValid)
		pass := mark(c.Pass)
		reason := strings.Join(c.FailReasons, "；")
		if c.Err != "" {
			reason = "运行错误: " + c.Err
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %.2f | %.2f | %s | %s | %s |\n",
			markdownText(c.ID), verdict, status, outcome, markdownText(c.RootCauseVerdictReason),
			c.RootCauseSimilarity, c.Evidence.Recall, valid, pass, markdownText(reason))
	}
	return b.String()
}

// Keep untrusted model strings in a single table cell.
func markdownText(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "|", "&#124;", "<", "&lt;", ">", "&gt;", "[", "&#91;", "]", "&#93;").Replace(s)
}

func modeNote(mode string) string {
	if mode == ModeFake {
		return "脚本化结论，测管线与评分，确定性可复跑"
	}
	if mode == ModeBlind {
		return "真实模型盲测，仅输入观测值和匿名资源编号"
	}
	return "真实模型有提示基线，包含注入方式和预设信息"
}

func mark(ok bool) string {
	if ok {
		return "✅"
	}
	return "❌"
}
