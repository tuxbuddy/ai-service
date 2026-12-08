package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigClaudeDesktopShape(t *testing.T) {
	content := `{
		"mcpServers": {
			"fs": {"command": "mcp-server-fs", "args": ["/tmp"], "env": {"FOO": "bar"}},
			"remote": {"url": "http://127.0.0.1:9900/sse"},
			"off": {"command": "x", "disabled": true}
		}
	}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Servers) != 3 {
		t.Fatalf("servers: %d", len(cfg.Servers))
	}
	byName := map[string]ServerConfig{}
	for _, s := range cfg.Servers {
		byName[s.Name] = s
	}
	fs := byName["fs"]
	if fs.Type != TransportStdio || fs.Command != "mcp-server-fs" || len(fs.Args) != 1 || fs.Env["FOO"] != "bar" {
		t.Fatalf("fs server mismatch: %+v", fs)
	}
	remote := byName["remote"]
	if remote.Type != TransportSSE || remote.URL != "http://127.0.0.1:9900/sse" {
		t.Fatalf("remote server mismatch: %+v", remote)
	}
	if !byName["off"].Disabled {
		t.Fatal("disabled server should stay disabled")
	}
}

func TestLoadConfigStandardServersShape(t *testing.T) {
	content := `{"servers": [{"name": "a", "type": "stdio", "command": "x"}]}`
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0].Name != "a" {
		t.Fatalf("servers: %+v", cfg.Servers)
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing file should yield empty config: %v", err)
	}
	if len(cfg.Servers) != 0 {
		t.Fatalf("servers: %+v", cfg.Servers)
	}
}

func TestCreateTransportRejectsUnknown(t *testing.T) {
	if _, err := CreateTransport(ServerConfig{Type: TransportType("bogus")}); err == nil {
		t.Fatal("unknown transport should be rejected")
	}
	var _ = json.Marshal
}
