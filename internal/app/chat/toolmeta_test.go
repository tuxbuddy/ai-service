package chat

// toolmeta_test.go — 工具消息元数据落库与会话级汇总（issue #13）。
//
// 排查「一次提问花了 9 次工具调用、35KB」这类问题时，会话详情里的 tool
// 消息必须自带 name / duration_ms / 字节数 / 失败分类，否则只能按消息条数
// 和字节反推。本测试走完整回合（脚本化模型 + echo 工具），断言落库往返后
// 这些字段非 null，且 detail 用的 ToolSummary 能聚出正确汇总。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/session"
)

// toolMetaChunks 一轮 tool_calls（echo）+ 一轮终答（与
// TestChatStreamWithToolCall 同一份脚本形态）。
func toolMetaChunks() []string {
	return []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
		"\x00",
		`data: {"choices":[{"delta":{"content":"最终"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"答案"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\n",
		"data: [DONE]\n\n",
	}
}

// TestToolMessageCarriesNameAndDuration 双引擎：tool 消息落库必须带
// name 与 duration_ms（非 null）+ 字节数/失败分类。
func TestToolMessageCarriesNameAndDuration(t *testing.T) {
	forEachEngine(t, func(t *testing.T, engine string) {
		svc, _ := newFixtureEngine(t, engine, toolMetaChunks())

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, sessionID, err := svc.Stream(ctx, &ChatRequest{
			Messages: []ClientMessage{{Role: "user", Content: "测试输入"}},
		}, &UserContext{UserID: "u1", FullName: "User One"})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		for range out { // 排空事件
		}

		msgs, err := svc.sessions.ListMessages(ctx, sessionID)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var tool *session.Message
		for _, m := range msgs {
			if m.Role == "tool" {
				tool = m
				break
			}
		}
		if tool == nil {
			t.Fatalf("没有 tool 消息: %+v", msgs)
		}
		if tool.Name != "echo" {
			t.Errorf("name = %q, want echo（非 null 的工具名）", tool.Name)
		}
		if tool.DurationMs == nil {
			t.Fatal("duration_ms 为 null（issue #13 判据：必须非 null）")
		}
		if *tool.DurationMs < 0 {
			t.Errorf("duration_ms = %d, want >= 0", *tool.DurationMs)
		}
		if tool.ArgBytes <= 0 {
			t.Errorf("arg_bytes = %d, want > 0", tool.ArgBytes)
		}
		if tool.ResultBytes != len(tool.Content) {
			t.Errorf("result_bytes = %d, want len(content)=%d", tool.ResultBytes, len(tool.Content))
		}
		if tool.ErrorClass != "" {
			t.Errorf("error_class = %q, want 空（成功调用）", tool.ErrorClass)
		}

		// detail 汇总（issue #13 判据2）。
		sum := ToolSummaryMsgs(msgs)
		if sum["tool_calls"] != 1 {
			t.Errorf("tool_calls = %v, want 1", sum["tool_calls"])
		}
		if sum["tool_bytes"] != len(tool.Content) {
			t.Errorf("tool_bytes = %v, want %d", sum["tool_bytes"], len(tool.Content))
		}
		slowest, _ := sum["slowest"].(string)
		if !strings.HasPrefix(slowest, "echo:") || !strings.HasSuffix(slowest, "ms") {
			t.Errorf("slowest = %q, want echo:<n>ms", slowest)
		}
	})
}

// TestToolSummaryCountsNothingWithoutTools 没有工具调用时汇总为零值形态
// （不编造 slowest）。
func TestToolSummaryCountsNothingWithoutTools(t *testing.T) {
	sum := ToolSummaryMsgs(nil)
	if sum["tool_calls"] != 0 || sum["tool_bytes"] != 0 || sum["slowest"] != "" {
		t.Fatalf("空消息汇总: %+v", sum)
	}
}
