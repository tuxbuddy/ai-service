// round.go — runLoop 的回合级拆件：模型单调用（chatRound）与工具回合执行
// （runToolRound）。主循环（service.go）只留终态路由与消息序列编排。
package chat

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/oekit/authx/uidgen"
	rtchat "github.com/yi-nology/goagent-runtime/chat"

	"github.com/oagentkit/agent/roundguard"
	"github.com/oagentkit/guardx/toolfail"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// chatRound 执行一次模型调用：runtime chat.Model 单调用 + OnDelta 旁路增量
// （文本/思考/用量写回调用方缓冲并转发事件）。ctx 死因（steer/deadline/取消）
// 由调用方在返回后统一路由——这里不解释取消语义。
func (s *Service) chatRound(ctx context.Context, out chan<- Event, model rtchat.Model,
	msgs []llm.Message, toolDefs []llm.ToolDef,
	finalContent, reasoning *strings.Builder, usage *llm.Usage,
) (rtchat.ChatResponse, error) {
	return model.Chat(ctx, rtchat.ChatRequest{
		Messages: llm.ToRuntimeMessages(msgs),
		Tools:    llm.ToRuntimeTools(toolDefs),
		OnDelta: func(d rtchat.Delta) {
			switch d.Kind {
			case rtchat.DeltaKindText:
				finalContent.WriteString(d.Text)
				emit(out, Event{Type: EventText, Data: map[string]any{"delta": d.Text}})
			case "reasoning":
				reasoning.WriteString(d.Text)
				emit(out, Event{Type: EventThinking, Data: map[string]any{"delta": d.Text}})
			case rtchat.DeltaKindUsage:
				if d.Usage != nil {
					*usage = llm.Usage{
						PromptTokens:     int64(d.Usage.PromptTokens),
						CompletionTokens: int64(d.Usage.CompletionTokens),
						TotalTokens:      int64(d.Usage.TotalTokens),
					}
					emit(out, Event{Type: EventTokenUsage, Data: map[string]any{
						"prompt_tokens":     usage.PromptTokens,
						"completion_tokens": usage.CompletionTokens,
						"total_tokens":      usage.TotalTokens,
					}})
				}
			}
		},
	})
}

// toolRoundOutcome 是 runToolRound 的控制流结果。
type toolRoundOutcome int

const (
	toolRoundNext toolRoundOutcome = iota // 回合完成，主循环继续
	toolRoundStop                         // 终态已收口（confirm/取消/落库失败），主循环直接返回
)

// deniedObservation 许可拒绝的回灌文案：「副作用未施加」的观察走
// guardx/toolfail 单源（v0.32.0 起的冻结措辞——防模型误读为已执行），
// 规则/原因作为审计后缀保留。策略拒绝是准入闸判「不获准」的确定性结果，
// 不是执行失败。
func deniedObservation(ruleID, reason string) string {
	// 未注册工具的结构化纠正建议原样回喂（issue #11 判据2）：再包一层
	// 「未施加」观察会把 JSON 淹掉，模型就读不出 candidates 了。
	if ruleID == ruleUnknownTool {
		return reason
	}
	obs := toolfail.Observation(toolfail.NotAppliedApprovalDenied)
	detail := strings.Trim(strings.TrimSpace(ruleID+"："+reason), "：")
	if detail == "" {
		return obs
	}
	return obs + "（" + detail + "）"
}

// runToolRound 执行一轮工具调用：确认门 → executeTool → 事件 → 落库 → 回灌
// 消息序列。推进 meter 计数、追加 msgsPtr，并返回本回合的观察（下一轮
// roundguard Decide 的输入）。
func (s *Service) runToolRound(ctx context.Context, out chan<- Event,
	req *ChatRequest, uctx *UserContext, sess *session.Session,
	msgsPtr *[]llm.Message, finalContent *strings.Builder,
	finish func(reason, errMsg string, usage llm.Usage),
	cancelled func() bool, usage llm.Usage,
	meter *roundguard.Meter, toolCalls []llm.ToolCall,
) (toolRoundOutcome, roundguard.Observation) {
	meter.Round()
	anyFailed := false
	fpHash := sha1.New()
	normHash := sha1.New()
	for _, tc := range toolCalls {
		meter.Tool(tc.Function.Name)
		fpHash.Write([]byte(tc.Function.Name + "|" + tc.Function.Arguments + "|"))
		normHash.Write([]byte(tc.Function.Name + "|"))
		if ctx.Err() != nil {
			finish("cancel", "", usage)
			return toolRoundStop, roundguard.Observation{}
		}
		if cancelled() {
			s.appendCancel(ctx, sess, finalContent.String())
			finish("cancel", "", usage)
			return toolRoundStop, roundguard.Observation{}
		}

		tctx := &tools.ToolContext{SessionID: sess.SessionID, UserID: uctx.UserID, RawJWT: uctx.RawJWT,
			MachineIP: uctx.MachineIP, ProjectID: req.ProjectID}

		// 许可判定三态（guardx/permgate 单源：白/黑名单、三档规则、模式、
		// 会话钥匙 + 工具自报 NeedsConfirm→AlwaysAsk 融合）。
		verdict, confirmID, dec := s.checkConfirm(ctx, tc, sess, tctx)
		switch verdict {
		case verdictAsk:
			emit(out, Event{Type: EventUserConfirm, Data: map[string]any{
				"confirm_id": confirmID,
				"type":       "confirm_action",
				"level":      "normal",
				"tool":       tc.Function.Name,
				"arguments":  json.RawMessage(tc.Function.Arguments),
				// 控制台确认卡片直接渲染 message + options；缺这两项时前端只剩空卡片。
				"title":   "需要确认后执行",
				"message": ConfirmPrompt(tc.Function.Name, tc.Function.Arguments),
				"options": ConfirmOptions(),
				// 影响范围：确认卡在"允许执行"前必须显示落到哪台机器/哪个项目。
				"scope":        confirmScope(tc, tctx),
				"multi_select": false,
				// 许可判定留痕（RuleID 结构化审计：哪条规则/哪一段问的）。
				"rule_id": dec.RuleID,
				"reason":  dec.Reason,
			}})
			finish("user_confirm", "", usage)
			return toolRoundStop, roundguard.Observation{}
		case verdictDeny:
			// 策略拒绝：不执行，回灌拒绝观察给模型（跳过该调用继续本回合）。
			// 策略拒绝是确定性结果而非执行失败——不置 Failed（不触发错误螺旋）。
			denyMsg := deniedObservation(dec.RuleID, dec.Reason)
			emit(out, Event{Type: EventToolResult, Data: DeniedToolResultData(
				tc.ID, tc.Function.Name, denyMsg, dec.RuleID, dec.Reason)})
			// 工具元数据落库（issue #13）：拒绝未执行 → duration 0，字段仍非 null。
			if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
				MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "tool",
				Content: denyMsg,
				Extra: mustJSON(ToolMeta{
					ToolCallID: tc.ID, Name: tc.Function.Name, Denied: true,
					ArgBytes: len(tc.Function.Arguments), ResultBytes: len(denyMsg),
				}),
			}}); err != nil {
				finish("error", "persist tool denial: "+err.Error(), usage)
				return toolRoundStop, roundguard.Observation{}
			}
			*msgsPtr = append(*msgsPtr, llm.Message{Role: "tool", Content: denyMsg, ToolCallID: tc.ID, Name: tc.Function.Name})
			continue
		}

		emit(out, Event{Type: EventToolCall, Data: map[string]any{
			"id": tc.ID, "name": tc.Function.Name, "arguments": json.RawMessage(tc.Function.Arguments),
		}})
		result, execErr, failPolicy, modelHint, duration, readings := s.executeTool(ctx, tc.Function.Name,
			json.RawMessage(tc.Function.Arguments), tctx)
		anyFailed = anyFailed || execErr != nil
		toolResultData := ToolResultData(tc.ID, tc.Function.Name, readings.Display(tc.Function.Name, result), execErr, duration.Milliseconds())
		if failPolicy != nil {
			toolResultData["failure"] = *failPolicy
		}
		emit(out, Event{Type: EventToolResult, Data: toolResultData})
		// 工具结果落库（result+modelHint：回放时模型同样看到失败分类）
		// + 进入下一轮消息序列。name/duration_ms/字节数/失败分类一并落
		//（issue #13：会话详情要能直接做工具耗时归因）。
		content := result + modelHint
		if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
			MessageID: "msg_" + uidgen.UUIDWithHyphen(), Role: "tool",
			Content: content,
			Extra: mustJSON(ToolMeta{
				ToolCallID: tc.ID, Name: tc.Function.Name,
				DurationMs: duration.Milliseconds(), ArgBytes: len(tc.Function.Arguments), Readings: readings,
				ResultBytes: len(content), ErrorClass: errorClassOf(execErr),
			}),
		}}); err != nil {
			finish("error", "persist tool result: "+err.Error(), usage)
			return toolRoundStop, roundguard.Observation{}
		}
		*msgsPtr = append(*msgsPtr, llm.Message{Role: "tool", Content: result + modelHint, ToolCallID: tc.ID, Name: tc.Function.Name})
	}
	return toolRoundNext, roundguard.Observation{
		Fingerprint: hex.EncodeToString(fpHash.Sum(nil)),
		Normalized:  hex.EncodeToString(normHash.Sum(nil)),
		Tools:       len(toolCalls),
		Failed:      anyFailed,
	}
}
