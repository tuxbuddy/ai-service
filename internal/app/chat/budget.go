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
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/oagentkit/textx/budget"
	"github.com/oagentkit/textx/compact"
	"github.com/oagentkit/textx/conversation"
	"github.com/oagentkit/textx/spill"
	"github.com/oagentkit/textx/textutil"
	"github.com/oekit/pkg/pathx"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// outputReserve 输出预留 token（生成长度先占位，防下一轮生成即截断）。
const outputReserve = 2048

// estimateTokens 确定性估算：中文 ~1.5 char/token、英文 ~4 char/token 的
// 折中口径 chars/3（不引 tokenizer，纯启发式；纪律：永不与 provider 报数对账）。
func estimateTokens(s string) int {
	return textutil.EstTokensOf(s)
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
	return s.contextReport(s.sysBlocks, history, userInput)
}

// contextReport 分段快照核心（blocks 可为 Profile 覆盖面——turn_start 暴露
// 的预算面与本轮真实发送面同源）。
func (s *Service) contextReport(blocks []llm.Message, history []*session.Message, userInput string) BudgetReport {
	var toolEst int
	if s.registry != nil {
		toolEst = toolsEstimate(s.registry.ToOpenAIFormat())
	}
	cb := newContextBudget(blocks, toolEst)
	cb.meter.Add(budget.SegmentTools, cb.toolEstimate)
	for _, m := range history {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(m.Content))
	}
	if userInput != "" {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(userInput))
	}
	return cb.report(cfgWindow(s))
}

// planHistoryWindow 会话段窗口规划：定位问答对，按「预算裁剪 / turn 窗口」
// 两条路径给出保留集合与被裁要点摘要（会话摘要若有则并入摘要尾）。
// 计量判据（cb/convBudget）由调用方算好传入——本函数只做判定与集合构造。
func (s *Service) planHistoryWindow(history []*session.Message, keepTurns int,
	cb *contextBudget, convBudget int,
) (kept map[int]bool, evictedDigest string) {
	// 第一遍：定位 user/assistant 问答对（assistant 空正文回合不成对）。
	type pair struct{ user, assistant int }
	var pairs []pair
	assistantPending := -1
	for i, m := range history {
		switch m.Role {
		case "user":
			if assistantPending >= 0 { // 未配对的 user（上一轮 assistant 缺失）也成一对
				pairs = append(pairs, pair{user: assistantPending, assistant: -1})
			}
			assistantPending = i
		case "assistant":
			if strings.TrimSpace(m.Content) == "" {
				continue // 工具回合占位消息不参与配对
			}
			if assistantPending >= 0 {
				pairs = append(pairs, pair{user: assistantPending, assistant: i})
				assistantPending = -1
			}
		}
	}
	if assistantPending >= 0 {
		pairs = append(pairs, pair{user: assistantPending, assistant: -1})
	}

	kept = map[int]bool{}
	budgetTrim := cb.overBudget(convBudget) && len(history) > 6
	useTurnWindow := keepTurns > 0 && len(pairs) > keepTurns
	if budgetTrim {
		// 预算裁剪：保留集合 = trimByBudget；被裁的最早一段压成要点。
		kept = cb.trimByBudget(history)
		evictedDigest = evictedDigestOf(history, kept)
		return kept, evictedDigest
	}
	if !useTurnWindow {
		for _, p := range pairs {
			kept[p.user] = true
			if p.assistant >= 0 {
				kept[p.assistant] = true
			}
		}
		return kept, ""
	}
	// BuildPlan 判据（textx/budget 单源）：三条 no-op 守卫
	//（条目不足 < MinEffectiveItems / 截断过低 / 待摘要过少）任一命中
	// ⇒ 整段 verbatim 保留、不产摘要（宁不动，不做假压实）。
	plan, planErr := budget.BuildPlan(budget.PlanInput{
		Items: len(pairs), KeepTail: keepTurns,
	})
	if planErr != nil || plan.Cutoff <= 0 {
		for _, p := range pairs {
			kept[p.user] = true
			if p.assistant >= 0 {
				kept[p.assistant] = true
			}
		}
		return kept, ""
	}
	turns := make([]conversation.Turn, len(pairs))
	for i, p := range pairs {
		q, a := "", ""
		if p.user >= 0 {
			q = history[p.user].Content
		}
		if p.assistant >= 0 {
			a = history[p.assistant].Content
		}
		turns[i] = conversation.Turn{Question: q, Answer: a}
	}
	_, evicted := conversation.Split(turns, keepTurns)
	var b strings.Builder
	for _, t := range evicted {
		if t.Question != "" {
			b.WriteString("问: " + firstLine(t.Question) + "\n")
		}
		if t.Answer != "" {
			b.WriteString("答: " + firstLine(t.Answer) + "\n")
		}
	}
	if s.sessions != nil {
		if sess, err := s.sessions.GetSession(context.Background(), history[0].SessionID); err == nil && sess.Summary != "" {
			b.WriteString("会话摘要: " + sess.Summary + "\n")
		}
	}
	evictedDigest = strings.TrimSpace(b.String())
	for i, p := range pairs {
		if i >= plan.Cutoff {
			kept[p.user] = true
			if p.assistant >= 0 {
				kept[p.assistant] = true
			}
		}
	}
	return kept, evictedDigest
}

// microcompactToolResults textx/compact.MaybeMicrocompact：会话接近预算时把
// 旧工具结果替换为占位符（保留最近 KeepRecent 组 + 出错结果——出错是排障
// 证据不清），不动模型、零摘要成本先省上下文。返回 history 下标 → 占位文本。
// 阈值 = 会话预算的 80%（先于 auto 裁剪触发才有意义）。
func (s *Service) microcompactToolResults(history []*session.Message, kept map[int]bool,
	convBudget, keepTurns int) map[int]string {
	if convBudget <= 0 {
		return nil // 未启用预算模式：不按 token 触发
	}
	// 组完整性（compact 分组语义）：assistant 带 ToolCalls 的回合 + 后续
	// tool 结果构成一组——两样都转，否则 no_candidates（组从不开始）。
	// 回放仍走现有 kept/skip 逻辑，这里只做判定输入。
	msgHist := map[int]int{} // compact 消息下标 → history 下标
	var msgs []compact.Message
	for i, m := range history {
		switch m.Role {
		case "assistant":
			if strings.TrimSpace(m.Content) != "" || len(m.Parts) == 0 {
				continue
			}
			// 工具回合占位（空正文 + parts 存 toolCallSummaries）。
			var calls []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Args string `json:"arguments"`
			}
			if err := json.Unmarshal(m.Parts, &calls); err != nil || len(calls) == 0 {
				continue
			}
			tcs := make([]compact.ToolCall, 0, len(calls))
			for _, c := range calls {
				tcs = append(tcs, compact.ToolCall{ID: c.ID, Name: c.Name, ArgsJSON: c.Args})
			}
			msgHist[len(msgs)] = i
			msgs = append(msgs, compact.Message{Role: compact.RoleAssistant, ToolCalls: tcs})
		case "tool":
			if !kept[i] || strings.TrimSpace(m.Content) == "" {
				continue
			}
			id := extraField(m.Extra, "tool_call_id")
			name := extraField(m.Extra, "name")
			if id == "" || name == "" {
				continue // 分组键缺失的消息不参与（与 compact 判定一致）
			}
			msgHist[len(msgs)] = i
			msgs = append(msgs, compact.Message{
				Role:       compact.RoleTool,
				Text:       m.Content,
				ToolCallID: id,
				ToolName:   name,
				IsError:    isToolFailure(m.Content),
			})
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	cfg := compact.MicroConfig{
		ThresholdTokens: convBudget * 4 / 5,
		KeepRecent:      keepTurns,
	}
	res := compact.MaybeMicrocompact(msgs, cfg, time.Time{}, time.Now())
	if res.TokensSaved == 0 {
		return nil
	}
	cleared := map[int]string{}
	// 会话归属（存档隔离判据）：历史同属一个会话，取首个非空。
	sessionID := ""
	for _, m := range history {
		if m.SessionID != "" {
			sessionID = m.SessionID
			break
		}
	}
	for j, cm := range res.Messages {
		hIdx, ok := msgHist[j]
		if !ok || !strings.HasPrefix(cm.Text, compact.ClearedPlaceholder) {
			continue
		}
		// textx/spill：被清除的原文落档，占位换成可取回提示——证据不再
		// 单向丢弃，模型经 read_spill 分页取回（确定性文件名 → 跨请求重复
		// 清除幂等覆盖）。落档失败/未装配时回退 compact 占位。
		if name, ok := spillName(history[hIdx]); ok &&
			s.spill.Put(sessionID, name, msgs[j].Text) == nil {
			// textx/spill 的 hint 文案写死了旧词形 read_spill（依赖库侧），
			// 读出时归一到现名（issue #11）——目录里只见 manage_read_spill，
			// 提示必须与目录同词形，模型才不用猜。
			cleared[hIdx] = tools.RewriteLegacyNames(spill.TruncHint(spill.TruncNote{
				Omit:        len(msgs[j].Text),
				Total:       len(msgs[j].Text),
				Retrievable: true,
				Name:        name,
			}))
			continue
		}
		cleared[hIdx] = cm.Text
	}
	return cleared
}

// spillName 确定性存档名：优先消息主键（同一消息重复清除时幂等覆盖），
// 退回 MessageID；两者皆无（非持久化消息）则不落档。
func spillName(m *session.Message) (string, bool) {
	if m == nil {
		return "", false
	}
	if m.ID > 0 {
		return "m" + strconv.FormatInt(m.ID, 10), true
	}
	if m.MessageID != "" && pathx.IsSafeFileName(m.MessageID) {
		return m.MessageID, true
	}
	return "", false
}

// extraField 从消息 Extra JSON 取字符串字段。
func extraField(extra json.RawMessage, key string) string {
	if len(extra) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(extra, &m); err != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// isToolFailure 工具结果是否为失败/拒绝（microcompact 默认保留——排障证据）。
func isToolFailure(content string) bool {
	return strings.Contains(content, "工具执行失败") ||
		strings.Contains(content, "被许可策略拒绝") ||
		// toolfail NotApplied 冻结措辞（审批/额度拒绝的回灌观察）——
		// 同样是排障证据，不清。
		strings.Contains(content, "副作用未施加")
}
