package memory

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/tuxai-service/internal/repo/db"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_pragma=busy_timeout(5000)"
	g, err := sqlitedrv.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB = nil })
	return NewStore()
}

func TestMemoryUpsertListDelete(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	if err := s.Upsert(ctx, &Entry{UserID: "u1", Title: "db host", Content: "10.0.0.1", Tags: []string{"db"}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// 同名覆盖。
	if err := s.Upsert(ctx, &Entry{UserID: "u1", Title: "db host", Content: "10.0.0.2", Tags: []string{"db", "core"}}); err != nil {
		t.Fatalf("upsert again: %v", err)
	}
	list, err := s.List(ctx, "u1", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}
	if list[0].Content != "10.0.0.2" || len(list[0].Tags) != 2 {
		t.Fatalf("overwrite mismatch: %+v", list[0])
	}

	if err := s.Upsert(ctx, &Entry{UserID: "u1", Title: "gateway", Content: "nginx"}); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Search(ctx, "u1", "nginx", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search: %v %+v", err, hits)
	}

	deleted, err := s.Delete(ctx, "u1", "gateway")
	if err != nil || !deleted {
		t.Fatalf("delete: %v %v", deleted, err)
	}
	deleted, err = s.Delete(ctx, "u1", "gateway")
	if err != nil || deleted {
		t.Fatalf("second delete should be no-op: %v %v", deleted, err)
	}
}
