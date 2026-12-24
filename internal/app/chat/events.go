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
	// EventRetrieval 知识库检索过程（status=found + count）；EventCitation 单条命中来源。
	EventRetrieval = "retrieval"
	EventCitation  = "citation"
)

// Event 单个 SSE 事件的 data 载荷。
type Event struct {
	Type string `json:"event"`
	Data any    `json:"data,omitempty"`
	// ID SSE id 帧内容（"{turnID}:{seq}"，issue #47 断线续传）。由续传
	// 日志在 broker 泵里统一回填；json:"-"——id 走 SSE id: 字段，不进 data。
	ID string `json:"-"`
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

// ToolResultData 构造 tool_result 事件载荷。
//
// 字段新旧并存是有意为之：
//   - tool_call_id / result / success 是控制台现行契约（合并工具卡、判成败）；
//   - id / content / error(bool) 保留给历史版本与消息回放路径。
//
// 2026-12 前只有后一组字段，前端按前一组取值拿到全 undefined，
// 结果每张工具卡都渲染成红叉 "false"——两套名字必须同时输出。
func ToolResultData(callID, name, result string, execErr error, durationMs int64) map[string]any {
	data := map[string]any{
		"tool_call_id": callID,
		"id":           callID,
		"name":         name,
		"success":      execErr == nil,
		"result":       result,
		"content":      result,
		"error":        execErr != nil,
		"duration_ms":  durationMs,
	}
	if execErr != nil {
		// error 保持布尔（老前端按 bool 判），可读原因单独放 error_message。
		data["error_message"] = execErr.Error()
	}
	return data
}

// DeniedToolResultData 策略拒绝的工具结果：没有执行，也不算执行失败，
// 但必须让卡片显示"被拒绝"而不是"执行中"。
func DeniedToolResultData(callID, name, message, ruleID, reason string) map[string]any {
	return map[string]any{
		"tool_call_id":  callID,
		"id":            callID,
		"name":          name,
		"success":       false,
		"denied":        true,
		"result":        message,
		"content":       message,
		"error":         true,
		"error_message": "工具调用被许可策略拒绝",
		"rule_id":       ruleID,
		"reason":        reason,
	}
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
	// Profile Agent Profile 绑定/改绑（issue #4；空 = 沿用会话现绑定）。
	// 首问携带即绑定到会话；后续携带即改绑。不存在的 Profile 拒收（fail-fast）。
	Profile string `json:"profile,omitempty"`
	// EnableRetrieval 是否检索本地知识库（命中会以 retrieval/citation 事件回传并注入本轮输入）。
	EnableRetrieval bool `json:"enable_retrieval,omitempty"`
	// AttachmentIDs 本轮引用的附件 ID（/attachments 上传后返回）；正文只进 LLM 输入。
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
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
