package chat

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// TestBuildMessagesRollingWindow：CONTEXT_WINDOW_TURNS 开启时，早期轮次
// 压缩为前缀要点（textx/conversation.Split 单源切分），最近 N 轮原样保留。
func TestBuildMessagesRollingWindow(t *testing.T) {
	cfg := &conf.Config{}
	cfg.Agent.ContextWindowTurns = 2
	s := &Service{cfg: cfg, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}

	var history []*session.Message
	// 3 轮问答（每轮内容唯一，便于断言裁剪边界）。生产顺序：本轮 user 输入
	// 不在历史里，由 buildMessages 尾部追加。
	for i := 1; i <= 3; i++ {
		history = append(history,
			&session.Message{ID: int64(i * 2), Role: "user", Content: strings.Repeat("q", i)},
			&session.Message{ID: int64(i*2 + 1), Role: "assistant", Content: strings.Repeat("a", i)},
		)
	}

	msgs := s.buildMessages(history, "q4", &UserContext{})

	// 期望：system + [早期对话裁剪要点（含 q1）] + 最近 2 轮(q2,a2,q3,a3) + q4 = 7 条。
	if len(msgs) != 7 {
		t.Fatalf("got %d messages, want 7: %+v", len(msgs), msgs)
	}
	// digest 走 injectband 通道：system-reminder 来源标记 + 要点含被裁轮次。
	if !strings.Contains(msgs[1].Content, `<system-reminder source="session-digest">`) ||
		!strings.Contains(msgs[1].Content, "早期对话已裁剪") ||
		!strings.Contains(msgs[1].Content, "问: q") {
		t.Errorf("msgs[1] should be injectband digest containing evicted turn, got %q", msgs[1].Content)
	}
	want := []string{"qq", "aa", "qqq", "aaa", "q4"}
	for i, w := range want {
		if msgs[2+i].Content != w {
			t.Errorf("msgs[%d] = %q, want %q", i+2, msgs[2+i].Content, w)
		}
	}
	if strings.Contains(msgs[2].Content, "q") && msgs[2].Content != "qq" {
		t.Fatalf("evicted round 1 leaked: %q", msgs[2].Content)
	}
}
