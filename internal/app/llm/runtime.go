// runtime.go — goagent-runtime 的 chat.Model 窄接口适配器。
//
// chat.Model 是 runtime 生态的**唯一模型接缝**（供应商中立、单方法 Chat），
// 本适配器把 OpenAI 兼容的流式客户端（含 reasoning/tool_calls/usage 增量）
// 映射进去：引擎从此只依赖窄接口，未来可平替 agentloop/控制面等 runtime 件。
package llm

import (
	"context"
	rtchat "github.com/yi-nology/goagent-runtime/chat"
)

// RuntimeModel chat.Model 适配器（包装 Client + 单次调用参数）。
type RuntimeModel struct {
	c           *Client
	temperature *float64
	maxTokens   int
	user        string
	// normalizeName 工具名归一（可选）：模型回执里的工具调用名先过这道
	// 钩子再交给引擎——旧词形/裸名在这一层归一到现名，下游（审批闸、
	// 副作用管线）拿到的恒是注册表里的名字。nil = 不归一。
	normalizeName func(string) string
}

// AsRuntimeModel 构造 chat.Model 视图。normalizeName 可为 nil（不归一）。
func (c *Client) AsRuntimeModel(temperature *float64, maxTokens int, user string,
	normalizeName func(string) string) rtchat.Model {
	return RuntimeModel{c: c, temperature: temperature, maxTokens: maxTokens,
		user: user, normalizeName: normalizeName}
}

// runtimeModel 断言实现窄接口。
var _ rtchat.Model = RuntimeModel{}

// toRuntimeMessages llm.Message → chat.Message（ToolCalls 一并映射）。
func ToRuntimeMessages(in []Message) []rtchat.Message {
	out := make([]rtchat.Message, 0, len(in))
	for _, m := range in {
		rm := rtchat.Message{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			rm.ToolCalls = append(rm.ToolCalls, rtchat.ToolCall{
				ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments,
			})
		}
		out = append(out, rm)
	}
	return out
}

// toRuntimeTools ToolDef → ToolSpec。
func ToRuntimeTools(in []ToolDef) []rtchat.ToolSpec {
	out := make([]rtchat.ToolSpec, 0, len(in))
	for _, t := range in {
		out = append(out, rtchat.ToolSpec{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  string(t.Function.Parameters),
		})
	}
	return out
}

// Chat 实现 chat.Model：内部走流式（text/reasoning/usage 增量经 OnDelta 旁路），
// 最终聚合出 Content/ToolCalls/Usage。
func (m RuntimeModel) Chat(ctx context.Context, req rtchat.ChatRequest) (rtchat.ChatResponse, error) {
	// 1) 消息与工具面转换。
	msgs := make([]Message, 0, len(req.Messages))
	for _, rm := range req.Messages {
		lm := Message{Role: rm.Role, Content: rm.Content, ToolCallID: rm.ToolCallID}
		for _, tc := range rm.ToolCalls {
			lm.ToolCalls = append(lm.ToolCalls, ToolCall{
				ID: tc.ID, Type: "function",
				Function: FunctionCall{Name: tc.Name, Arguments: tc.Arguments},
			})
		}
		msgs = append(msgs, lm)
	}
	tools := make([]ToolDef, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, ToolDef{Type: "function", Function: ToolDefFunc{
			Name: t.Name, Description: t.Description,
			Parameters: []byte(t.Parameters),
		}})
	}

	// 2) 流式调用（复用既有 SSE 通道）。
	stream, err := m.c.Stream(ctx, &ChatRequest{
		Messages:    msgs,
		Tools:       tools,
		Temperature: m.temperature,
		MaxTokens:   m.maxTokens,
		User:        m.user,
		Stream:      true,
	})
	if err != nil {
		return rtchat.ChatResponse{}, err
	}

	// chat.DeltaAggregator（runtime 协议级归并器）：text 按到达序拼接、
	// tool_call 按 Index 归组、Dropped 记账——不再手写聚合。
	//
	// text 必须喂进归并器：agentloop 等消费方读 resp.Content（终答文本），
	// 只走 OnDelta 旁路会让 Content 恒空（legacy 只读旁路缓冲，故从未暴露）。
	// usage 刻意**不**喂（保持 last-wins 单源）：归并器对 usage 是累加语义，
	// 与本服务「最后一次上报为准」的指标口径冲突；两条引擎统一走 OnDelta。
	var agg rtchat.DeltaAggregator
	fragIdx := 0
	for ev := range stream {
		switch ev.Kind {
		case "text":
			if req.OnDelta != nil {
				req.OnDelta(rtchat.Delta{Kind: rtchat.DeltaKindText, Text: ev.Text})
			}
			agg.Add(rtchat.Delta{Kind: rtchat.DeltaKindText, Text: ev.Text})
		case "reasoning":
			if req.OnDelta != nil {
				req.OnDelta(rtchat.Delta{Kind: rtchat.DeltaKindReasoning, Text: ev.Text})
			}
		case "usage":
			if req.OnDelta != nil {
				req.OnDelta(rtchat.Delta{Kind: rtchat.DeltaKindUsage, Usage: &rtchat.Usage{
					PromptTokens:     int(ev.Usage.PromptTokens),
					CompletionTokens: int(ev.Usage.CompletionTokens),
					TotalTokens:      int(ev.Usage.TotalTokens),
				}})
			}
		case "error":
			return rtchat.ChatResponse{}, ev.Err
		}
		// 上游 accumulator 已按 Index 合并完整调用——作为单片段喂给
		// runtime 归并器（局部递增 Index 即调用顺序）。
		if ev.ToolCall != nil {
			agg.Add(rtchat.Delta{Kind: rtchat.DeltaKindToolCall, ToolCall: &rtchat.ToolCallFragment{
				Index: fragIdx, ID: ev.ToolCall.ID, Name: ev.ToolCall.Function.Name,
				Arguments: ev.ToolCall.Function.Arguments,
			}})
			fragIdx++
		}
	}
	resp := agg.Response()
	// 工具名归一（issue #11）：模型可能照着旧词形/裸名猜（目录里前缀线索
	// 曾经不稳），这里归一到注册表现名——否则名字会以「未注册」撞上副作用
	// 管线，白跑一个往返。
	for i := range resp.ToolCalls {
		if m.normalizeName != nil {
			resp.ToolCalls[i].Name = m.normalizeName(resp.ToolCalls[i].Name)
		}
	}
	// usage 恒走 OnDelta（last-wins 单源，见上）；未上报时保持 nil。
	resp.Usage = func() *rtchat.Usage {
		u := agg.Usage()
		if u.TotalTokens == 0 {
			return nil
		}
		return &rtchat.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
	}()
	return resp, nil
}
