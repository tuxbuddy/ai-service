// Package llm OpenAI 兼容推理客户端：SSE 流式 + tool calls。
// 对齐上游 LLMClientFactory 的语义：base_url/model/api_key 可配，
// 温度/max_tokens 可选，超时保护长流。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/pkg/sse"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
)

const (
	// llmErrorBodyLimit 上游错误响应体读取上限（错误文案只需状态码与短错误体）。
	llmErrorBodyLimit = 4096
	// maxNonStreamResponseBytes 非流式响应体上限（8MiB，远大于正常对话/工具参数）。
	maxNonStreamResponseBytes = 8 << 20
)

// Message 对话消息。ToolCalls 非空表示 assistant 发起的工具调用；
// Role=tool 时 ToolCallID 必填。
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Reasoning  string     `json:"-"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Name 仅 role=tool 时个别上游需要（工具名）。
	Name string `json:"name,omitempty"`
}

// ToolCall assistant 发起的函数调用。
type ToolCall struct {
	// ID 上游生成（流式增量合并后完整）。
	ID string `json:"id"`
	// Type 恒为 "function"。
	Type string `json:"type"`
	// Function.Name / Function.Arguments（JSON 字符串，流式增量合并）。
	Function FunctionCall `json:"function"`
}

// FunctionCall 函数名 + JSON 参数串。
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolDef OpenAI tools 定义。
type ToolDef struct {
	Type     string      `json:"type"` // "function"
	Function ToolDefFunc `json:"function"`
}

// ToolDefFunc 函数 schema。
type ToolDefFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ChatRequest 单次对话请求。
type ChatRequest struct {
	Messages    []Message
	Tools       []ToolDef
	Temperature *float64
	MaxTokens   int
	// Stream 强制流式；Client.Stream 总是流式，此字段仅影响 wire body。
	Stream bool
	// User 可选终端用户标识（透传上游审计）。
	User string
}

// Usage token 用量。
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// ChatResponse 非流式响应 / 流式最终聚合。
type ChatResponse struct {
	Content      string
	Reasoning    string
	ToolCalls    []ToolCall
	FinishReason string // stop | length | tool_calls | ...
	Usage        Usage
}

// StreamEvent 流式事件：Delta（增量文本）、ReasoningDelta、ToolCallDelta
// 合并后的完整 ToolCall、Finish、Usage、Err。
type StreamEvent struct {
	// Kind: "text" | "reasoning" | "tool_call" | "finish" | "usage" | "error"
	Kind     string
	Text     string
	ToolCall *ToolCall
	Finish   string
	Usage    Usage
	Err      error
}

// Client OpenAI 兼容客户端。
type Client struct {
	baseURL     string
	apiKey      string
	model       string
	defaultTemp *float64
	maxTokens   int
	httpClient  *http.Client
	// Now 供测试注入。
	Now func() time.Time
}

// Option 客户端选项。
type Option func(*Client)

// WithHTTPClient 注入自定义 http.Client（测试用 fake upstream）。
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.httpClient = hc }
}

// WithTemperature 设置默认温度。
func WithTemperature(t float64) Option {
	return func(c *Client) { tmp := t; c.defaultTemp = &tmp }
}

// WithMaxTokens 设置默认 max_tokens（0 = 不发送）。
func WithMaxTokens(n int) Option {
	return func(c *Client) { c.maxTokens = n }
}

// NewClient 构造；baseURL 需含 /v1 前缀（如 https://api.openai.com/v1）。
func NewClient(baseURL, apiKey, model string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiKey:     apiKey,
		model:      model,
		maxTokens:  0,
		httpClient: netguard.GuardedHTTPClient(300 * time.Second),
		Now:        time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// chatPayload 组装 /chat/completions body。
func (c *Client) chatPayload(req *ChatRequest, stream bool) ([]byte, error) {
	body := map[string]any{
		"model":    c.model,
		"messages": req.Messages,
		"stream":   stream,
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	temp := req.Temperature
	if temp == nil {
		temp = c.defaultTemp
	}
	if temp != nil {
		body["temperature"] = *temp
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = c.maxTokens
	}
	if maxTokens > 0 {
		body["max_tokens"] = maxTokens
	}
	if req.User != "" {
		body["user"] = req.User
	}
	if stream {
		// 用量随最后一个 chunk 返回（OpenAI 约定；兼容网关多数忽略）。
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(body)
}

func (c *Client) do(ctx context.Context, req *ChatRequest, stream bool) (*http.Response, error) {
	payload, err := c.chatPayload(req, stream)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}
	url := c.baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llm upstream %s: %w", url, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, llmErrorBodyLimit))
		return nil, fmt.Errorf("llm upstream status %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp, nil
}

// Complete 非流式对话。
func (c *Client) Complete(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	resp, err := c.do(ctx, req, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var wire struct {
		Choices []struct {
			Message struct {
				Content      string     `json:"content"`
				Reasoning    string     `json:"reasoning_content"`
				ToolCalls    []ToolCall `json:"tool_calls"`
				FinishReason string     `json:"finish_reason"`
			} `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	// 非流式响应必须有上限：异常/恶意上游返回超大 JSON 时不能把进程
	// 内存打爆（流式面已有 SSE frame 边界，非流式此前是 json.Decoder 直读）。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxNonStreamResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read llm response: %w", err)
	}
	if len(raw) > maxNonStreamResponseBytes {
		return nil, fmt.Errorf("llm response exceeds %d bytes", maxNonStreamResponseBytes)
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode llm response: %w", err)
	}
	out := &ChatResponse{Usage: wire.Usage}
	if len(wire.Choices) > 0 {
		ch := wire.Choices[0]
		out.Content = ch.Message.Content
		out.Reasoning = ch.Message.Reasoning
		out.ToolCalls = ch.Message.ToolCalls
		out.FinishReason = ch.Message.FinishReason
	}
	return out, nil
}

// Stream 流式对话：返回事件通道， goroutine 读完上游后关闭；
// ctx 取消或出错时推送 Kind=error 后关闭。
func (c *Client) Stream(ctx context.Context, req *ChatRequest) (<-chan StreamEvent, error) {
	resp, err := c.do(ctx, req, true)
	if err != nil {
		return nil, err
	}
	ch := make(chan StreamEvent, 64)
	async.GoSafe(func() {
		defer resp.Body.Close()
		defer close(ch)
		acc := newStreamAccumulator()
		frames := sse.NewFrameReader(resp.Body)
		for {
			frame, err := frames.ReadFrame()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				select {
				case ch <- StreamEvent{Kind: "error", Err: fmt.Errorf("read llm stream: %w", err)}:
				case <-ctx.Done():
				}
				return
			}
			if !frame.HasData {
				continue
			}
			data := strings.TrimSpace(frame.Data)
			if data == "" {
				continue
			}
			if data == "[DONE]" {
				break
			}
			var chunk streamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				select {
				case ch <- StreamEvent{Kind: "error", Err: fmt.Errorf("decode stream chunk: %w", err)}:
				case <-ctx.Done():
				}
				return
			}
			for _, ev := range acc.consume(&chunk) {
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
			}
			if chunk.Usage != nil {
				select {
				case ch <- StreamEvent{Kind: "usage", Usage: *chunk.Usage}:
				case <-ctx.Done():
					return
				}
			}
		}
		for _, ev := range acc.finish() {
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	})
	return ch, nil
}

// streamChunk SSE chunk 的 wire 形态（增量 delta + 可选 usage）。
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content      string `json:"content"`
			Reasoning    string `json:"reasoning_content"`
			ToolCallDtls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
}

// streamAccumulator 增量合并：文本/思考直接透传；tool calls 按 index 拼接，
// 完成后按序吐完整 ToolCall。
type streamAccumulator struct {
	parts      []ToolCall
	finishSeen string
	done       bool
}

func newStreamAccumulator() *streamAccumulator { return &streamAccumulator{} }

func (a *streamAccumulator) consume(chunk *streamChunk) []StreamEvent {
	var out []StreamEvent
	for _, ch := range chunk.Choices {
		if ch.Delta.Content != "" {
			out = append(out, StreamEvent{Kind: "text", Text: ch.Delta.Content})
		}
		if ch.Delta.Reasoning != "" {
			out = append(out, StreamEvent{Kind: "reasoning", Text: ch.Delta.Reasoning})
		}
		for _, tc := range ch.Delta.ToolCallDtls {
			for len(a.parts) <= tc.Index {
				a.parts = append(a.parts, ToolCall{Type: "function"})
			}
			p := &a.parts[tc.Index]
			if tc.ID != "" {
				p.ID = tc.ID
			}
			if tc.Type != "" {
				p.Type = tc.Type
			}
			if tc.Function.Name != "" {
				p.Function.Name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				p.Function.Arguments += tc.Function.Arguments
			}
		}
		if ch.FinishReason != "" {
			a.finishSeen = ch.FinishReason
		}
	}
	return out
}

func (a *streamAccumulator) finish() []StreamEvent {
	if a.done {
		return nil
	}
	a.done = true
	var out []StreamEvent
	if len(a.parts) > 0 {
		for i := range a.parts {
			out = append(out, StreamEvent{Kind: "tool_call", ToolCall: &a.parts[i]})
		}
	}
	finish := a.finishSeen
	if finish == "" {
		if len(a.parts) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	out = append(out, StreamEvent{Kind: "finish", Finish: finish})
	return out
}
