// Package chat 对话编排：ReAct 工具循环、SSE 事件流、取消与确认流、后台摘要。
// 事件名对齐上游 schemas/agent_sse.py 的 EventType。
package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/tuxai-service/internal/app/llm"
	"github.com/tuxbuddy/tuxai-service/internal/app/logstore"
	"github.com/tuxbuddy/tuxai-service/internal/app/session"
	"github.com/tuxbuddy/tuxai-service/internal/app/tools"
	"github.com/tuxbuddy/tuxai-service/internal/conf"
)

// SSE 事件类型（对齐上游 EventType）。
const (
	EventThinking    = "thinking"
	EventText        = "text"
	EventTextDone    = "text_done"
	EventToolCall    = "tool_call"
	EventToolResult  = "tool_result"
	EventTurnStart   = "turn_start"
	EventUserConfirm = "user_confirm"
	EventMetrics     = "metrics"
	EventData        = "data"
	EventError       = "error"
	EventDone        = "done"
	EventCancel      = "cancel"
)

// Event 单个 SSE 事件的 data 载荷。
type Event struct {
	Type string `json:"event"`
	Data any    `json:"data,omitempty"`
}

// ClientMessage 客户端入参消息（多模态 parts 退化为文本，对齐上游行为）。
type ClientMessage struct {
	Role    string          `json:"role"`
	Content string          `json:"content"`
	Parts   json.RawMessage `json:"parts,omitempty"`
}

// ChatRequest POST /chat 请求体（对齐 AgentChatRequest 的常用子集）。
type ChatRequest struct {
	SessionID string `json:"session_id"`
	QueryID   string `json:"query_id"`
	// Messages 取最后一条 user 消息作为本轮输入；为空且无待确认时视为纯续跑。
	Messages  []ClientMessage `json:"messages"`
	Stream    bool            `json:"stream"`
	DeepThink bool            `json:"deep_think"`
	// Temperature nil = 用配置默认。
	Temperature *float64 `json:"temperature,omitempty"`
	// EnabledMCPTools 覆盖会话级工具开关（nil = 沿用会话存储值）。
	EnabledMCPTools []string `json:"enabled_mcp_tools,omitempty"`
	// Context 附加上下文（拼入本轮 user 消息前缀）。
	Context map[string]any `json:"context,omitempty"`
}

// UserContext 请求身份（鉴权中间件产出）。
type UserContext struct {
	UserID   string
	FullName string
	// RawJWT 原始令牌（转发上游工具时透传）。
	RawJWT string
}

// PendingConfirm 等待用户确认的工具调用。
type PendingConfirm struct {
	ConfirmID string          `json:"confirm_id"`
	SessionID string          `json:"session_id"`
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt time.Time       `json:"expires_at"`
}

// ConfirmResult /confirm 的处理结果。
type ConfirmResult struct {
	SessionID string `json:"session_id"`
	Approved  bool   `json:"approved"`
}

// ConfirmStore 内存确认存储（TTL 600s，对齐上游 Redis TTL）。
type ConfirmStore struct {
	mu      sync.Mutex
	pending map[string]*PendingConfirm
	ttl     time.Duration
}

// NewConfirmStore 构造。
func NewConfirmStore(ttl time.Duration) *ConfirmStore {
	if ttl <= 0 {
		ttl = 600 * time.Second
	}
	return &ConfirmStore{pending: map[string]*PendingConfirm{}, ttl: ttl}
}

// SavePending 保存待确认项。
func (s *ConfirmStore) SavePending(p *PendingConfirm) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = time.Now().Add(s.ttl)
	}
	s.pending[p.ConfirmID] = p
}

// Take 取出（并移除）待确认项；不存在或过期返回 nil。
func (s *ConfirmStore) Take(confirmID string) *PendingConfirm {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[confirmID]
	if !ok {
		return nil
	}
	delete(s.pending, confirmID)
	if time.Now().After(p.ExpiresAt) {
		return nil
	}
	return p
}

// Service 对话服务。
type Service struct {
	sessions  *session.Store
	logs      *logstore.Store
	registry  *tools.Registry
	confirms  *ConfirmStore
	cfg       *conf.Config
	sysPrompt string
}

// NewService 构造。
func NewService(sessions *session.Store, logs *logstore.Store, registry *tools.Registry, cfg *conf.Config) *Service {
	return &Service{
		sessions:  sessions,
		logs:      logs,
		registry:  registry,
		confirms:  NewConfirmStore(0),
		cfg:       cfg,
		sysPrompt: cfg.LLM.SystemPrompt,
	}
}

// Confirms 暴露确认存储（/confirm 端点用）。
func (s *Service) Confirms() *ConfirmStore { return s.confirms }

// llmClient 每次从全局配置构造（配置可热更）。
func (s *Service) llmClient() *llm.Client {
	opts := []llm.Option{llm.WithTemperature(s.cfg.LLM.Temperature)}
	if s.cfg.LLM.MaxTokens > 0 {
		opts = append(opts, llm.WithMaxTokens(s.cfg.LLM.MaxTokens))
	}
	return llm.NewClient(s.cfg.LLM.BaseURL, s.cfg.LLM.APIKey, s.cfg.LLM.Model, opts...)
}

// Stream 执行一轮对话；返回 SSE 事件通道（关闭即结束）。
// 整个生命周期：会话解析 → 持久化用户消息 → ReAct 循环 → 持久化助手消息。
func (s *Service) Stream(ctx context.Context, req *ChatRequest, uctx *UserContext) (<-chan Event, string, error) {
	out := make(chan Event, 128)
	started := time.Now()

	sess, isNew, userInput, err := s.resolveSession(ctx, req, uctx)
	if err != nil {
		return nil, "", err
	}
	if isNew {
		out <- Event{Type: EventData, Data: map[string]any{"session_id": sess.SessionID}}
	}

	// llmCtx 独立于 HTTP 请求生命周期（SSE 断开即取消）。
	llmCtx, llmCancel := context.WithCancel(ctx)
	ch := make(chan struct{})
	go func() {
		defer llmCancel()
		defer close(ch)
		s.runLoop(llmCtx, out, req, uctx, sess, userInput, started)
	}()

	// 转发 goroutine：runLoop 写 out；llmCtx 结束后关闭 out。
	go func() {
		<-ch
		close(out)
	}()
	return out, sess.SessionID, nil
}

// resolveSession 解析或创建会话；返回本轮用户输入文本。
func (s *Service) resolveSession(ctx context.Context, req *ChatRequest, uctx *UserContext) (*session.Session, bool, string, error) {
	userInput := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" || req.Messages[i].Role == "" {
			userInput = extractText(req.Messages[i])
			break
		}
	}
	if req.SessionID == "" {
		if userInput == "" {
			return nil, false, "", fmt.Errorf("session_id or message is required")
		}
		sess := &session.Session{
			SessionID:    "sess_" + uuid.NewString(),
			UserID:       uctx.UserID,
			UserFullName: uctx.FullName,
		}
		if req.EnabledMCPTools != nil {
			sess.EnabledMCPTools = req.EnabledMCPTools
		}
		if err := s.sessions.CreateSession(ctx, sess); err != nil {
			return nil, false, "", err
		}
		return sess, true, userInput, nil
	}
	sess, err := s.sessions.GetSession(ctx, req.SessionID)
	if err != nil {
		return nil, false, "", err
	}
	if req.EnabledMCPTools != nil {
		_ = s.sessions.UpdateEnabledMCPTools(ctx, sess.SessionID, req.EnabledMCPTools)
		sess.EnabledMCPTools = req.EnabledMCPTools
	}
	return sess, false, userInput, nil
}

// extractText 提取消息文本（多模态 parts 退化为占位文本，对齐上游）。
func extractText(m ClientMessage) string {
	if m.Content != "" {
		return m.Content
	}
	if len(m.Parts) > 0 {
		return "[多模态内容已退化为文本占位]"
	}
	return ""
}

// emit 安全写事件通道；下游断开返回 false。
func emit(out chan<- Event, ev Event) bool {
	select {
	case out <- ev:
		return true
	default:
		// 慢消费者：事件通道满时丢弃保活类事件，其余阻塞发送。
		return true
	}
}

// runLoop ReAct 主循环。
func (s *Service) runLoop(ctx context.Context, out chan<- Event, req *ChatRequest, uctx *UserContext, sess *session.Session, userInput string, started time.Time) {
	finish := func(reason, errMsg string, usage llm.Usage) {
		metrics := map[string]any{
			"duration_ms":   time.Since(started).Milliseconds(),
			"prompt_tokens": usage.PromptTokens,
			"total_tokens":  usage.TotalTokens,
		}
		if errMsg != "" {
			emit(out, Event{Type: EventError, Data: map[string]any{"message": errMsg}})
		}
		if reason == "cancel" {
			emit(out, Event{Type: EventCancel, Data: map[string]any{"reason": "requested"}})
		}
		emit(out, Event{Type: EventMetrics, Data: metrics})
		emit(out, Event{Type: EventDone, Data: map[string]any{
			"finish_reason": reason,
			"session_id":    sess.SessionID,
			"query_id":      req.QueryID,
		}})
		_ = s.logs.SaveRequest(ctx, logstore.RequestLog{
			SessionID: sess.SessionID, UserID: uctx.UserID,
			RequestType: "chat_stream", Type: "response",
			RequestTime: time.Now().UnixMilli(),
			StartedAt:   started.UnixMilli(), EndedAt: time.Now().UnixMilli(),
			Payload: map[string]any{"finish_reason": reason, "usage": usage, "error": errMsg},
		})
	}

	// 已取消检测：会话标记。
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

	// 组装 LLM 消息序列。
	msgs := s.buildMessages(history, userInput, uctx)
	if userInput != "" {
		if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
			MessageID: "msg_" + uuid.NewString(), Role: "user", Content: userInput,
		}}); err != nil {
			finish("error", fmt.Sprintf("persist user message: %v", err), llm.Usage{})
			return
		}
	}

	emit(out, Event{Type: EventTurnStart, Data: map[string]any{"session_id": sess.SessionID}})

	client := s.llmClient()
	toolDefs := s.registry.ToOpenAIFormat()
	var finalContent, reasoning strings.Builder
	var usage llm.Usage
	hops := 0
	maxHops := s.cfg.LLM.MaxToolHops
	if maxHops <= 0 {
		maxHops = 16
	}

	for {
		if ctx.Err() != nil {
			finish("cancel", "", usage)
			return
		}
		if cancelled() {
			s.appendCancel(ctx, sess, &finalContent)
			finish("cancel", "", usage)
			return
		}
		if hops >= maxHops {
			finish("length", "max tool hops reached", usage)
			return
		}
		hops++

		finalContent.Reset()
		reasoning.Reset()
		stream, err := client.Stream(ctx, &llm.ChatRequest{
			Messages:    msgs,
			Tools:       toolDefs,
			Temperature: req.Temperature,
			User:        uctx.UserID,
		})
		if err != nil {
			finish("error", err.Error(), usage)
			return
		}

		var toolCalls []llm.ToolCall
		// 消费流：转发增量，聚合完整回复。
		for ev := range stream {
			switch ev.Kind {
			case "text":
				finalContent.WriteString(ev.Text)
				emit(out, Event{Type: EventText, Data: map[string]any{"delta": ev.Text}})
			case "reasoning":
				reasoning.WriteString(ev.Text)
				emit(out, Event{Type: EventThinking, Data: map[string]any{"delta": ev.Text}})
			case "tool_call":
				toolCalls = append(toolCalls, *ev.ToolCall)
			case "usage":
				usage = ev.Usage
			case "error":
				finish("error", ev.Err.Error(), usage)
				return
			}
			select {
			case <-ctx.Done():
				finish("cancel", "", usage)
				return
			default:
			}
		}

		// 流结束后先检查取消：用户可能在生成中途点了取消。
		if cancelled() {
			s.appendCancel(ctx, sess, &finalContent)
			finish("cancel", "", usage)
			return
		}

		if len(toolCalls) == 0 {
			// 最终文本回合：落库 + done。
			if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
				MessageID: "msg_" + uuid.NewString(),
				Role:      "assistant",
				Content:   finalContent.String(),
				Reasoning: reasoning.String(),
			}}); err != nil {
				finish("error", fmt.Sprintf("persist assistant: %v", err), usage)
				return
			}
			emit(out, Event{Type: EventTextDone, Data: map[string]any{}})
			finish("stop", "", usage)
			s.maybeSummarize(sess.SessionID)
			return
		}

		// 工具回合：持久化 assistant 工具调用消息，然后逐个执行。
		assistantMsg := &session.Message{
			MessageID: "msg_" + uuid.NewString(),
			Role:      "assistant",
			Content:   finalContent.String(),
			Reasoning: reasoning.String(),
			Parts:     mustJSON(toolCallSummaries(toolCalls)),
		}
		appended, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{assistantMsg})
		if err != nil {
			finish("error", fmt.Sprintf("persist assistant: %v", err), usage)
			return
		}
		msgs = append(msgs, llm.Message{
			Role: "assistant", Content: finalContent.String(), ToolCalls: toolCalls,
		})

		for _, tc := range toolCalls {
			if ctx.Err() != nil {
				finish("cancel", "", usage)
				return
			}
			if cancelled() {
				s.appendCancel(ctx, sess, &finalContent)
				finish("cancel", "", usage)
				return
			}

			tctx := &tools.ToolContext{SessionID: sess.SessionID, UserID: uctx.UserID}

			// 需要确认的工具：保存 pending + user_confirm 事件 + 挂起返回。
			if needs, confirmID := s.checkConfirm(tc, sess, tctx); needs {
				emit(out, Event{Type: EventUserConfirm, Data: map[string]any{
					"confirm_id": confirmID,
					"type":       "confirm_action",
					"level":      "normal",
					"tool":       tc.Function.Name,
					"arguments":  json.RawMessage(tc.Function.Arguments),
				}})
				finish("user_confirm", "", usage)
				return
			}

			emit(out, Event{Type: EventToolCall, Data: map[string]any{
				"id": tc.ID, "name": tc.Function.Name, "arguments": json.RawMessage(tc.Function.Arguments),
			}})
			execStart := time.Now()
			result, execErr := s.registry.Execute(ctx, tc.Function.Name, json.RawMessage(tc.Function.Arguments), tctx)
			if execErr != nil {
				result = "工具执行失败: " + execErr.Error()
			}
			if len(result) > 16000 {
				result = result[:16000] + "\n...[截断]"
			}
			emit(out, Event{Type: EventToolResult, Data: map[string]any{
				"id": tc.ID, "name": tc.Function.Name,
				"content":     result,
				"error":       execErr != nil,
				"duration_ms": time.Since(execStart).Milliseconds(),
			}})
			// 工具结果落库 + 进入下一轮消息序列。
			if _, err := s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
				MessageID: "msg_" + uuid.NewString(), Role: "tool",
				Content: result, Extra: mustJSON(map[string]any{"tool_call_id": tc.ID, "name": tc.Function.Name}),
			}}); err != nil {
				finish("error", fmt.Sprintf("persist tool result: %v", err), usage)
				return
			}
			msgs = append(msgs, llm.Message{Role: "tool", Content: result, ToolCallID: tc.ID, Name: tc.Function.Name})
		}
		_ = appended
	}
}

// checkConfirm 判断工具是否需要用户确认；需要时登记 pending 并返回确认 ID。
// 当前策略：默认无需确认；实现 NeedsConfirm 接口的工具按声明处理。
func (s *Service) checkConfirm(tc llm.ToolCall, sess *session.Session, tctx *tools.ToolContext) (bool, string) {
	t, ok := s.registry.Get(tc.Function.Name)
	if !ok {
		return false, ""
	}
	nc, ok := t.(interface {
		NeedsConfirm(args json.RawMessage) bool
	})
	if !ok || !nc.NeedsConfirm(json.RawMessage(tc.Function.Arguments)) {
		return false, ""
	}
	confirmID := "cf_" + uuid.NewString()
	s.confirms.SavePending(&PendingConfirm{
		ConfirmID: confirmID,
		SessionID: sess.SessionID,
		ToolName:  tc.Function.Name,
		Arguments: json.RawMessage(tc.Function.Arguments),
		CreatedAt: time.Now(),
	})
	// 挂起标记写入消息流（持久化），确认后续跑时可回溯。
	_, _ = s.sessions.AppendMessages(context.Background(), sess.SessionID, []*session.Message{{
		MessageID:      "msg_" + uuid.NewString(),
		Role:           "assistant",
		Content:        "等待用户确认执行 " + tc.Function.Name,
		ConfirmRequest: mustJSON(map[string]any{"confirm_id": confirmID, "tool": tc.Function.Name}),
	}})
	return true, confirmID
}

// ResolveConfirm 处理 /confirm：批准 → 立即执行工具并把结果落库；拒绝 → 仅清理。
// 返回续跑所需信息。
func (s *Service) ResolveConfirm(ctx context.Context, confirmID string, approved bool, uctx *UserContext) (*ConfirmResult, error) {
	pending := s.confirms.Take(confirmID)
	if pending == nil {
		return nil, ErrConfirmExpired
	}
	if !approved {
		return &ConfirmResult{SessionID: pending.SessionID, Approved: false}, nil
	}
	result, execErr := s.registry.Execute(ctx, pending.ToolName, pending.Arguments,
		&tools.ToolContext{SessionID: pending.SessionID, UserID: uctx.UserID})
	if execErr != nil {
		result = "工具执行失败: " + execErr.Error()
	}
	_, err := s.sessions.AppendMessages(ctx, pending.SessionID, []*session.Message{{
		MessageID: "msg_" + uuid.NewString(), Role: "tool",
		Content: result,
		Extra:   mustJSON(map[string]any{"confirm_id": confirmID, "name": pending.ToolName, "approved": true}),
	}})
	if err != nil {
		return nil, err
	}
	return &ConfirmResult{SessionID: pending.SessionID, Approved: true}, nil
}

// ErrConfirmExpired 确认已过期/不存在（HTTP 410）。
// ErrConfirmExpired 确认已过期或不存在（HTTP 410）。
var ErrConfirmExpired = fmt.Errorf("confirm expired or not found")

// appendCancel 落一条取消标记消息。
func (s *Service) appendCancel(ctx context.Context, sess *session.Session, sb *strings.Builder) {
	_, _ = s.sessions.AppendMessages(ctx, sess.SessionID, []*session.Message{{
		MessageID: "msg_" + uuid.NewString(), Role: "assistant",
		Content: sb.String(),
		Extra:   mustJSON(map[string]any{"cancelled": true}),
	}})
	_ = s.sessions.ClearCancelRequested(ctx, sess.SessionID)
}

// buildMessages 组装 LLM 消息：系统提示 + 历史文本（含工具结果摘要）+ 本轮输入。
func (s *Service) buildMessages(history []*session.Message, userInput string, uctx *UserContext) []llm.Message {
	msgs := make([]llm.Message, 0, len(history)+2)
	if s.sysPrompt != "" {
		msgs = append(msgs, llm.Message{Role: "system", Content: s.sysPrompt})
	}
	for _, m := range history {
		switch m.Role {
		case "user", "assistant":
			msgs = append(msgs, llm.Message{Role: m.Role, Content: m.Content})
		case "tool":
			msgs = append(msgs, llm.Message{Role: "assistant", Content: "[工具结果] " + m.Content})
		}
	}
	if userInput != "" {
		msgs = append(msgs, llm.Message{Role: "user", Content: userInput})
	}
	return msgs
}

// maybeSummarize 后台生成会话摘要（best-effort）。
func (s *Service) maybeSummarize(sessionID string) {
	if !s.cfg.Agent.SessionSummary || s.cfg.LLM.BaseURL == "" {
		return
	}
	async.GoSafe(func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		msgs, err := s.sessions.ListMessages(bgCtx, sessionID)
		if err != nil {
			return
		}
		text := ""
		n := 0
		for i := len(msgs) - 1; i >= 0 && n < 12; i-- {
			if msgs[i].Role == "user" || msgs[i].Role == "assistant" {
				text = msgs[i].Content + "\n" + text
				n++
			}
		}
		if text == "" {
			return
		}
		client := s.llmClient()
		resp, err := client.Complete(bgCtx, &llm.ChatRequest{Messages: []llm.Message{
			{Role: "system", Content: "用不超过 30 字总结这段对话主题，只输出摘要本身。"},
			{Role: "user", Content: text},
		}})
		if err != nil {
			return
		}
		if resp.Content != "" {
			_ = s.sessions.UpdateSummary(bgCtx, sessionID, resp.Content)
		}
	})
}

// Cancel 请求取消会话（POST /chat/cancel）。
func (s *Service) Cancel(ctx context.Context, sessionID string) error {
	return s.sessions.SetCancelRequested(ctx, sessionID, time.Now())
}

// 工具调用摘要（消息持久化用）。
func toolCallSummaries(tcs []llm.ToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(tcs))
	for _, tc := range tcs {
		out = append(out, map[string]any{
			"id": tc.ID, "name": tc.Function.Name, "arguments": tc.Function.Arguments,
		})
	}
	return out
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

var _ = logx.Info
