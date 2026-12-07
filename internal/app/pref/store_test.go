package pref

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

func TestPreferencesUpsert(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	tools, err := s.GetEnabledMCPTools(ctx, "u1")
	if err != nil || len(tools) != 0 {
		t.Fatalf("default tools: %v %v", tools, err)
	}

	if err := s.SetEnabledMCPTools(ctx, "u1", []string{"a", "b"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	tools, _ = s.GetEnabledMCPTools(ctx, "u1")
	if len(tools) != 2 || tools[0] != "a" {
		t.Fatalf("after set: %v", tools)
	}

	// upsert 覆盖。
	if err := s.SetEnabledMCPTools(ctx, "u1", []string{"c"}); err != nil {
		t.Fatalf("set again: %v", err)
	}
	tools, _ = s.GetEnabledMCPTools(ctx, "u1")
	if len(tools) != 1 || tools[0] != "c" {
		t.Fatalf("after overwrite: %v", tools)
	}
}
