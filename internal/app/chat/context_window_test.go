package chat

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// TestBuildMessagesRollingWindow：轮数窗口开启时，BuildPlan 三条 no-op 守卫
// （textx/budget 单源）不命中 ⇒ 不压实、整段 verbatim 保留（宁不做假压实）。
func TestBuildMessagesRollingWindow(t *testing.T) {
	cfg := &conf.Config{}
	cfg.Agent.ContextWindowTurns = 2
	s := &Service{cfg: cfg, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}

	var history []*session.Message
	// 3 轮问答。生产顺序：本轮 user 输入不在历史里，由 buildMessages 尾部追加。
	for i := 1; i <= 3; i++ {
		history = append(history,
			&session.Message{ID: int64(i * 2), Role: "user", Content: strings.Repeat("q", i)},
			&session.Message{ID: int64(i*2 + 1), Role: "assistant", Content: strings.Repeat("a", i)},
		)
	}

	msgs := s.buildMessages(history, "q4", &UserContext{})

	// 3 轮 < MinEffectiveItems(8) ⇒ 守卫命中：不压实、不产裁剪要点。
	// 期望：system(SYS) + 6 条全保留 + q4 = 8 条。
	if len(msgs) != 8 {
		t.Fatalf("got %d messages, want 8 (no compaction under MinEffectiveItems guard): %+v", len(msgs), msgs)
	}
	for i, m := range msgs {
		if strings.Contains(m.Content, "早期对话已裁剪") {
			t.Errorf("message %d should not contain eviction digest (guarded as no-op): %q", i, m.Content)
		}
	}
	want := []string{"q", "a", "qq", "aa", "qqq", "aaa"}
	for i, w := range want {
		if msgs[1+i].Content != w {
			t.Errorf("msgs[%d] = %q, want %q", i+1, msgs[1+i].Content, w)
		}
	}
	if msgs[len(msgs)-1].Content != "q4" {
		t.Errorf("last message should be q4, got %q", msgs[len(msgs)-1].Content)
	}
}

// TestBuildMessagesRollingWindowLarge：轮数超过 MinEffectiveItems 时才真正压实——
// 早期轮次压缩为 injectband 要点，最近 N 轮 verbatim，被裁轮次不泄漏。
func TestBuildMessagesRollingWindowLarge(t *testing.T) {
	cfg := &conf.Config{}
	cfg.Agent.ContextWindowTurns = 2
	s := &Service{cfg: cfg, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}

	var history []*session.Message
	for i := 1; i <= 9; i++ {
		history = append(history,
			&session.Message{ID: int64(i * 2), Role: "user", Content: strings.Repeat("q", i)},
			&session.Message{ID: int64(i*2 + 1), Role: "assistant", Content: strings.Repeat("a", i)},
		)
	}

	msgs := s.buildMessages(history, "q10", &UserContext{})
	if len(msgs) < 6 {
		t.Fatalf("too few messages: %d", len(msgs))
	}
	// digest 走 injectband 通道：system-reminder 来源标记 + 要点含被裁轮次。
	if !strings.Contains(msgs[1].Content, `<system-reminder source="session-digest">`) ||
		!strings.Contains(msgs[1].Content, "早期对话已裁剪") {
		t.Errorf("msgs[1] should be injectband evicted digest, got %q", msgs[1].Content)
	}
	// 最早的 q/a 不得原样出现（已压缩进要点）。
	for _, m := range msgs[2:] {
		if m.Content == "q" || m.Content == "a" {
			t.Fatalf("evicted round leaked: %q", m.Content)
		}
	}
}
