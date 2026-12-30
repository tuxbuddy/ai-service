// engine_checkpoint.go — runtime 引擎的进度快照存储（checkpoint.StoreCAS）
// 与会话存储的双向投影。
//
// # 两面真相的分工
//
//	v2_session_messages（会话存储）= 展示与回放的真相面（控制台历史、
//	确认卡片、审计）——**始终由本文件投影维护**，与引擎无关；
//	agentloop 快照（Fields["history"]）= 回合循环的模型视图——Load 时从
//	会话存储**重建**（窗口/预算/microcompact 与 legacy buildMessages 同
//	判据），提交时把新增条目**投影回**会话存储。
//
// 于是：升级/切引擎不丢历史（重建自会话存储）、会话存储不出现双写
// （投影基线 baseLen/ projected 簿记）、协议完整性由重建侧负责（未答复
// 调用剥除、调用-结果成对保全）——agentloop 的 verifyHistory 恒绿。
//
// # 序号与投影次序
//
//	SaveIfNewer 先投影后落序号：投影成功而序号落库失败时，下一轮重建
//	自会话存储仍拿得到这批消息（可恢复）；反过来会把这批消息永久丢在
//	会话存储之外。Seq 由 sqliteadapter SnapStore 跨重启持久（CAS 单调）。
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/oagentkit/guardx/injectband"
	"github.com/oagentkit/textx/budget"
	"github.com/oekit/authx/uidgen"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/contract"
	rtchat "github.com/yi-nology/goagent-runtime/chat"

	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// guidePrefix guide 注入的用户消息前缀（模型视图与落库同词面，legacy 逐字同）。
const guidePrefix = "[运行中补充] "

// sessionDigestBand 被裁历史的要点摘要（系统带外注入，injectband 统一通道）。
func sessionDigestBand(digest string) string {
	return injectband.Wrap("session-digest", injectband.SanitizeBody(
		"早期对话已裁剪，要点如下；细节以最近对话与工具结果为准。\n"+digest))
}

// rtCheckpoint agentloop 进度快照存储：SnapStore 管序号/持久面，
// 历史面按「会话存储重建 + 提交投影」接线（见文件头注释）。
type rtCheckpoint struct {
	s     *Service
	snaps *rtSnapStore
}

// Load 读恢复点：序号取自 SnapStore（跨重启单调基线），历史从会话存储
// 重建（Fields["history"]）。Status 恒 running——挂起等审批/终态都由
// ai-service 自己的确认流与轮终止表达，不走 agentloop 的短路面：
//   - waiting_approval 短路会吞掉「确认挂起期间用户继续提问」的输入
//     （legacy 语义是照常作答，未答复调用在重建时剥除）；
//   - 终态短路只服务 Resume（本宿主不使用）。
func (c *rtCheckpoint) Load(ctx context.Context, runID string) (checkpoint.Snapshot, error) {
	var seq uint64
	snap, err := c.snaps.Load(ctx, runID)
	switch {
	case err == nil:
		seq = snap.Seq
	case errors.Is(err, checkpoint.ErrNotFound):
		seq = 0 // 首次执行：Seq 0 = 尚无快照（SaveIfNewer 首写必过）
	default:
		return checkpoint.Snapshot{}, err
	}
	hist, err := c.s.rebuildModelHistory(ctx, runID)
	if err != nil {
		return checkpoint.Snapshot{}, err
	}
	// 投影基线：本轮 Run 只会往这份历史尾部追加（agentloop append-only），
	// Save 时投影 [projected:] 即新增条目；基线与已投影位在每次 Load 对齐
	//（Load 每轮至多两次——SeedFromStore 与 loadHistory——两次之间无写入，
	// 幂等）。
	if t := c.s.rtTurnOf(runID); t != nil {
		t.baseLen = len(hist)
		t.projected = len(hist)
	}
	raw, err := json.Marshal(hist)
	if err != nil {
		return checkpoint.Snapshot{}, err
	}
	return checkpoint.Snapshot{
		RunID:  runID,
		Seq:    seq,
		Status: contract.StatusRunning,
		Fields: map[string]string{"history": string(raw)},
	}, nil
}

// SaveIfNewer 提交：先投影新增条目到会话存储，再落序号（次序理由见文件头）。
func (c *rtCheckpoint) SaveIfNewer(ctx context.Context, snap checkpoint.Snapshot) error {
	if err := c.s.projectModelHistory(ctx, snap.RunID, snap.Fields["history"]); err != nil {
		return err
	}
	return c.snaps.SaveIfNewer(ctx, snap)
}

// rebuildModelHistory 会话存储 → 模型视图（协议形态）。
//
// 与 legacy buildMessages 的差别（有意为之，见 docs/round-ownership.md）：
//   - 工具结果走 role=tool + tool_call_id 配对（协议原生），不再 fence 包进
//     assistant 重写——tool 角色本身即「不可信数据」语义；
//   - assistant 工具请求带 ToolCalls 回放；未答复调用剥除（挂起确认 / 崩溃
//     窗口的合法形态——模型视图与 legacy「占位消息不回放」同口径）；
//   - 窗口裁剪按「调用-结果」成对保全：裁掉一侧即剥除另一侧的配对关系，
//     verifyHistory 恒绿。
func (s *Service) rebuildModelHistory(ctx context.Context, sessionID string) ([]rtchat.Message, error) {
	hist, err := s.sessions.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	// 本轮预持久化的用户原话不进重建基线：Run 会以 llmInput 形态追加增强
	// 副本（附件/检索只进模型），原话已在会话存储里，两边各留一份会重。
	if t := s.rtTurnOf(sessionID); t != nil && t.turnRaw != "" && len(hist) > 0 {
		last := hist[len(hist)-1]
		if last.Role == "user" && last.Content == t.turnRaw {
			hist = hist[:len(hist)-1]
		}
	}

	// 窗口/预算规划（判据单源：planHistoryWindow + microcompactToolResults，
	// 与 legacy buildMessages 逐字同一套——两引擎的上下文裁剪口径不漂移）。
	// 系统提示与工具面按激活 Profile 收窄（issue #4：重建面与发送面同源）。
	p := profileFrom(ctx)
	blocks := s.sysBlocksFor(p)
	keepTurns := 0
	if s.cfg != nil {
		keepTurns = s.cfg.Agent.ContextWindowTurns
	}
	var toolEst int
	if s.registry != nil {
		toolEst = toolsEstimate(s.toolDefsFor(p))
	}
	cb := newContextBudget(blocks, toolEst)
	for _, m := range hist {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(m.Content))
	}
	if t := s.rtTurnOf(sessionID); t != nil && t.llmInput != "" {
		cb.meter.Add(budget.SegmentConversation, estimateTokens(t.llmInput))
	}
	convBudget := cb.maxConversationTokens(cfgWindow(s))
	kept, evictedDigest := s.planHistoryWindow(hist, keepTurns, cb, convBudget)
	cleared := s.microcompactToolResults(hist, kept, convBudget, keepTurns)

	msgs := make([]rtchat.Message, 0, len(hist)+len(blocks)+2)
	for _, blk := range blocks {
		if strings.TrimSpace(blk.Content) != "" {
			msgs = append(msgs, rtchat.Message{Role: rtchat.RoleSystem, Content: blk.Content})
		}
	}
	if evictedDigest != "" {
		// 系统带外注入走 injectband 统一通道（digest 含历史正文 = 不可信内容）。
		msgs = append(msgs, rtchat.Message{Role: rtchat.RoleSystem, Content: sessionDigestBand(evictedDigest)})
	}
	msgs = append(msgs, protocolFromSession(hist, kept, cleared, keepTurns)...)
	return msgs, nil
}

// protocolFromSession 会话消息 → 协议形态模型视图（重建的核心转换）。
func protocolFromSession(hist []*session.Message, kept map[int]bool, cleared map[int]string, keepTurns int) []rtchat.Message {
	include := func(i int) bool { return keepTurns == 0 || kept[i] }

	// 工具结果的独立包含判定（内容非空 + 窗口保留），并按 callID 建配对表。
	toolIdxByID := map[string]int{}
	for i, m := range hist {
		if m.Role != "tool" || strings.TrimSpace(m.Content) == "" || !include(i) {
			continue
		}
		id := extraField(m.Extra, "tool_call_id")
		if id == "" {
			continue // 分组键缺失的消息不参与（与 microcompact 判定一致）
		}
		if _, dup := toolIdxByID[id]; !dup {
			toolIdxByID[id] = i
		}
	}

	assistantIncluded := make([]bool, len(hist))
	keptCalls := make([][]parsedCall, len(hist))
	ownedTools := map[int][]int{} // assistant 下标 → 其工具结果下标（升序）
	for i, m := range hist {
		if m.Role != "assistant" {
			continue
		}
		base := include(i)
		contentNonEmpty := strings.TrimSpace(m.Content) != ""
		calls := parseToolSummaries(m.Parts)
		if len(calls) == 0 {
			// 普通 assistant：空正文不回放（严格上游拒绝空正文，legacy 同口径）。
			assistantIncluded[i] = base && contentNonEmpty
			continue
		}
		if !base {
			continue // 窗口裁掉的工具回合：其工具结果一并裁（成对保全）
		}
		for _, c := range calls {
			ti, ok := toolIdxByID[c.id]
			if !ok {
				continue // 未答复调用：剥除（挂起确认 / 崩溃窗口）
			}
			keptCalls[i] = append(keptCalls[i], c)
			ownedTools[i] = append(ownedTools[i], ti)
		}
		assistantIncluded[i] = contentNonEmpty || len(keptCalls[i]) > 0
	}

	out := make([]rtchat.Message, 0, len(hist)+2)
	for i, m := range hist {
		if m.Role != "assistant" || !assistantIncluded[i] {
			continue
		}
		am := rtchat.Message{Role: rtchat.RoleAssistant, Content: m.Content}
		for _, c := range keptCalls[i] {
			am.ToolCalls = append(am.ToolCalls, rtchat.ToolCall{ID: c.id, Name: c.name, Arguments: c.arguments})
		}
		out = append(out, am)
		// 调用结果紧跟其 assistant 回填（协议要求 tool 消息紧跟发起调用的
		// assistant；会话存储里确认卡片等可能插在中间——按归属重排）。
		for j, ti := range ownedTools[i] {
			tm := hist[ti]
			content := tools.DiagnosisHistoryContent(keptCalls[i][j].name, tm.Content)
			if ph, ok := cleared[ti]; ok {
				content = ph // microcompact 占位：保留语义、丢逐字（spill 可取回）
			}
			out = append(out, rtchat.Message{
				Role:       rtchat.RoleTool,
				Content:    content,
				ToolCallID: extraField(tm.Extra, "tool_call_id"),
			})
		}
	}
	return out
}

// parsedCall 会话消息 Parts 里的工具调用摘要（toolCallSummaries 形态）。
type parsedCall struct {
	id, name, arguments string
}

// parseToolSummaries 解析 assistant Parts 里的工具调用摘要；
// 非调用片段（user_confirm 卡片等）无 id 字段，自然跳过。
func parseToolSummaries(raw json.RawMessage) []parsedCall {
	if len(raw) == 0 {
		return nil
	}
	var entries []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	out := make([]parsedCall, 0, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		out = append(out, parsedCall{id: e.ID, name: e.Name, arguments: e.Arguments})
	}
	return out
}

// projectModelHistory 模型视图新增条目 → 会话存储（提交面投影）。
//
// 只投影 baseLen 之后的新增条目；跳过项：
//   - system 段（下一轮按配置重拼，不落历史）；
//   - 本轮输入（index=baseLen 的 user）——原话已预持久化；
//   - 强制收尾提示（只进模型，legacy 同样不落库）；
//   - 额度截停的「未施加」占位回填（legacy 无此形态）。
func (s *Service) projectModelHistory(ctx context.Context, sessionID, raw string) error {
	t := s.rtTurnOf(sessionID)
	if t == nil || raw == "" {
		return nil // 非本轮簿记（防御）：不投影，避免无基线的整段重写
	}
	var hist []rtchat.Message
	if err := json.Unmarshal([]byte(raw), &hist); err != nil {
		return err
	}
	if t.projected >= len(hist) {
		return nil
	}
	forceFinal := s.forceFinalPrompt()
	budgetDenied := budgetDeniedObservation()
	out := make([]*session.Message, 0, len(hist)-t.projected)
	for i := t.projected; i < len(hist); i++ {
		m := hist[i]
		switch m.Role {
		case rtchat.RoleSystem:
			// 系统段不落库。
		case rtchat.RoleUser:
			if i == t.baseLen || m.Content == "" || m.Content == forceFinal {
				continue
			}
			msg := &session.Message{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "user", Content: m.Content,
			}
			if strings.HasPrefix(m.Content, guidePrefix) {
				msg.Extra = mustJSON(map[string]any{"delivery": "guide"})
			}
			out = append(out, msg)
		case rtchat.RoleAssistant:
			// 终答已成但取消标记已落：终答不进历史（legacy 在落库前判取消，
			// 正文只留在取消标记消息里）——跳过且不消费思考队列。
			if t.skipFinal && i == len(hist)-1 {
				continue
			}
			msg := &session.Message{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "assistant",
				Content: m.Content, Reasoning: t.popReasoning(),
			}
			if len(m.ToolCalls) > 0 {
				summaries := make([]map[string]any, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					summaries = append(summaries, map[string]any{
						"id": tc.ID, "name": tc.Name, "arguments": tc.Arguments,
					})
				}
				msg.Parts = mustJSON(summaries)
			}
			out = append(out, msg)
		case rtchat.RoleTool:
			if m.Content == budgetDenied {
				continue // 额度截停占位只进模型（legacy 无此形态，不污染历史）
			}
			name := t.callNames[m.ToolCallID]
			if name == "" {
				if d, ok := t.denyMeta[m.ToolCallID]; ok {
					name = d.name
				}
			}
			// 工具元数据随投影一起落库（issue #13）：执行簿记（rtCallMeta）
			// 里时长/字节数/失败分类都是现成的，缺簿记（拒绝/重放）时按
			// 未执行记 duration 0——字段恒非 null。
			meta := t.meta[m.ToolCallID]
			out = append(out, &session.Message{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "tool", Content: m.Content,
				Extra: mustJSON(ToolMeta{
					ToolCallID: m.ToolCallID, Name: name, Readings: meta.readings,
					DurationMs: meta.duration.Milliseconds(), ArgBytes: meta.argBytes,
					ResultBytes: len(m.Content), ErrorClass: errorClassOf(meta.execErr),
				}),
			})
		}
	}
	t.projected = len(hist)
	if len(out) == 0 {
		return nil
	}
	// 投影失败上抛 = commit 失败 = 本轮以 error 收口（与 legacy 持久化失败
	// finish("error") 同口径——历史缺段必须可见，不能静默）。
	_, err := s.sessions.AppendMessages(ctx, sessionID, out)
	return err
}
