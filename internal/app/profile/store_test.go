package profile

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	g, err := sqlitedrv.Open("file:" + filepath.Join(t.TempDir(), "p.db") + "?_pragma=busy_timeout(5000)")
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

// TestProfileCRUD 完整增删改查 + 词形/查重校验（issue #4 验收：增删不改
// 二进制、工具集与权限可审计查看）。
func TestProfileCRUD(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	// 三类 Profile 配置定义（Linux / Kubernetes / Network——验收至少 3 类）。
	linux := &Profile{
		Name: "linux", DisplayName: "Linux Agent",
		Description:  "CPU、内存、磁盘、进程诊断",
		SystemPrompt: "你是 Linux 运维诊断专家。",
		Skills:       []string{"disk-cleanup"},
		ToolsetAllow: []string{"echo", "memory_search"},
		Policy:       ProfilePolicy{Mode: "readonly"},
		MaxToolHops:  8,
	}
	if err := s.Create(ctx, linux); err != nil {
		t.Fatalf("create linux: %v", err)
	}
	if linux.CreatedAt.IsZero() {
		t.Fatal("create should fill timestamps")
	}
	for _, p := range []*Profile{
		{Name: "kubernetes", DisplayName: "Kubernetes Agent", Description: "Pod、Node、Service、调度诊断",
			ToolsetDeny: []string{"dangerous"}, Policy: ProfilePolicy{Deny: []string{"dangerous"}}},
		{Name: "network", DisplayName: "Network Agent", Description: "DNS、TCP、MTU、路由及连通性诊断",
			Model: "deepseek-v3"},
	} {
		if err := s.Create(ctx, p); err != nil {
			t.Fatalf("create %s: %v", p.Name, err)
		}
	}

	// 列表（按 name 稳定排序）。
	list, err := s.List(ctx)
	if err != nil || len(list) != 3 {
		t.Fatalf("list: %d %+v", len(list), err)
	}
	if list[0].Name != "kubernetes" || list[1].Name != "linux" || list[2].Name != "network" {
		t.Fatalf("list order: %s %s %s", list[0].Name, list[1].Name, list[2].Name)
	}

	// 读回：声明字段完整（审计面）。
	got, err := s.Get(ctx, "linux")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != "Linux Agent" || len(got.Skills) != 1 || got.Skills[0] != "disk-cleanup" ||
		len(got.ToolsetAllow) != 2 || got.Policy.Mode != "readonly" || got.MaxToolHops != 8 {
		t.Fatalf("roundtrip: %+v", got)
	}

	// 改。
	got.ToolsetAllow = append(got.ToolsetAllow, "diag_tools")
	got.Description = "更新后的职责"
	if err := s.Update(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	got2, _ := s.Get(ctx, "linux")
	if len(got2.ToolsetAllow) != 3 || got2.Description != "更新后的职责" {
		t.Fatalf("after update: %+v", got2)
	}

	// 校验：坏词形 / 重复 / 不存在。
	if err := s.Create(ctx, &Profile{Name: "Bad Name"}); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid name: %v", err)
	}
	if err := s.Create(ctx, &Profile{Name: "linux"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := s.Get(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing get: %v", err)
	}
	if err := s.Update(ctx, &Profile{Name: "ghost"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update: %v", err)
	}

	// 删。
	if err := s.Delete(ctx, "network"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if list, _ := s.List(ctx); len(list) != 2 {
		t.Fatalf("after delete: %d", len(list))
	}
	if err := s.Delete(ctx, "network"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: %v", err)
	}
}

// TestProfileToolAllowed 工具集判定单源（deny 压过一切；allow 非空必须在册）。
func TestProfileToolAllowed(t *testing.T) {
	if !(*Profile)(nil).ToolAllowed("anything") {
		t.Fatal("nil profile must allow all")
	}
	p := &Profile{ToolsetAllow: []string{"a", "b"}}
	if !p.ToolAllowed("a") || p.ToolAllowed("c") {
		t.Fatal("allow list semantics")
	}
	p.ToolsetDeny = []string{"a"}
	if p.ToolAllowed("a") {
		t.Fatal("deny must beat allow")
	}
	empty := &Profile{}
	if !empty.ToolAllowed("z") {
		t.Fatal("empty toolset = unrestricted")
	}
}

// TestProfileValidName 词形（绑定与路由键的稳定面）。
func TestProfileValidName(t *testing.T) {
	for _, ok := range []string{"linux", "k8s-agent", "net_1"} {
		if !ValidName(ok) {
			t.Fatalf("should accept %q", ok)
		}
	}
	for _, bad := range []string{"", "Linux", "1abc", "a b", "-x", "x/y"} {
		if ValidName(bad) {
			t.Fatalf("should reject %q", bad)
		}
	}
}

// TestProfilePolicyConfigured 策略覆盖声明判定（空 = 沿用服务配置）。
func TestProfilePolicyConfigured(t *testing.T) {
	if (ProfilePolicy{}).Configured() {
		t.Fatal("zero policy is not configured")
	}
	if !(ProfilePolicy{Mode: "readonly"}).Configured() {
		t.Fatal("mode alone is configured")
	}
	if !(ProfilePolicy{Deny: []string{"x"}}).Configured() {
		t.Fatal("deny alone is configured")
	}
}
