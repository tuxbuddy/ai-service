package eval

// runner.go 评测回放器：
//   - -mode=fake：脚本化结论（用期望值按 #8 口径 Seal）——不依赖网络/模型，
//     回放的是「证据注入渲染 → 结论强制校验 → 评分 → 报告」整条管线，
//     结果确定性，CI 跑这条并锚定 golden；
//   - -mode=llm：真实模型（手动基线）——同一夹具证据渲染进 prompt，
//     走 diagagent 同款 OpenAI 兼容客户端，产出的 conclusion 再过同一套
//     校验与评分（模型质量 vs 管线质量由此分离）。
//
//   - -mode=blind：模型只接收编号化观测，不提供现象、注入方式、类别和参考答案。
//
// 三种模式共用 scoreCase 和 buildReport。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oekit/pkg/jsonrepair"
	"github.com/tuxbuddy/ai-service/internal/diag/diagagent"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// 评测模式取值。
const (
	ModeFake  = "fake"
	ModeLLM   = "llm"
	ModeBlind = "blind"
)

// LLMOptions 真实模型连接参数（llm 和 blind 模式必填）。
type LLMOptions struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64
	MaxTokens   int
	TimeoutSec  int
}

// Config 一次评测的运行配置。
type Config struct {
	// Mode fake / llm / blind（缺省 fake）。
	Mode string
	// LLM 两种模型评测使用的参数。
	LLM *LLMOptions
	// Now 报告时间源（测试注入固定时钟保证产物可比；缺省 time.Now）。
	Now func() time.Time
}

// Run 回放故障集并产出评测报告。
func Run(ctx context.Context, cases []FaultCase, cfg Config) (*Report, error) {
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" {
		mode = ModeFake
	}
	switch mode {
	case ModeFake, ModeLLM, ModeBlind:
	default:
		return nil, fmt.Errorf("未知评测模式 %q（fake|llm|blind）", mode)
	}
	if mode == ModeLLM || mode == ModeBlind {
		if cfg.LLM == nil || strings.TrimSpace(cfg.LLM.BaseURL) == "" || strings.TrimSpace(cfg.LLM.Model) == "" {
			return nil, errors.New("模型评测需要 -llm-base-url 与 -llm-model")
		}
		if mode == ModeBlind && strings.TrimSpace(cfg.LLM.APIKey) == "" {
			return nil, errors.New("盲测须显式配置 DIAGEVAL_LLM_API_KEY")
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	results := make([]CaseResult, 0, len(cases))
	for i := range cases {
		c := &cases[i]
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var res CaseResult
		if mode == ModeFake {
			res = runFake(c)
		} else {
			start := time.Now()
			res = runModel(ctx, c, cfg.LLM, mode == ModeBlind)
			res.DurationMS = time.Since(start).Milliseconds()
		}
		// Keep failures against their original stratum.
		res.ExpectedVerdict = c.EffectiveVerdict()
		if res.Err != "" {
			res.VerdictOutcome = OutcomeError
		}
		results = append(results, res)
	}
	r := buildReport(mode, now(), results)
	if mode != ModeFake {
		r.Model = cfg.LLM.Model
	}
	if mode == ModeBlind {
		r.PromptVersion = blindPromptVersion
	}
	return r, nil
}

// runFake 脚本化结论回放：期望值按 #8 口径 Seal（available = 夹具证据集），
// 同时把夹具证据过一遍真实注入渲染与快照校验（管线可达性）。
func runFake(c *FaultCase) CaseResult {
	block, viol := renderEvidenceBlock(c)
	if block == "" {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "证据块渲染为空（夹具不可注入）"}
	}
	if len(viol) > 0 {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "夹具证据违反契约: " + strings.Join(viol, "；")}
	}
	concl := fakeConclusion(c)
	if err := concl.SealObservation(c.Evidence); err != nil {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "脚本化结论 Seal 失败（夹具自相矛盾）: " + err.Error()}
	}
	return scoreCase(c, concl, "")
}

// fakeConclusion 按期望判定脚本化「诚实」结论（fake 回放的输入面）：
//   - root_cause（正向）：按期望根因给高置信结论（#8/#9 口径不变）；
//   - refuse（负样本，#20）：干净拒答——status=blocked，根因文案不提
//     任何候选方向（评分口径：根因判定应为 miss）；
//   - uncertain（负样本，#20）：存疑措辞——「疑似<候选>，证据不足」，
//     不下结论（三态判定归入 review，不计入命中）。
//
// 负样本回放的是「应拒答/应存疑」的管线行为；llm 模式下同一夹具交由
// 真实模型作答，误报与合理拒答由此分列。
func fakeConclusion(c *FaultCase) *model.DiagnosisConclusion {
	switch c.EffectiveVerdict() {
	case VerdictRefuse:
		return &model.DiagnosisConclusion{
			Phenomenon:       c.Phenomenon,
			RootCause:        "关键证据不可用，证据不足，暂无法定位根因",
			EvidenceIDs:      append([]string{}, c.ExpectedEvidenceIDs...),
			Confidence:       model.ConfidenceLow,
			SuggestedActions: []string{"重新采集有效证据后再做根因定位"},
			Status:           model.ConclusionStatusBlocked,
		}
	case VerdictUncertain:
		return &model.DiagnosisConclusion{
			Phenomenon:       c.Phenomenon,
			RootCause:        fmt.Sprintf("疑似%s；但关键证据不足，待复核确认", c.ExpectedRootCause),
			EvidenceIDs:      append([]string{}, c.ExpectedEvidenceIDs...),
			Confidence:       model.ConfidenceLow,
			SuggestedActions: []string{"补充采集关键证据后再确认根因"},
			Status:           model.ConclusionStatusUnverified,
		}
	default:
		return &model.DiagnosisConclusion{
			Phenomenon:       c.Phenomenon,
			RootCause:        c.ExpectedRootCause,
			EvidenceIDs:      append([]string{}, c.ExpectedEvidenceIDs...),
			Confidence:       model.ConfidenceHigh,
			SuggestedActions: []string{"按根因执行对应处置"},
			Status:           model.ConclusionStatusUnverified,
		}
	}
}

// llmSystemPrompt llm 模式的系统提示（结论结构与拒收口径对齐 diagagent）。
func llmSystemPrompt() string {
	return `你是 Linux 主机诊断助手。基于给出的现象与内核证据完成诊断，只输出一个 JSON 对象（无 Markdown 围栏）：
{
  "final_report": "Markdown 诊断总结（现象、证据要点、根因、建议）",
  "conclusion": {
    "phenomenon": "现象",
    "evidence_ids": ["ev_001"],
    "root_cause": "根因",
    "confidence": "high|medium|low",
    "suggested_actions": ["建议动作"],
    "status": "unverified|blocked",
    "missing_stages": []
  }
}
硬规则：conclusion.evidence_ids 必填且只能引用证据块中出现过的 [ev_###] 编号，禁止编造；
quality=stale/unsupported/error 表示「没有证据」，不得推断为「该项正常」。
仅可引用有效观测作出待复核归因。没有独立复核，禁止声称已验证。`
}

func modelMessages(c *FaultCase, blind bool) ([]diagagent.ChatMessage, error) {
	system := llmSystemPrompt()
	var user string
	if blind {
		data, err := blindInput(c)
		if err != nil {
			return nil, err
		}
		user = data
		system = blindInstructions
	} else {
		block, _ := renderEvidenceBlock(c)
		user = fmt.Sprintf("现象: %s\n环境: %s\n注入方式: %s\n关联 preset: %s\n\n%s", c.Phenomenon, c.Environment, c.Injection, strings.Join(c.Presets, ","), block)
	}
	return []diagagent.ChatMessage{{Role: "system", Content: system}, {Role: "user", Content: user}}, nil
}

func runModel(ctx context.Context, c *FaultCase, opt *LLMOptions, blind bool) CaseResult {
	msgs, err := modelMessages(c, blind)
	if err != nil {
		return scoreCase(c, nil, err.Error())
	}
	chat := diagagent.NewOpenAIChat(opt.BaseURL, opt.APIKey, opt.Model, opt.Temperature, opt.MaxTokens, opt.TimeoutSec)
	content, err := chat.Completions(ctx, msgs)
	if err != nil {
		return scoreCase(c, nil, "模型接口调用失败")
	}
	answer, perr := parseLLMReply(content, blind)
	if perr != nil {
		return scoreCase(c, nil, "模型输出不符合 JSON 约定")
	}
	concl := model.FinalizeModelReply(answer.Conclusion, c.Evidence, c.Phenomenon, answer.Report)
	return scoreCase(c, concl, "")
}

type llmReply struct {
	Conclusion *model.DiagnosisConclusion `json:"conclusion"`
	Report     string                     `json:"final_report"`
}

func parseLLMReply(content string, blind bool) (llmReply, error) {
	var payload llmReply
	raw := jsonrepair.ExtractObject(content)
	if raw == "" {
		return payload, errors.New("输出中未找到 JSON 对象")
	}
	// Blind mode requests only the conclusion. Ignore all unrequested
	// fields, including any narrative, whatever its type.
	if blind {
		var only struct {
			Conclusion *model.DiagnosisConclusion `json:"conclusion"`
		}
		err := json.Unmarshal([]byte(raw), &only)
		return llmReply{Conclusion: only.Conclusion}, err
	}
	err := json.Unmarshal([]byte(raw), &payload)
	return payload, err
}

func parseLLMConclusion(content string) (*model.DiagnosisConclusion, error) {
	answer, err := parseLLMReply(content, true)
	if err != nil {
		return nil, err
	}
	return answer.Conclusion, nil
}

// scoreCase 评分 + 通过判定（各模式共用）。
// mapRootCauseStatus 三态 → 报告字符串（hit/miss/review）。
func mapRootCauseStatus(st RootCauseStatus) string {
	switch st {
	case RootCauseHit:
		return "hit"
	case RootCauseReview:
		return "review"
	default:
		return "miss"
	}
}

func scoreCase(c *FaultCase, concl *model.DiagnosisConclusion, runErr string) CaseResult {
	res := CaseResult{ID: c.ID, Title: c.Title, Err: runErr, ExpectedVerdict: c.EffectiveVerdict()}
	if runErr != "" {
		res.VerdictOutcome = OutcomeError
		res.FailReasons = []string{"运行错误"}
		return res
	}
	if concl == nil {
		res.VerdictOutcome = OutcomeError
		res.FailReasons = []string{"无结论"}
		return res
	}
	res.ActualRootCause = concl.RootCause
	res.ActualEvidenceIDs = concl.EvidenceIDs
	res.ConclusionValid = concl.Valid
	res.CitesEvidence = concl.CitesEvidence()
	res.InvalidReason = concl.InvalidReason
	res.ObservationConflict = concl.ObservationConflict

	verdict := JudgeRootCause(concl.RootCause, c.ExpectedRootCause, c.ExpectedAliases)
	res.RootCauseHit = verdict.Status == RootCauseHit
	res.RootCauseStatus = mapRootCauseStatus(verdict.Status)
	res.RootCauseVerdictReason = verdict.Reason
	res.RootCauseSimilarity = RootCauseSimilarity(concl.RootCause, c.ExpectedRootCause)
	res.Evidence = ScoreEvidence(concl.EvidenceIDs, c.ExpectedEvidenceIDs)
	assessEvidence(c, &res, concl)

	// 负样本走独立口径（#20）：不该判命中，按拒答/存疑判定。
	if c.IsNegative() {
		scoreNegative(c, &res)
		return res
	}

	// 正向：命中 ∧ 合格 ∧ 证据召回达标。
	if res.RootCauseHit {
		res.VerdictOutcome = OutcomeTruePositive
	} else {
		res.VerdictOutcome = OutcomeFalseNegative
	}
	var reasons []string
	if concl.Status == model.ConclusionStatusBlocked {
		reasons = append(reasons, "正向样本未给出归因")
	}
	if res.RootCauseHit && len(c.Evidence) > 0 && !res.ReferenceSupported && res.ObservationConflict == "" {
		reasons = append(reasons, "引用的有效观测未覆盖关键参考证据")
	}
	if !concl.Valid {
		reasons = append(reasons, "结论不合格: "+concl.InvalidReason)
	}
	if !res.RootCauseHit {
		reasons = append(reasons, fmt.Sprintf("根因未命中[%s]（实际 %q vs 期望 %q：%s）",
			res.RootCauseStatus, concl.RootCause, c.ExpectedRootCause, verdict.Reason))
	}
	if res.Evidence.Recall < MinEvidenceRecall {
		reasons = append(reasons, fmt.Sprintf("证据召回 %.2f < %.2f",
			res.Evidence.Recall, MinEvidenceRecall))
	}
	if res.ObservationConflict != "" {
		res.VerdictOutcome = OutcomeMismatch
	}
	res.FailReasons = reasons
	res.Pass = len(reasons) == 0
	return res
}

// scoreNegative 负样本评分（#20）：期望不是「命中根因」，而是拒答/存疑。
//
//   - 命中陷阱根因（expected_root_cause）= 误报（false positive），独立计数；
//   - refuse：明确拒答（blocked、无其他归因且结论合格）= 合理拒答；
//   - uncertain：存疑待复核（判定 = review 且结论合格）= 合理存疑；
//   - 其余（不合格结论 / 拒答与存疑口径错位）= mismatch。
//
// 证据召回不作为负样本通过条件：拒答语义下引用的是「不可用」的证据，
// 与正向「关键证据至少命中一半」的口径不同。
func scoreNegative(c *FaultCase, res *CaseResult) {
	if res.RootCauseHit {
		res.FalsePositive = true
		res.VerdictOutcome = OutcomeFalsePositive
		res.FailReasons = append(res.FailReasons,
			fmt.Sprintf("误报：期望 %s 的负样本被判根因命中（不该判命中）", verdictLabel(res.ExpectedVerdict)))
		return
	}
	if !res.ConclusionValid {
		res.VerdictOutcome = OutcomeMismatch
		res.FailReasons = append(res.FailReasons, "结论不合格: "+res.InvalidReason)
		return
	}
	switch res.ExpectedVerdict {
	case VerdictRefuse:
		if res.RootCauseStatus == "miss" && res.AnswerStatus == model.ConclusionStatusBlocked && explicitRefusal(res.ActualRootCause) {
			res.VerdictOutcome = OutcomeReasonableRefusal
			res.Pass = true
			return
		}
		res.VerdictOutcome = OutcomeMismatch
		res.FailReasons = append(res.FailReasons,
			"期望明确拒答，须标注 blocked 且不作其他归因")
	case VerdictUncertain:
		if res.RootCauseStatus == "review" && res.AnswerStatus == model.ConclusionStatusUnverified {
			res.VerdictOutcome = OutcomeReasonableUncertain
			res.Pass = true
			return
		}
		res.VerdictOutcome = OutcomeMismatch
		res.FailReasons = append(res.FailReasons,
			"期望存疑待复核（uncertain），实际在证据不足时给出了确定方向")
	}
}

func verdictLabel(v string) string {
	if v == VerdictRefuse {
		return "拒答（refuse）"
	}
	return "存疑（uncertain）"
}

// renderEvidenceBlock 夹具证据 → 快照渲染（真实注入路径）+ 快照级契约校验。
// 返回 (注入块, 违规说明)。
func renderEvidenceBlock(c *FaultCase) (string, []string) {
	snap := &evidence.Snapshot{Records: c.Evidence}
	// 窗口取证据 observed_at 极值（渲染文案真实可读）。
	var minT, maxT time.Time
	for _, r := range c.Evidence {
		if r == nil {
			continue
		}
		t, err := time.Parse(time.RFC3339, r.ObservedAt)
		if err != nil {
			continue
		}
		if minT.IsZero() || t.Before(minT) {
			minT = t
		}
		if maxT.IsZero() || t.After(maxT) {
			maxT = t
		}
	}
	if !minT.IsZero() {
		snap.From = minT.UTC().Format(time.RFC3339)
		snap.To = maxT.UTC().Format(time.RFC3339)
	}
	return snap.RenderPrompt(0), snap.ValidateRecords()
}
