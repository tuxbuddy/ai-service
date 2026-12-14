package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oagentkit/textx/spill"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/spillstore"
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

// TestMicrocompactSpillsClearedResults：装配存档面后，被清的工具结果原文
// 落档（会话目录），占位换成 textx/spill 的可取回提示（read_spill 分页取回），
// 提示里的定位符可被 ParseHint 解析。
func TestMicrocompactSpillsClearedResults(t *testing.T) {
	cfg := &conf.Config{}
	cfg.Agent.ContextWindowTurns = 1
	root := t.TempDir()
	s := &Service{
		cfg:       cfg,
		sysBlocks: []llm.Message{{Role: "system", Content: "SYS"}},
		spill:     spillstore.New(root),
	}

	big := strings.Repeat("数据", 4000)
	var history []*session.Message
	for i := 0; i < 3; i++ {
		extra := []byte(`{"tool_call_id":"tc_` + string(rune('0'+i)) + `","name":"diag"}`)
		parts := []byte(`[{"id":"tc_` + string(rune('0'+i)) + `","name":"diag","arguments":"{}"}]`)
		history = append(history,
			&session.Message{ID: int64(i*3 + 1), SessionID: "sess-1", Role: "user", Content: "q"},
			&session.Message{ID: int64(i*3 + 2), SessionID: "sess-1", Role: "assistant", Content: "", Parts: parts},
			&session.Message{ID: int64(i*3 + 3), SessionID: "sess-1", Role: "tool", Content: big, Extra: extra},
		)
	}
	kept := map[int]bool{}
	for i := range history {
		kept[i] = true
	}
	cleared := s.microcompactToolResults(history, kept, 1000, 1)
	if len(cleared) == 0 {
		t.Fatal("threshold should be crossed by fixture tool results")
	}
	for hIdx, text := range cleared {
		// hint 依赖库写的是旧词形 read_spill，读出面归一到现名（issue #11）。
		if !strings.Contains(text, "manage_read_spill") {
			t.Fatalf("cleared entry %d must carry retrievable spill hint, got %q", hIdx, text[:min(60, len(text))])
		}
		locator, trunc := spill.ParseHint(text)
		if !trunc || locator == "" {
			t.Fatalf("hint must parse back to a locator, got %q", text)
		}
		// 原文已落档：hint 定位符对应会话目录下的真实文件。
		if _, err := os.Stat(filepath.Join(root, "sess-1", locator)); err != nil {
			t.Fatalf("spill file missing for %q: %v", locator, err)
		}
	}
}
