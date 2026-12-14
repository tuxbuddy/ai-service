package eval

// runner.go 评测回放器：
//   - -mode=fake：脚本化结论（用期望值按 #8 口径 Seal）——不依赖网络/模型，
//     回放的是「证据注入渲染 → 结论强制校验 → 评分 → 报告」整条管线，
//     结果确定性，CI 跑这条并锚定 golden；
//   - -mode=llm：真实模型（手动基线）——同一夹具证据渲染进 prompt，
//     走 diagagent 同款 OpenAI 兼容客户端，产出的 conclusion 再过同一套
//     校验与评分（模型质量 vs 管线质量由此分离）。
//
// 两模式共用 scoreCase / buildReport：评分与产物口径只有一份。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/diagagent"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// 评测模式取值。
const (
	ModeFake = "fake"
	ModeLLM  = "llm"
)

// LLMOptions 真实模型连接参数（llm 模式必填；fake 模式忽略）。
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
	// Mode fake / llm（缺省 fake）。
	Mode string
	// LLM llm 模式的模型参数。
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
	case ModeFake, ModeLLM:
	default:
		return nil, fmt.Errorf("未知评测模式 %q（fake|llm）", mode)
	}
	if mode == ModeLLM {
		if cfg.LLM == nil || cfg.LLM.BaseURL == "" || cfg.LLM.Model == "" {
			return nil, errors.New("llm 模式需要 -llm-base-url 与 -llm-model（api key 可用 -llm-api-key 或 DIAGEVAL_LLM_API_KEY）")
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
			res = runLLM(ctx, c, cfg.LLM)
		}
		results = append(results, res)
	}
	return buildReport(mode, now(), results), nil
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
	concl := &model.DiagnosisConclusion{
		Phenomenon:       c.Phenomenon,
		RootCause:        c.ExpectedRootCause,
		EvidenceIDs:      append([]string{}, c.ExpectedEvidenceIDs...),
		Confidence:       model.ConfidenceHigh,
		SuggestedActions: []string{"按根因执行对应处置"},
		Status:           model.ConclusionStatusUnverified,
	}
	if err := concl.Seal(c.AvailableEvidenceIDs()); err != nil {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "脚本化结论 Seal 失败（夹具自相矛盾）: " + err.Error()}
	}
	return scoreCase(c, concl, "")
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
    "status": "verified|unverified|blocked",
    "missing_stages": []
  }
}
硬规则：conclusion.evidence_ids 必填且只能引用证据块中出现过的 [ev_###] 编号，禁止编造；
quality=stale/unsupported/error 表示「没有证据」，不得推断为「该项正常」。`
}

// runLLM 真实模型回放（手动基线）。
func runLLM(ctx context.Context, c *FaultCase, opt *LLMOptions) CaseResult {
	block, _ := renderEvidenceBlock(c)
	chat := diagagent.NewOpenAIChat(opt.BaseURL, opt.APIKey, opt.Model,
		opt.Temperature, opt.MaxTokens, opt.TimeoutSec)
	msgs := []diagagent.ChatMessage{
		{Role: "system", Content: llmSystemPrompt()},
		{Role: "user", Content: fmt.Sprintf(
			"现象: %s\n环境: %s\n注入方式: %s\n关联 preset: %s\n\n%s",
			c.Phenomenon, c.Environment, c.Injection,
			strings.Join(c.Presets, ","), block)},
	}
	content, err := chat.Completions(ctx, msgs)
	if err != nil {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "llm 调用失败: " + err.Error()}
	}
	concl, perr := parseLLMConclusion(content)
	if perr != nil {
		return CaseResult{ID: c.ID, Title: c.Title, Err: "llm 输出解析失败: " + perr.Error()}
	}
	if concl == nil {
		// 模型没给结论：诚实占位（不合格），与 #8 生产口径一致。
		concl = model.NewMissingConclusion(c.Phenomenon, c.AvailableEvidenceIDs())
	} else if err := concl.Seal(c.AvailableEvidenceIDs()); err != nil {
		// Seal 已落 Valid=false + InvalidReason，继续评分（不合格即不通过）。
		_ = err
	}
	return scoreCase(c, concl, "")
}

// parseLLMConclusion 从模型输出提取 JSON 对象并解析 conclusion（final_report
// 叙述面在报告里不评分，只取结论块）。
func parseLLMConclusion(content string) (*model.DiagnosisConclusion, error) {
	raw, ok := extractJSONObject(content)
	if !ok {
		return nil, errors.New("输出中未找到 JSON 对象")
	}
	var payload struct {
		Conclusion *model.DiagnosisConclusion `json:"conclusion"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	return payload.Conclusion, nil
}

// scoreCase 评分 + 通过判定（单源；两模式共用）。
func scoreCase(c *FaultCase, concl *model.DiagnosisConclusion, runErr string) CaseResult {
	res := CaseResult{ID: c.ID, Title: c.Title, Err: runErr}
	if runErr != "" {
		res.FailReasons = []string{"运行错误"}
		return res
	}
	if concl == nil {
		res.FailReasons = []string{"无结论"}
		return res
	}
	res.ActualRootCause = concl.RootCause
	res.ActualEvidenceIDs = concl.EvidenceIDs
	res.ConclusionValid = concl.Valid
	res.CitesEvidence = concl.CitesEvidence()
	res.InvalidReason = concl.InvalidReason

	res.RootCauseHit = RootCauseHit(concl.RootCause, c.ExpectedRootCause, c.ExpectedAliases)
	res.RootCauseSimilarity = RootCauseSimilarity(concl.RootCause, c.ExpectedRootCause)
	res.Evidence = ScoreEvidence(concl.EvidenceIDs, c.ExpectedEvidenceIDs)

	var reasons []string
	if !concl.Valid {
		reasons = append(reasons, "结论不合格: "+concl.InvalidReason)
	}
	if !res.RootCauseHit {
		reasons = append(reasons, fmt.Sprintf("根因未命中（实际 %q vs 期望 %q）",
			concl.RootCause, c.ExpectedRootCause))
	}
	if res.Evidence.Recall < MinEvidenceRecall {
		reasons = append(reasons, fmt.Sprintf("证据召回 %.2f < %.2f",
			res.Evidence.Recall, MinEvidenceRecall))
	}
	res.FailReasons = reasons
	res.Pass = len(reasons) == 0
	return res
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

// extractJSONObject 提取字符串中第一个平衡的 JSON 对象（容忍 Markdown 围栏
// 与前后说明文字；与 diagagent 的提取语义一致）。
func extractJSONObject(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		lines := strings.Split(s, "\n")
		if len(lines) >= 2 {
			end := len(lines) - 1
			if strings.HasPrefix(strings.TrimSpace(lines[end]), "```") {
				s = strings.TrimSpace(strings.Join(lines[1:end], "\n"))
			} else {
				s = strings.TrimSpace(strings.Join(lines[1:], "\n"))
			}
		}
	}
	i := strings.Index(s, "{")
	if i < 0 {
		return "", false
	}
	depth := 0
	inStr, esc := false, false
	for j := i; j < len(s); j++ {
		ch := s[j]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if ch == '\\' {
				esc = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[i : j+1], true
			}
		}
	}
	return "", false
}
