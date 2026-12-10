package session

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	// 用生产 DSN 组装口径（db.SQLiteDSN），避免测试与生产的 sqlite 参数漂移。
	dsn := db.SQLiteDSN(filepath.Join(t.TempDir(), "test.db"))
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

// TestConcurrentAppendMessages：同会话并发追加消息必须全部成功且 seq 唯一。
// WAL 下"先读 MAX(seq) 再写"的事务在 deferred 模式下升级写锁会返回
// SQLITE_BUSY_SNAPSHOT（busy_timeout 对它无效），必须由 immediate 事务兜住。
func TestConcurrentAppendMessages(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.CreateSession(ctx, &Session{SessionID: "sess-c", UserID: "u"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	const workers, rounds = 8, 5
	var wg sync.WaitGroup
	errs := make(chan error, workers*rounds)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				_, err := store.AppendMessages(ctx, "sess-c", []*Message{{
					Role: "user", Content: fmt.Sprintf("w%d-r%d", w, r),
					MessageID: fmt.Sprintf("m-%d-%d", w, r),
				}})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent append failed: %v", err)
	}
	msgs, err := store.ListMessages(ctx, "sess-c")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(msgs) != workers*rounds {
		t.Fatalf("message count mismatch: %d", len(msgs))
	}
	seen := make(map[int]bool, len(msgs))
	for _, m := range msgs {
		if seen[m.Seq] {
			t.Fatalf("duplicated seq %d", m.Seq)
		}
		seen[m.Seq] = true
	}
}

// 列表是存量会话唯一的曝光入口：没有 title 时必须按首问回填一次，
// 且不能覆盖已有标题（重命名后再次列表不能被冲掉）。
func TestListSessionsBackfillsTitle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if err := store.CreateSession(ctx, &Session{SessionID: "sess-old", UserID: "alice"}); err != nil {
		t.Fatalf("create old: %v", err)
	}
	if _, err := store.AppendMessages(ctx, "sess-old", []*Message{
		{Role: "user", Content: "43集群里登记了哪些主机？"},
		{Role: "assistant", Content: "3 台"},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := store.CreateSession(ctx, &Session{SessionID: "sess-named", UserID: "alice", Title: "手工标题"}); err != nil {
		t.Fatalf("create named: %v", err)
	}
	if _, err := store.AppendMessages(ctx, "sess-named", []*Message{
		{Role: "user", Content: "另一个问题"},
	}); err != nil {
		t.Fatalf("append named: %v", err)
	}

	list, err := store.ListSessions(ctx, "alice", 10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	titles := map[string]string{}
	for _, it := range list {
		titles[it.SessionID] = it.Title
	}
	if titles["sess-old"] != "43集群里登记了哪些主机？" {
		t.Fatalf("backfill title: %+v", titles)
	}
	if titles["sess-named"] != "手工标题" {
		t.Fatalf("existing title overwritten: %+v", titles)
	}

	// 回填要落库：直接取会话也应有标题。
	got, err := store.GetSession(ctx, "sess-old")
	if err != nil || got.Title != "43集群里登记了哪些主机？" {
		t.Fatalf("title not persisted: %+v err=%v", got, err)
	}

	// 关键词检索也能命中标题。
	if hits, err := store.SearchSessions(ctx, "登记了哪些", 10); err != nil || len(hits) == 0 {
		t.Fatalf("search by title: %d err=%v", len(hits), err)
	}
}
