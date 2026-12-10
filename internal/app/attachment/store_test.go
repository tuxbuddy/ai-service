package attachment

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	g, err := sqlitedrv.Open(db.SQLiteDSN(filepath.Join(t.TempDir(), "att.db")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.DB = nil })
	s, err := NewStore(filepath.Join(t.TempDir(), "files"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return s
}

func TestSaveTextAttachment(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	f, err := s.Save(ctx, "u1", "audit.log", "text/plain", []byte("2026-12-10 ERROR disk full"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if f.Kind != "text" || !strings.Contains(f.Text, "disk full") {
		t.Fatalf("text extraction: %+v", f)
	}
	if _, err := os.Stat(f.Path); err != nil {
		t.Fatalf("file not written: %v", err)
	}
	got, err := s.Get(ctx, f.ID, "u1")
	if err != nil || got.Name != "audit.log" {
		t.Fatalf("get: %+v err=%v", got, err)
	}
	// 越权访问按不存在处理。
	if _, err := s.Get(ctx, f.ID, "u2"); err == nil {
		t.Fatal("cross-user read must fail")
	}
	if err := s.Delete(ctx, f.ID, "u1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(f.Path); !os.IsNotExist(err) {
		t.Fatalf("file should be removed: %v", err)
	}
}

func TestExtractTextKinds(t *testing.T) {
	if kind, _ := ExtractText("a.png", "image/png", []byte{0x89}); kind != "image" {
		t.Fatalf("image kind: %s", kind)
	}
	if kind, _ := ExtractText("a.bin", "application/octet-stream", []byte{0, 1, 2}); kind != "binary" {
		t.Fatalf("binary kind: %s", kind)
	}
	if kind, text := ExtractText("Dockerfile", "", []byte("FROM alpine")); kind != "text" || text == "" {
		t.Fatalf("dockerfile: %s %q", kind, text)
	}
}
