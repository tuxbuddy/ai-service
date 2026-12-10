package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
)

func ids(list []*Session) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.SessionID)
	}
	return out
}

func TestSetPinnedOrdersFirstAndKeepsUpdatedAt(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	older := &Session{SessionID: "sess_old", UserID: "1", Title: "旧会话"}
	newer := &Session{SessionID: "sess_new", UserID: "1", Title: "新会话"}
	for _, s := range []*Session{older, newer} {
		if err := store.CreateSession(ctx, s); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// 让 old 的 updated_at 明显早于 new。
	if err := store.db.Model(&model.V2Session{}).Where("session_id = ?", "sess_old").
		UpdateColumn("updated_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}
	list, err := store.ListSessions(ctx, "1", 10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].SessionID != "sess_new" {
		t.Fatalf("unexpected default order: %+v", ids(list))
	}
	before, _ := store.GetSession(ctx, "sess_old")
	if err := store.SetPinned(ctx, "sess_old", true); err != nil {
		t.Fatalf("pin: %v", err)
	}
	list, _ = store.ListSessions(ctx, "1", 10, 0)
	if len(list) != 2 || list[0].SessionID != "sess_old" || !list[0].Pinned {
		t.Fatalf("pinned session not first: %+v", ids(list))
	}
	after, _ := store.GetSession(ctx, "sess_old")
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("pin must not touch updated_at: before=%v after=%v", before.UpdatedAt, after.UpdatedAt)
	}
	if err := store.SetPinned(ctx, "sess_old", false); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	list, _ = store.ListSessions(ctx, "1", 10, 0)
	if list[0].SessionID != "sess_new" {
		t.Fatalf("unpin should restore updated_at order: %+v", ids(list))
	}
	if err := store.SetPinned(ctx, "sess_missing", true); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
}
