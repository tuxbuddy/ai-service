// Package chat 的 SSE 事件协议定义（事件名对齐上游 schemas/agent_sse.py 的 EventType）。
package chat

import (
	"encoding/json"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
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
	EventStalled     = "stalled"
	// EventTokenUsage token 用量增量（前端只做展示，不参与对话状态机）。
	EventTokenUsage = "token_usage"
	EventSteered    = "steered"
)

// Event 单个 SSE 事件的 data 载荷。
type Event struct {
	Type string `json:"event"`
	Data any    `json:"data,omitempty"`
}

// TerminalEvent 构造 done 终态事件——finish_reason/session_id/query_id
// 三字段口径单源（此前 runLoop finish、过期锚点路径等处手写靠人工同步）。
func TerminalEvent(reason, sessionID, queryID string) Event {
	return Event{Type: EventDone, Data: map[string]any{
		"finish_reason": reason, "session_id": sessionID, "query_id": queryID}}
}

// MetricsEvent 构造轮耗时/用量指标事件（零值 usage 即纯耗时形态）。
func MetricsEvent(duration time.Duration, usage llm.Usage) Event {
	return Event{Type: EventMetrics, Data: map[string]any{
		"duration_ms":   duration.Milliseconds(),
		"prompt_tokens": usage.PromptTokens,
		"total_tokens":  usage.TotalTokens,
	}}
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
	Messages []ClientMessage `json:"messages"`
	// Stream 流式开关；指针形缺失时默认 true（对齐上游 stream=True 语义）。
	Stream    *bool `json:"stream,omitempty"`
	DeepThink bool  `json:"deep_think"`
	// Temperature nil = 用配置默认。
	Temperature *float64 `json:"temperature,omitempty"`
	// EnabledMCPTools 覆盖会话级工具开关（nil = 沿用会话存储值）。
	EnabledMCPTools []string `json:"enabled_mcp_tools,omitempty"`
	// Context 附加上下文（拼入本轮 user 消息前缀）。
	Context map[string]any `json:"context,omitempty"`
	// Model 显式指定模型（registry exact→prefix 解析）；空 = deep_think 偏好。
	Model string `json:"model,omitempty"`
	// ProjectID 控制台当前项目（部门）ID；工具默认按它做项目作用域查询。
	ProjectID string `json:"project_id,omitempty"`
	// PageName / PageData 页面技能上下文（前端当前页注入）。
	PageName string          `json:"page_name,omitempty"`
	PageData json.RawMessage `json:"page_data,omitempty"`
	// EnableRetrieval 预留（服务端无 RAG，恒忽略）。
	EnableRetrieval bool `json:"enable_retrieval,omitempty"`
}

// StreamEnabled 流式开关：字段缺失（nil）默认 true，对齐上游。
func (r *ChatRequest) StreamEnabled() bool {
	return r.Stream == nil || *r.Stream
}

// UserContext 请求身份（鉴权中间件产出）。
type UserContext struct {
	UserID   string
	FullName string
	// RawJWT 原始令牌（转发上游工具时透传）。
	RawJWT string
	// MachineIP 客户端来源 IP（记忆归属 / 诊断目标默认值）。
	MachineIP string
}

// emit 写事件通道（背压安全：阻塞直到下游取走）。
// runLoop 运行在独立 goroutine，SSE writer 持续排空通道；下游断开会取消
// llmCtx，循环的取消检查点收敛退出——此处不需要也不应该静默丢事件
// （此前 select+default 全类型即丢且恒返回 true：注释承诺保活豁免、实现
// 全丢，大 tool_result / 密集 delta 下文本帧无声丢失）。
func emit(out chan<- Event, ev Event) {
	out <- ev
}
