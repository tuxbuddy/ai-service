package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 验证 executor 配置：backend 默认、TMS ${VAR} 环境变量展开、默认值填充。
func TestLoad_ExecutorDefaultsAndEnvExpansion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := `listen: ":8787"
sqlite_path: "./d.sqlite"
executor:
  backend: tms
  tms:
    base_url: "${TMS}"
    user_id: "${TMS_USER_ID}"
    timeout_seconds: 9999
ansible:
  port: 22
`
	os.Setenv("TMS", "http://ocm-api:8080")
	os.Setenv("TMS_USER_ID", "diaglite")
	t.Cleanup(func() { os.Unsetenv("TMS"); os.Unsetenv("TMS_USER_ID") })

	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ExecutorBackend() != "tms" {
		t.Errorf("backend=%s want tms", c.ExecutorBackend())
	}
	if c.Executor.TMS.BaseURL != "http://ocm-api:8080" {
		t.Errorf("base_url=%s want http://ocm-api:8080 (env expanded)", c.Executor.TMS.BaseURL)
	}
	if c.Executor.TMS.UserID != "diaglite" {
		t.Errorf("user_id=%s want diaglite", c.Executor.TMS.UserID)
	}
	if c.Executor.TMS.TimeoutSeconds != 1800 {
		t.Errorf("timeout=%d want 1800 (clamped from 9999)", c.Executor.TMS.TimeoutSeconds)
	}
}

// 验证未配置 executor 段时默认 backend=ansible。
func TestLoad_ExecutorDefaultBackend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := `listen: ":8787"
sqlite_path: "./d.sqlite"
ansible:
  port: 22
`
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ExecutorBackend() != "ansible" {
		t.Errorf("default backend=%s want ansible", c.ExecutorBackend())
	}
	if c.Executor.TMS.BaseURL != "http://127.0.0.1:8080" {
		t.Errorf("default base_url=%s want http://127.0.0.1:8080", c.Executor.TMS.BaseURL)
	}
	if c.Executor.TMS.UserID != "diaglite" {
		t.Errorf("default user_id=%s want diaglite", c.Executor.TMS.UserID)
	}
	if c.Executor.TMS.TimeoutSeconds != 300 {
		t.Errorf("default timeout=%d want 300", c.Executor.TMS.TimeoutSeconds)
	}
}
