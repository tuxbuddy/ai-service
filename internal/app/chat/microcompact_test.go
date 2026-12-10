package chat

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// TestMicrocompactClearsOldToolResults：接近预算时旧工具结果占位清除，
// 最近 keepTurns 组保留原文、出错结果保留（排障证据）。
func TestMicrocompactClearsOldToolResults(t *testing.T) {
	cfg := &conf.Config{}
	cfg.Agent.ContextWindowTurns = 1
	s := &Service{cfg: cfg, sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}}}

	// 3 组工具结果（每组一大段正文以超 80% 阈值），1 组出错。
	big := strings.Repeat("数据", 4000) // ~8k chars ≈ 2.6k tokens ×3
	var history []*session.Message
	for i := 0; i < 3; i++ {
		// tool 消息带 Extra（tool_call_id/name）——microcompact 按此分组
		//（空 ID/Name 的消息不参与分组，与生产落库形态一致）。
		extra := []byte(`{"tool_call_id":"tc_` + string(rune('0'+i)) + `","name":"diag"}`)
		// assistant 工具回合：空正文 + parts 存 toolCallSummaries（生产形态，
		// microcompact 按 assistant.ToolCalls + tool 结果配对分组）。
		parts := []byte(`[{"id":"tc_` + string(rune('0'+i)) + `","name":"diag","arguments":"{}"}]`)
		history = append(history,
			&session.Message{ID: int64(i*3 + 1), Role: "user", Content: "q"},
			&session.Message{ID: int64(i*3 + 2), Role: "assistant", Content: "", Parts: parts},
			&session.Message{ID: int64(i*3 + 3), Role: "tool", Content: big, Extra: extra},
		)
	}
	// 出错工具结果（必须保留）。
	history = append(history,
		&session.Message{ID: 100, Role: "user", Content: "q4"},
		&session.Message{ID: 101, Role: "assistant", Content: "a4"},
		&session.Message{ID: 102, Role: "tool", Content: "工具执行失败: boom",
			Extra: []byte(`{"tool_call_id":"tc_err","name":"diag"}`)},
	)

	// 阈值 = convBudget*4/5；给小预算让 80% 阈值必然被 fixture 内容越过。
	s2 := &Service{cfg: cfg, sysBlocks: s.sysBlocks}

	kept := map[int]bool{}
	for i := range history {
		kept[i] = true
	}
	cleared := s2.microcompactToolResults(history, kept, 1000, 1)
	if len(cleared) == 0 {
		t.Fatal("threshold should be crossed by fixture tool results")
	}
	// 出错结果不得被清。
	for i, m := range history {
		if m.Role == "tool" && strings.Contains(m.Content, "工具执行失败") {
			if _, ok := cleared[i]; ok {
				t.Fatalf("error result must not be cleared (排障证据): idx %d", i)
			}
		}
	}
	// 被清的应是旧工具结果（占位文本）。
	for idx, text := range cleared {
		if !strings.Contains(text, "cleared") && !strings.Contains(text, "已清除") {
			t.Errorf("cleared entry %d should carry placeholder, got %q", idx, text[:min(40, len(text))])
		}
	}
}

// TestMicrocompactDisabledWithoutBudget：预算模式关闭时不触发（阈值 <=0）。
func TestMicrocompactDisabledWithoutBudget(t *testing.T) {
	s := &Service{cfg: &conf.Config{}}
	history := []*session.Message{
		{ID: 1, Role: "tool", Content: strings.Repeat("x", 10000)},
	}
	kept := map[int]bool{0: true}
	if got := s.microcompactToolResults(history, kept, 0, 1); got != nil {
		t.Fatalf("budget=0 must disable microcompact, got %v", got)
	}
}
