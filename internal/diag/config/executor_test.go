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
	os.Setenv("TMS", "http://manage-service:8080")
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
	if c.Executor.TMS.BaseURL != "http://manage-service:8080" {
		t.Errorf("base_url=%s want http://manage-service:8080 (env expanded)", c.Executor.TMS.BaseURL)
	}
	if c.Executor.TMS.UserID != "diaglite" {
		t.Errorf("user_id=%s want diaglite", c.Executor.TMS.UserID)
	}
	if c.Executor.TMS.TimeoutSeconds != 1800 {
		t.Errorf("timeout=%d want 1800 (clamped from 9999)", c.Executor.TMS.TimeoutSeconds)
	}
}

// 验证 manage 后端配置：${VAR} 展开、默认值填充与 wrapper_format 归一化。
func TestLoad_ExecutorManageDefaultsAndEnvExpansion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := `listen: ":8787"
sqlite_path: "./d.sqlite"
executor:
  backend: manage
  manage:
    base_url: "${MANAGE_BASE_URL}"
    token: "${MANAGE_TOKEN}"
    timeout_seconds: 9999
    wrapper_format: "raw"
`
	os.Setenv("MANAGE_BASE_URL", "http://manage-svc:18080")
	os.Setenv("MANAGE_TOKEN", "jwt-secret")
	t.Cleanup(func() { os.Unsetenv("MANAGE_BASE_URL"); os.Unsetenv("MANAGE_TOKEN") })

	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.ExecutorBackend() != "manage" {
		t.Errorf("backend=%s want manage", c.ExecutorBackend())
	}
	if c.Executor.Manage.BaseURL != "http://manage-svc:18080" {
		t.Errorf("base_url=%s (env expanded)", c.Executor.Manage.BaseURL)
	}
	if c.Executor.Manage.Token != "jwt-secret" {
		t.Errorf("token=%s (env expanded)", c.Executor.Manage.Token)
	}
	if c.Executor.Manage.TimeoutSeconds != 1800 {
		t.Errorf("timeout=%d want 1800 (clamped)", c.Executor.Manage.TimeoutSeconds)
	}
	if c.Executor.Manage.WrapperFormat != "raw" {
		t.Errorf("wrapper_format=%s want raw", c.Executor.Manage.WrapperFormat)
	}

	// 省略 wrapper_format 时默认 tar_gz（legacy TCP 通道 agent 兼容）。
	path2 := filepath.Join(dir, "config2.yaml")
	cfg2 := `executor:
  backend: manage
  manage:
    token: t
`
	if err := os.WriteFile(path2, []byte(cfg2), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(path2)
	if err != nil {
		t.Fatalf("Load2: %v", err)
	}
	if c2.Executor.Manage.BaseURL != "http://127.0.0.1:18080" {
		t.Errorf("default base_url=%s", c2.Executor.Manage.BaseURL)
	}
	if c2.Executor.Manage.WrapperFormat != "tar_gz" {
		t.Errorf("default wrapper_format=%s want tar_gz", c2.Executor.Manage.WrapperFormat)
	}
	if c2.Executor.Manage.TimeoutSeconds != 300 {
		t.Errorf("default timeout=%d want 300", c2.Executor.Manage.TimeoutSeconds)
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
