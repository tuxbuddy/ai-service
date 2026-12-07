package session

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/tuxai-service/internal/repo/db"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "test.db") +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	g, err := sqlitedrv.Open(dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.DB = nil })
	return NewStore()
}

func TestSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if err := store.CreateSession(ctx, &Session{
		SessionID: "sess-1", UserID: "alice", UserFullName: "Alice",
		EnabledMCPTools: []string{"fs_read"},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	// 重复创建应报冲突。
	if err := store.CreateSession(ctx, &Session{SessionID: "sess-1"}); err == nil {
		t.Fatal("duplicate create should fail")
	}

	got, err := store.GetSession(ctx, "sess-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.UserID != "alice" || len(got.EnabledMCPTools) != 1 {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	if got.CancelRequested {
		t.Fatal("fresh session must not be cancel-requested")
	}

	// 消息追加：seq 单调。
	for i := 0; i < 3; i++ {
		out, err := store.AppendMessages(ctx, "sess-1", []*Message{
			{Role: "user", Content: "hi", MessageID: "m"},
			{Role: "assistant", Content: "hello", Reasoning: "think"},
		})
		if err != nil {
			t.Fatalf("append: %v", err)
		}
		if len(out) != 2 || out[0].Seq != i*2 || out[1].Seq != i*2+1 {
			t.Fatalf("seq mismatch: %+v", out)
		}
	}

	msgs, err := store.ListMessages(ctx, "sess-1")
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	if len(msgs) != 6 || msgs[0].Seq != 0 || msgs[5].Seq != 5 {
		t.Fatalf("messages: got %d, first=%d last=%d", len(msgs), msgs[0].Seq, msgs[5].Seq)
	}

	// 取消标记 + 清除。
	if err := store.SetCancelRequested(ctx, "sess-1", nowUTC()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	got, _ = store.GetSession(ctx, "sess-1")
	if !got.CancelRequested {
		t.Fatal("cancel flag should be set")
	}
	if err := store.ClearCancelRequested(ctx, "sess-1"); err != nil {
		t.Fatalf("clear cancel: %v", err)
	}
	got, _ = store.GetSession(ctx, "sess-1")
	if got.CancelRequested {
		t.Fatal("cancel flag should be cleared")
	}

	// 摘要 / 工具开关。
	if err := store.UpdateSummary(ctx, "sess-1", "sum"); err != nil {
		t.Fatalf("summary: %v", err)
	}
	if err := store.UpdateEnabledMCPTools(ctx, "sess-1", []string{"a", "b"}); err != nil {
		t.Fatalf("tools: %v", err)
	}
	got, _ = store.GetSession(ctx, "sess-1")
	if got.Summary != "sum" || len(got.EnabledMCPTools) != 2 {
		t.Fatalf("update mismatch: %+v", got)
	}

	// 关键词检索（命中消息 content）。
	hits, err := store.SearchSessions(ctx, "hello", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].SessionID != "sess-1" {
		t.Fatalf("search hits: %+v", hits)
	}

	// involved agents 幂等。
	if err := store.AddInvolvedAgent(ctx, "sess-1", InvolvedAgent{Name: "diag"}); err != nil {
		t.Fatalf("add agent: %v", err)
	}
	if err := store.AddInvolvedAgent(ctx, "sess-1", InvolvedAgent{Name: "diag"}); err != nil {
		t.Fatalf("add agent again should be idempotent: %v", err)
	}
	agents, err := store.ListInvolvedAgents(ctx, "sess-1")
	if err != nil || len(agents) != 1 {
		t.Fatalf("agents: %v %+v", err, agents)
	}

	// confirm_id 反查。
	if _, err := store.AppendMessages(ctx, "sess-1", []*Message{
		{Role: "assistant", ConfirmRequest: []byte(`{"confirm_id":"cf_123","type":"confirm_action"}`)},
	}); err != nil {
		t.Fatalf("append confirm: %v", err)
	}
	sid, err := store.FindSessionIDByConfirmID(ctx, "cf_123")
	if err != nil || sid != "sess-1" {
		t.Fatalf("confirm lookup: %v %s", err, sid)
	}

	// 删除级联。
	if err := store.DeleteSession(ctx, "sess-1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetSession(ctx, "sess-1"); err != ErrSessionNotFound {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
	if msgs, _ := store.ListMessages(ctx, "sess-1"); len(msgs) != 0 {
		t.Fatalf("messages should be cascaded, got %d", len(msgs))
	}
}

func nowUTC() time.Time { return time.Now().UTC() }
