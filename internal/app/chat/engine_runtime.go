// engine_runtime.go — runtime 引擎的回合驱动（engine=runtime，缺省）。
//
// 回合循环本体（预算判据、模型↔工具往返、审批挂起、快照提交、控制信号
// 安全点消费）全部由 goagent-runtime/agentloop 承载；本文件只做宿主接线：
//
//	前置（与 legacy runLoop 同序）：取消检测 → 历史装载 → 页面/附件/检索/
//	队列注入 → 用户原话预持久化 → turn_start/检索事件 → 轮首接管消费；
//	Loop 装配：Model=AsRuntimeModel / Tools=registry→pipeline / Store=
//	rtCheckpoint / Emitter+DeltaSink=SSE 映射 / ApprovalGate=permgate 三态
//	/ Control=取消标记+guide 队列+跨副本接管信箱；
//	收尾（五路 cause 路由，与 legacy chatErr 路径同序）：steered →
//	timed_out(deadline) → cancel(标记/ctx) → error；成功路径按 Result.Status
//
// 收敛（user_confirm / budget_exhausted / stop / forced_final）。
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oagentkit/guardx/fence"
	"github.com/oagentkit/guardx/toolfail"
	"github.com/oekit/authx/uidgen"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/profile"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/steer"
	agentloop "github.com/yi-nology/goagent-runtime/agentloop"
	rtchat "github.com/yi-nology/goagent-runtime/chat"
	"github.com/yi-nology/goagent-runtime/pipeline"
)

// budgetDeniedObservation 额度截停时 agentloop 回填的「未施加」观察
// （判据单源 guardx/toolfail；投影面据此识别占位、不落库）。
func budgetDeniedObservation() string {
	return toolfail.Observation(toolfail.NotAppliedBudgetDenied)
}

// errTurnAborted 会话取消标记在审批闸内命中：中止本轮（fail-closed 上抛，
// 由 runLoopRuntime 的 cause 路由收敛为 cancel 终态）。
var errTurnAborted = errors.New("chat: turn aborted by cancel request")

// runLoopRuntime runtime 引擎的回合驱动（见文件头职责说明）。
func (s *Service) runLoopRuntime(ctx context.Context, out chan<- Event, req *ChatRequest, uctx *UserContext,
	sess *session.Session, userInput string, started time.Time, turn *activeTurn,
) {
	// 本轮激活 Profile（issue #4）：系统提示/工具面/预算/模型选择同源。
	p := profileFrom(ctx)
	var steerSummaryLast string
	finish := func(reason, errMsg string, usage llm.Usage) {
		s.finishTurn(ctx, out, reason, errMsg, steerSummaryLast, "", sess, req, uctx, started, usage)
	}
	// steered 收口（kernel/steer）：保产摘要（BuildSummary 纯机械）+ 接管
	// 新输入入队为下一轮 user 消息（接管不落失败终态）。
	steered := func(steerInput string, u llm.Usage) {
		steerSummaryLast = steer.BuildSummary(steerSteps(turn), steer.Caps{})
		if steerSummaryLast != "" {
			_, _ = s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "assistant",
				Content: steerSummaryLast, Extra: mustJSON(map[string]any{"steered": true}),
			}})
		}
		if steerInput != "" {
			_, _ = s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "user", Content: steerInput,
			}})
		}
		finish("steered", "", u)
	}
	// 已取消检测：会话标记（legacy 循环顶同位）。
	cancelled := func() bool {
		s2, err := s.sessions.GetSession(ctx, sess.SessionID)
		return err == nil && s2.CancelRequested
	}

	if cancelled() {
		finish("cancel", "", llm.Usage{})
		return
	}
	history, err := s.sessions.ListMessages(ctx, sess.SessionID)
	if err != nil {
		finish("error", fmt.Sprintf("load history: %v", err), llm.Usage{})
		return
	}

	// 页面技能上下文（page_name/page_data）注入本轮输入前缀。
	if req.PageName != "" || len(req.PageData) > 0 {
		ctxBlock := "\n\n[页面上下文]"
		if req.PageName != "" {
			ctxBlock += "\n页面: " + req.PageName
		}
		if len(req.PageData) > 0 {
			band, _ := fence.Data("页面数据", string(req.PageData))
			ctxBlock += "\n" + band
		}
		userInput += ctxBlock
	}

	// 附件正文与知识库命中只进本轮 LLM 输入，不写用户消息。
	llmInput := userInput
	if block := s.attachmentBlock(ctx, req.AttachmentIDs, uctx.UserID); block != "" {
		llmInput += "\n\n" + block
	}
	ragHits, ragBlock := s.retrieve(ctx, req.EnableRetrieval, userInput)
	if ragBlock != "" {
		llmInput += "\n\n" + ragBlock
	}
	// queue 投递语义：上一 turn 结束后入队的输入作为本轮输入（steering）。
	if queued, ok := s.dequeueQueued(sess.SessionID); ok && queued != "" {
		userInput = queued + "\n" + userInput
		llmInput = queued + "\n" + llmInput
	}

	// 用户原话预持久化：取消/断连也不丢输入（legacy 同口径）。checkpoint
	// Load 会把这条从重建基线剥掉——模型视图只留 llmInput 增强副本。
	if userInput != "" {
		if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
			MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "user", Content: userInput,
		}}); err != nil {
			finish("error", fmt.Sprintf("persist user message: %v", err), llm.Usage{})
			return
		}
	}

	emit(out, Event{Type: EventTurnStart, Data: map[string]any{
		"session_id":     sess.SessionID,
		"context_budget": s.contextReport(s.sysBlocksFor(p), history, userInput),
	}})
	// 检索过程与来源（legacy 同位：命中才发，无命中不发空卡）。
	if req.EnableRetrieval && s.rag != nil && s.rag.Enabled() && len(ragHits) > 0 {
		emit(out, Event{Type: EventRetrieval, Data: map[string]any{
			"status": "found", "source": "kb", "query": clipText(userInput, 80), "count": len(ragHits),
		}})
		for _, h := range ragHits {
			emit(out, Event{Type: EventCitation, Data: map[string]any{
				"title": h.Title, "doc": h.Doc, "index": h.Index, "content": h.Text, "score": h.Score, "source": "kb",
			}})
		}
	}

	model, err := s.llmClientFor(req, p)
	if err != nil {
		finish("error", err.Error(), llm.Usage{})
		return
	}

	// 轮首接管消费（legacy 循环顶第一圈同位）：跨副本 force steer 在开跑前
	// 已到箱 → 协作接管收口，不进模型。
	if input, ok := s.takeSteerInput(sess.SessionID); ok && input != "" {
		steered(input, llm.Usage{})
		return
	}

	// 本轮簿记：checkpoint 投影基线 + 事件配对 + guide 投递。
	t := newRTTurn(s, out, req, sess.SessionID, &tools.ToolContext{
		SessionID: sess.SessionID, UserID: uctx.UserID, RawJWT: uctx.RawJWT,
		MachineIP: uctx.MachineIP, ProjectID: req.ProjectID,
	})
	t.turnRaw = userInput
	t.llmInput = llmInput
	t.p = p
	t.steerFn = turn.steerFn
	// guide 预排空：持有到 Ack（幂等重投——preflight 吞掉的信号在安全点
	// 重投，不丢输入）。轮中新到的 guide 由安全点 Poll 补排空。
	for _, g := range s.drainGuides(sess.SessionID) {
		t.guides = append(t.guides, rtGuide{id: "guide_" + uidgen.UUIDWithHyphen(), text: g.Text})
	}
	s.setRTTurn(sess.SessionID, t)
	defer func() {
		// 未确认的 guide 归队（不丢输入，原位次保持——steering 库内可执行）。
		if unacked := t.unackedGuides(); len(unacked) > 0 {
			s.demoteGuides(sess.SessionID)
		}
		s.clearRTTurn(sess.SessionID)
	}()

	loop, err := s.newRuntimeLoop(t, p, model, sess, uctx, req)
	if err != nil {
		finish("error", err.Error(), llm.Usage{})
		return
	}

	// 副作用闸按轮隔离（pipeline 随轮构建，见 engine_store.go）：模型可能
	// 跨轮复用 call_id（测试脚本即如此），轮内配对去重不受影响，跨轮不撞
	// 闸、不误重放。
	res, runErr := loop.Run(ctx, sess.SessionID, llmInput)

	// —— 五路收尾路由（legacy chatErr 路径同序：steer → deadline → 取消 → 错误）——
	if runErr != nil {
		if steer.IsSteered(ctx) {
			steerSummaryLast = steer.BuildSummary(steerSteps(turn), steer.Caps{})
			finish("steered", "", t.usage)
			return
		}
		if cause := context.Cause(ctx); cause != nil && errors.Is(cause, ErrSessionDeadline) {
			finish("timed_out", "", t.usage)
			return
		}
		if cancelled() {
			s.appendCancel(ctx, sess, t.currentText())
			finish("cancel", "", t.usage)
			return
		}
		if ctx.Err() != nil {
			finish("cancel", "", t.usage)
			return
		}
		finish("error", runErr.Error(), t.usage)
		return
	}
	// 成功返回：取消标记优先于终态（模型完成前后用户点了取消——cancel 必须
	// 可见；终答是否落库取决于提交时点，见 docs/round-ownership.md）。
	if cancelled() {
		s.appendCancel(ctx, sess, t.currentText())
		finish("cancel", "", t.usage)
		return
	}
	switch res.Status {
	case agentloop.StatusAwaitingApproval:
		finish("user_confirm", "", t.usage)
	case contract.StatusCancelled:
		s.appendCancel(ctx, sess, t.currentText())
		finish("cancel", "", t.usage)
	case contract.StatusTimedOut:
		// 额度截停（工具调用总额度 / 强制收尾轮仍请求工具）。
		finish("budget_exhausted", "", t.usage)
	case contract.StatusSucceeded:
		emit(out, Event{Type: EventTextDone, Data: map[string]any{}})
		reason := "stop"
		// 强制收尾识别：agentloop 在回合额度耗尽后多跑的收尾轮使 Rounds
		// 超过 MaxRounds（缺省 MaxRounds=0 即不限，永不触发）。
		if budget := s.budgetFor(p); budget.MaxRounds > 0 && res.Rounds > budget.MaxRounds {
			reason = "forced_final"
		}
		finish(reason, "", t.usage)
		s.maybeSummarize(sess.SessionID)
	default:
		finish("error", fmt.Sprintf("runtime engine: unexpected status %q", res.Status), t.usage)
	}
}

// rtGuide 一条待投递的 guide（持有至 Ack 幂等重投）。
type rtGuide struct {
	id    string
	text  string
	acked bool
}

// unackedGuides 未确认的 guide（轮末归队判据）。
func (t *rtTurn) unackedGuides() []rtGuide {
	var out []rtGuide
	for _, g := range t.guides {
		if !g.acked {
			out = append(out, g)
		}
	}
	return out
}

// newRuntimeLoop 装配 agentloop.Loop（每轮一 Loop：闭包携带本轮请求态与
// 激活 Profile）。
func (s *Service) newRuntimeLoop(t *rtTurn, p *profile.Profile, model rtchat.Model, sess *session.Session,
	uctx *UserContext, req *ChatRequest,
) (*agentloop.Loop, error) {
	pipe, err := s.buildRuntimePipeline(t, p)
	if err != nil {
		return nil, err
	}
	return agentloop.New(agentloop.Config{
		Model:            model,
		Tools:            pipe,
		Store:            s.rtCP,
		Emitter:          rtEmitter{t: t},
		DeltaSink:        t.onDelta,
		Budget:           s.budgetFor(p),
		System:           s.systemPromptText(s.sysBlocksFor(p)),
		ForceFinalPrompt: s.forceFinalPrompt(),
		OnEmitError: func(err error) {
			logx.Default().Warn("runtime engine emit failed", logx.ErrKey, err)
		},
		ApprovalGate: s.runtimeApprovalGate(t, sess, uctx),
		Control:      rtControl{t: t},
	})
}

// systemPromptText 系统提示拼接（agentloop.Config.System 单串形态；
// legacy 按块分条发送——两引擎的分块差异见 docs/round-ownership.md）。
func (s *Service) systemPromptText(blocks []llm.Message) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if strings.TrimSpace(b.Content) != "" {
			parts = append(parts, b.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// buildRuntimePipeline 注册表 → 工具施加管线（每轮构建：注册表快照 +
// Handler 闭包携带本轮 ToolContext；Profile toolset 过滤模型面——执行面
// 的硬边界在 checkConfirm 兜底）。
func (s *Service) buildRuntimePipeline(t *rtTurn, p *profile.Profile) (*pipeline.Pipeline, error) {
	defs := s.toolDefsFor(p)
	pts := make([]pipeline.Tool, 0, len(defs))
	for _, d := range defs {
		name := d.Function.Name
		pts = append(pts, pipeline.Tool{
			Name:        name,
			Description: d.Function.Description,
			Parameters:  d.Function.Parameters,
			// Safe=false：运维工具不声明幂等（副作用闸按最弱处理——结果未知
			// 须对账、不盲目重放）。NeedsApproval=true：**每个**工具都过宿主
			// 审批闸——permgate 三态判定（allow/ask/deny）在闸内执行，与
			// legacy runToolRound 的逐调用 checkConfirm 同位同判据。
			Safe: false, NeedsApproval: true,
			Handler: func(hctx context.Context, args []byte) (string, error) {
				return s.runtimeToolHandler(t, name, hctx, args)
			},
		})
	}
	// 每轮一个副作用闸实例（作用域 = 单轮串行施加，见 engine_store.go）；
	// 租约 60s：执行前闸内 Renew 一次即够（同 callID 无并发施加方）。
	return pipeline.New(newRTEffectStore(), 60*time.Second, pts)
}

// runtimeToolHandler 工具执行体：executeTool（不可绕过链 + 失败分类 +
// 截断）单源复用，元数据登记供 SSE 工具卡取用。
//
// 返回值口径：
//   - 成功：result+modelHint 回喂模型（legacy 持久化/回灌同词面）；
//   - 失败：错误上抛（pipeline 归类 Kind=failed 并包「未施加任何副作用」
//     前缀回喂），modelHint（toolfail 失败分类指引）随错误文本保留。
func (s *Service) runtimeToolHandler(t *rtTurn, name string, hctx context.Context, args []byte) (string, error) {
	start := time.Now()
	result, execErr, failPolicy, modelHint, _, readings := s.executeTool(hctx, name, json.RawMessage(args), t.tctx)
	t.meta[t.pendingCall] = rtCallMeta{
		result: result, execErr: execErr, failPolicy: failPolicy, readings: readings,
		duration: time.Since(start), argBytes: len(args),
	}
	// 失败也以文本回灌（legacy 同口径：result + toolfail 分类随附，轮不
	// 中断）——Handler 错误上抛会被副作用闸判「结果未知」，那是崩溃续跑
	// 语义，不是执行语义；执行成败由 meta 驱动 SSE（success/error_message）。
	_ = execErr
	return result + modelHint, nil
}

// runtimeApprovalGate 审批闸（agentloop ApprovalGate 接线）：permgate 三态
// 判定单源（checkConfirm——白/黑名单、三档规则、模式、会话钥匙、工具自报
// NeedsConfirm 融合），ask 分支由 checkConfirm 落挂起卡片 + SavePending，
// 这里补发 user_confirm SSE 后挂起（Run 返回 waiting_approval）。
func (s *Service) runtimeApprovalGate(t *rtTurn, sess *session.Session, uctx *UserContext) agentloop.ApprovalGateFunc {
	return func(ctx context.Context, sessionID string, call rtchat.ToolCall) (agentloop.Approval, error) {
		// ctx 死因（强杀/deadline）与会话取消标记：中止本轮（fail-closed）。
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if t.cancelled(ctx) {
			return "", errTurnAborted
		}
		tc := llm.ToolCall{ID: call.ID, Type: "function",
			Function: llm.FunctionCall{Name: call.Name, Arguments: call.Arguments}}
		verdict, confirmID, dec := s.checkConfirm(ctx, tc, sess, t.tctx)
		switch verdict {
		case verdictAllow:
			return agentloop.ApprovalApprove, nil
		case verdictDeny:
			// 规则留痕：SSE DeniedToolResultData 的 rule_id/reason（事件面
			// 只有 outcome=approval_denied，审计细节从这里配对）。
			t.denyMeta[call.ID] = rtDenyMeta{ruleID: dec.RuleID, reason: dec.Reason, name: call.Name}
			return agentloop.ApprovalDeny, nil
		default: // verdictAsk：挂起卡片已落库（askConfirm），这里发 SSE 卡。
			emit(t.out, Event{Type: EventUserConfirm, Data: map[string]any{
				"confirm_id": confirmID,
				"type":       "confirm_action",
				"level":      "normal",
				"tool":       call.Name,
				"arguments":  json.RawMessage(call.Arguments),
				"title":      "需要确认后执行",
				"message":    ConfirmPrompt(call.Name, call.Arguments),
				"options":    ConfirmOptions(),
				"scope":      confirmScope(tc, t.tctx),
				// 许可判定留痕（RuleID 结构化审计：哪条规则/哪一段问的）。
				"rule_id": dec.RuleID,
				"reason":  dec.Reason,
			}})
			return agentloop.ApprovalSuspend, nil
		}
	}
}

// rtEmitter agentloop 事件面 → SSE 事件映射。
//
//   - agent.tool_call → tool_call 卡创建（参数完整、副作用未施加）；
//   - agent.tool_result → tool_result 卡收口（成败/时长/失败分类取宿主
//     簿记——事件载荷只有 outcome/content）；
//   - agent.round_start → 回合簿记归档（思考/正文分段、用量兜底）；
//   - agent.session_status → 忽略（终态由 Result + cause 路由单源收敛，
//     避免事件与 finish 双写口径）。
type rtEmitter struct{ t *rtTurn }

// Publish 实现 agentloop.Emitter。
func (e rtEmitter) Publish(ctx context.Context, _, _ string, _ *uint64, typ, _ string, payload map[string]any) error {
	t := e.t
	switch typ {
	case agentloop.EventRoundStart:
		t.pushReasoning()
		if u, ok := payload["usage"].(map[string]any); ok {
			t.usage = usageFromAny(u) // 用量兜底（DeltaSink 缺报时）
		}
	case agentloop.EventToolCall:
		callID, _ := payload["call_id"].(string)
		name, _ := payload["tool"].(string)
		args, _ := payload["args"].(string)
		t.pendingCall = callID // Handler 配对锚点（执行前事件先于执行）
		t.callNames[callID] = name
		emit(t.out, Event{Type: EventToolCall, Data: map[string]any{
			"id": callID, "name": name, "arguments": json.RawMessage(args),
		}})
	case agentloop.EventToolResult:
		callID, _ := payload["call_id"].(string)
		name, _ := payload["tool"].(string)
		if name == "" {
			name = t.callNames[callID]
		}
		outcome, _ := payload["outcome"].(string)
		content, _ := payload["content"].(string)
		var data map[string]any
		switch outcome {
		case "approval_denied":
			d := t.denyMeta[callID]
			data = DeniedToolResultData(callID, name, content, d.ruleID, d.reason)
		case "budget_denied":
			data = DeniedToolResultData(callID, name, content, "budget", "回合额度已用尽")
		case "refused":
			// Profile 工具集隐藏的工具不在管线注册表（模型面已过滤）——脚本/
			// 幻觉仍请求时按「profile 拒绝」收口（与 legacy checkConfirm 的
			// 拒绝面同词形；未注册即拒是 pipeline 判据，这里补领域语义）。
			if t.p != nil && !t.s.toolAllowedByProfile(t.p, name) {
				data = DeniedToolResultData(callID, name, content, "",
					"profile toolset: "+name+" not allowed by agent profile")
				break
			}
			fallthrough
		default:
			if meta, ok := t.meta[callID]; ok {
				data = ToolResultData(callID, name, meta.readings.Display(name, meta.result), meta.execErr, meta.duration.Milliseconds())
				if meta.failPolicy != nil {
					data["failure"] = *meta.failPolicy
				}
			} else {
				// 无宿主簿记（未注册拒执行/幂等重放）：按 outcome 兜底。
				success := outcome == "applied" || outcome == "replayed"
				var err error
				if !success {
					err = errors.New(content)
				}
				data = ToolResultData(callID, name, content, err, 0)
			}
		}
		emit(t.out, Event{Type: EventToolResult, Data: data})
	case agentloop.EventSessionState:
		// 终答已成但取消标记已落：投影面跳过终答落库（legacy 在落库前判
		// 取消——正文不进历史，只留取消标记）。
		if status, _ := payload["status"].(string); status == contract.StatusSucceeded && t.cancelled(ctx) {
			t.skipFinal = true
		}
	}
	return nil
}

// onDelta 流式增量 → SSE（text/thinking/token_usage）并登记取消标记正文。
func (t *rtTurn) onDelta(_ context.Context, _ string, payload map[string]any) {
	kind, _ := payload["kind"].(string)
	text, _ := payload["text"].(string)
	switch kind {
	case string(rtchat.DeltaKindText):
		t.roundText += text
		emit(t.out, Event{Type: EventText, Data: map[string]any{"delta": text}})
	case string(rtchat.DeltaKindReasoning):
		t.reasoningCur += text
		emit(t.out, Event{Type: EventThinking, Data: map[string]any{"delta": text}})
	case string(rtchat.DeltaKindUsage):
		u, _ := payload["usage"].(map[string]any)
		t.usage = usageFromAny(u)
		emit(t.out, Event{Type: EventTokenUsage, Data: map[string]any{
			"prompt_tokens":     t.usage.PromptTokens,
			"completion_tokens": t.usage.CompletionTokens,
			"total_tokens":      t.usage.TotalTokens,
		}})
	}
}

// usageFromAny 用量载荷归一（进程内构造多为 int，JSON 反序列化为 float64）。
func usageFromAny(u map[string]any) llm.Usage {
	toI64 := func(v any) int64 {
		switch n := v.(type) {
		case int:
			return int64(n)
		case int32:
			return int64(n)
		case int64:
			return n
		case float64:
			return int64(n)
		}
		return 0
	}
	return llm.Usage{
		PromptTokens:     toI64(u["prompt_tokens"]),
		CompletionTokens: toI64(u["completion_tokens"]),
		TotalTokens:      toI64(u["total_tokens"]),
	}
}

// rtControl 会话控制面（agentloop.Control 接线）：
//   - 取消标记（会话行，跨副本可见）→ SignalCancel（安全点收敛 cancelled 终态）；
//   - guide 队列 → SignalQueue 注入（模型请求边界语义；持有至 Ack 幂等重投）；
//   - 跨副本 force 接管信箱 → 轮边界轮询：消费输入立即落库（接管不落失败
//     终态），并以本地 steer 信号收敛本轮（ctx 信号无法跨进程）。
type rtControl struct{ t *rtTurn }

// Poll 实现 agentloop.Control.Poll（安全点/入口前调用）。
func (c rtControl) Poll(ctx context.Context, sessionID string) ([]agentloop.Signal, error) {
	t := c.t
	var sigs []agentloop.Signal
	if t.cancelled(ctx) {
		sigs = append(sigs, agentloop.Signal{ID: "cancel-flag", Type: agentloop.SignalCancel})
	}
	// guide 排空入持有清单（新到的补进来；同 id 幂等重投至 Ack）。
	for _, g := range t.s.drainGuides(sessionID) {
		t.guides = append(t.guides, rtGuide{id: "guide_" + uidgen.UUIDWithHyphen(), text: g.Text})
	}
	for i := range t.guides {
		if !t.guides[i].acked {
			sigs = append(sigs, agentloop.Signal{
				ID: t.guides[i].id, Type: agentloop.SignalQueue,
				Content: guidePrefix + t.guides[i].text,
			})
		}
	}
	// 跨副本接管信箱：轮边界消费（steer 优先级与 legacy 循环顶一致——
	// 先于取消标记处理不了的场景由 agentloop 的 cancel 优先兜底）。
	if input, ok := t.s.takeSteerInput(sessionID); ok && input != "" {
		if _, err := t.s.sessions.AppendMessages(ctx, sessionID, []*session.Message{{
			MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "user", Content: input,
		}}); err != nil {
			logx.Default().Warn("persist steer takeover input failed",
				logx.ErrKey, err, "session", sessionID)
		}
		if t.steerFn != nil {
			t.steerFn() // 本地 steer 信号：下一次模型调用即收敛 steered 终态
		}
	}
	return sigs, nil
}

// Ack 实现 agentloop.Control.Ack（信号已进快照后调用）。
func (c rtControl) Ack(_ context.Context, sessionID string, ids []string) error {
	t := c.t
	var newly []string
	for i := range t.guides {
		if t.guides[i].acked {
			continue
		}
		for _, id := range ids {
			if t.guides[i].id == id {
				t.guides[i].acked = true
				newly = append(newly, t.guides[i].text)
				break
			}
		}
	}
	if len(newly) > 0 {
		// 与 legacy commitGuides 同位：模型消费确认 + guide 事件回执。
		t.s.commitGuides(sessionID)
		emit(t.out, Event{Type: EventSteered, Data: map[string]any{
			"mode": "guide", "inputs": newly, "session_id": sessionID}})
	}
	return nil
}
