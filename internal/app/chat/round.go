// round.go — runLoop 的回合级拆件：模型单调用（chatRound）与工具回合执行
// （runToolRound）。主循环（service.go）只留终态路由与消息序列编排。
package chat

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	rtchat "github.com/yi-nology/goagent-runtime/chat"

	"github.com/oagentkit/agent/roundguard"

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
			s.appendCancel(ctx, sess, finalContent)
			finish("cancel", "", usage)
			return toolRoundStop, roundguard.Observation{}
		}

		tctx := &tools.ToolContext{SessionID: sess.SessionID, UserID: uctx.UserID, RawJWT: uctx.RawJWT,
			MachineIP: uctx.MachineIP, ProjectID: req.ProjectID}

		// 需要确认的工具：保存 pending + user_confirm 事件 + 挂起返回。
		if needs, confirmID := s.checkConfirm(tc, sess, tctx); needs {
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
			}})
			finish("user_confirm", "", usage)
			return toolRoundStop, roundguard.Observation{}
		}

		emit(out, Event{Type: EventToolCall, Data: map[string]any{
			"id": tc.ID, "name": tc.Function.Name, "arguments": json.RawMessage(tc.Function.Arguments),
		}})
		result, execErr, failPolicy, modelHint, duration := s.executeTool(ctx, tc.Function.Name,
			json.RawMessage(tc.Function.Arguments), tctx)
		anyFailed = anyFailed || execErr != nil
		toolResultData := map[string]any{
			"id": tc.ID, "name": tc.Function.Name,
			"content":     result,
			"error":       execErr != nil,
			"duration_ms": duration.Milliseconds(),
		}
		if failPolicy != nil {
			toolResultData["failure"] = *failPolicy
		}
		emit(out, Event{Type: EventToolResult, Data: toolResultData})
		// 工具结果落库（result+modelHint：回放时模型同样看到失败分类）
		// + 进入下一轮消息序列。
		if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
			MessageID: "msg_" + uuid.NewString(), Role: "tool",
			Content: result + modelHint,
			Extra:   mustJSON(map[string]any{"tool_call_id": tc.ID, "name": tc.Function.Name}),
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
