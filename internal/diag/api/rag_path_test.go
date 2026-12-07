package api

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathWithinRootsRejectsPathOutsideConfiguredRoots(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "corpus")
	outside := filepath.Join(root, "private")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := pathWithinRoots(allowed, []string{allowed}); err != nil {
		t.Fatalf("configured root rejected: %v", err)
	}
	if err := pathWithinRoots(outside, []string{allowed}); err == nil {
		t.Fatal("path outside configured roots was accepted")
	}
}
