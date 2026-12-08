// budget.go — 上下文预算计量（oagentkit textx/budget 判据单源）。
//
// 分段口径（budget 规范分段 + 宿主自定义段）：
//   - system    系统提示（分块后各段合计）
//   - tools     工具面（OpenAI tools JSON 估算）
//   - conversation 会话历史（逐条估算）
//   - 输出预留  output_reserve（固定值，窗口先扣）
//
// 度量纪律（包注释硬要求）：分段估算用 chars/4 启发式，**永不回填**
// provider 报数（provider 报总数，回填分段=喂假账）。
package chat

import (
	"github.com/oagentkit/textx/budget"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
)

// outputReserve 输出预留 token（生成长度先占位，防下一轮生成即截断）。
const outputReserve = 2048

// estimateTokens 确定性估算：中文 ~1.5 char/token、英文 ~4 char/token 的
// 折中口径 chars/3（不引 tokenizer，纯启发式；纪律：永不与 provider 报数对账）。
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len([]rune(s)) + 2) / 3
}

// contextBudget 是一次 buildMessages 的分段计量结果。
type contextBudget struct {
	meter        budget.Meter
	toolEstimate int
}

// newContextBudget 记入 system 与 tools 两段的估算。
func newContextBudget(sysBlocks []llm.Message, toolEstimate int) *contextBudget {
	cb := &contextBudget{toolEstimate: toolEstimate}
	for _, m := range sysBlocks {
		cb.meter.Add(budget.SegmentSystem, estimateTokens(m.Content))
	}
	if cb.toolEstimate > 0 {
		cb.meter.Add(budget.SegmentTools, cb.toolEstimate)
	}
	return cb
}

// toolsEstimate 工具面估算（OpenAI tools JSON 的近似字节数 / 3）。
func toolsEstimate(toolDefs []llm.ToolDef) int {
	total := 0
	for _, t := range toolDefs {
		total += estimateTokens(t.Function.Name) + estimateTokens(t.Function.Description) +
			estimateTokens(string(t.Function.Parameters))
	}
	return total
}

// maxConversationTokens 由 CONTEXT_BUDGET_TOKENS（总窗口）推导会话段可用上限：
// budget.MaxInput(window, baseInput, outputReserve)，再减 system/tools 段。
// window=0 时返回 0（调用方回退轮数窗口模式）。
func (cb *contextBudget) maxConversationTokens(window int) int {
	if window <= 0 {
		return 0
	}
	base := cb.meter.Total()
	maxIn := budget.MaxInput(window, base, outputReserve)
	conv := maxIn - (cb.meter.Tokens(budget.SegmentSystem) + cb.meter.Tokens(budget.SegmentTools))
	if conv < budget.MinInputTokens {
		return budget.MinInputTokens
	}
	return conv
}

// overBudget 判断会话段估算是否超预算。
func (cb *contextBudget) overBudget(convTokens int) bool {
	if convTokens <= 0 {
		return false
	}
	return cb.meter.Tokens(budget.SegmentConversation) > convTokens
}

// BudgetReport 供 metrics 事件暴露的分段快照。
type BudgetReport struct {
	Segments   map[string]int `json:"segments,omitempty"`
	Total      int            `json:"total,omitempty"`
	OverBudget bool           `json:"over_budget,omitempty"`
}

// report 导出分段快照（0 cap = 无窗口约束口径）。
func (cb *contextBudget) report(convTokens int) BudgetReport {
	rep := cb.meter.Snapshot(0)
	out := BudgetReport{Segments: map[string]int{}, Total: cb.meter.Total()}
	for _, su := range rep.Segments {
		out.Segments[string(su.Segment)] = su.Tokens
	}
	out.OverBudget = cb.overBudget(convTokens)
	return out
}

// trimByBudget 预算超限时的会话段裁剪：从最老的消息开始逐字丢弃，
// 直到估算落在预算内（确定性收口；要点摘要由调用方注入）。
// 返回保留的消息位置集合。
func (cb *contextBudget) trimByBudget(history []*session.Message) map[int]bool {
	convTokens := cb.meter.Tokens(budget.SegmentConversation)
	kept := map[int]bool{}
	// 从最新往回保留，直到预算吃满。
	remaining := convTokens
	for i := len(history) - 1; i >= 0; i-- {
		cost := estimateTokens(history[i].Content)
		if remaining-cost < 0 && len(kept) > 0 {
			break
		}
		remaining -= cost
		kept[i] = true
	}
	return kept
}

// ContextReport 供 runLoop 在 turn_start 事件暴露的分段快照。
func (s *Service) ContextReport(history []*session.Message, userInput string) BudgetReport {
	var toolEst int
	if s.registry != nil {
		toolEst = toolsEstimate(s.registry.ToOpenAIFormat())
	}
	cb := newContextBudget(s.sysBlocks, toolEst)
	cb.meter.Add(budget.SegmentTools, cb.toolEstimate)
	for _, m := range history {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(m.Content))
	}
	if userInput != "" {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(userInput))
	}
	return cb.report(cfgWindow(s))
}
