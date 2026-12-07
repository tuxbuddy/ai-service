package diagagent

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "diagagent.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return p
}

// 负数 max_output_chars 会让 runner 的截断分支产生负数下标切片，配置阶段就应拒绝。
func TestLoad_RejectsNegativeMaxOutputChars(t *testing.T) {
	p := writeConfig(t, "agent:\n  max_output_chars: -1\n")
	if _, err := Load(p); err == nil {
		t.Fatal("负数 max_output_chars 应返回错误")
	}
}

// 缺省时应回落到默认值。
func TestLoad_DefaultsMaxOutputChars(t *testing.T) {
	p := writeConfig(t, "agent:\n  max_rounds: 4\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Agent.MaxOutputChars != 16000 {
		t.Fatalf("MaxOutputChars=%d want 16000", cfg.Agent.MaxOutputChars)
	}
}

// 显式正数配置应被保留。
func TestLoad_KeepsPositiveMaxOutputChars(t *testing.T) {
	p := writeConfig(t, "agent:\n  max_output_chars: 500\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Agent.MaxOutputChars != 500 {
		t.Fatalf("MaxOutputChars=%d want 500", cfg.Agent.MaxOutputChars)
	}
}
