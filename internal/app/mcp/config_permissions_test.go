package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMCPConfigSaveConfigUsesPrivatePermissions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "private", "mcp.json")
	config := &MCPConfig{Servers: []ServerConfig{{
		Name:    "remote",
		Type:    TransportHTTP,
		URL:     "https://example.com/mcp",
		Headers: map[string]string{"Authorization": "Bearer secret"},
	}}}

	if err := config.SaveConfig(path); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	assertPrivateMode(t, filepath.Dir(path), 0o700)
	assertPrivateMode(t, path, 0o600)

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveConfig(path); err != nil {
		t.Fatalf("SaveConfig over existing file: %v", err)
	}
	assertPrivateMode(t, path, 0o600)

	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".mcp.json.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary config files left behind: %v", matches)
	}
}

func assertPrivateMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %#o, want %#o", path, got, want)
	}
}
