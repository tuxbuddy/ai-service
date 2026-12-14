package chat

// tool_catalog_test.go — /tools 目录 ↔ 注册表的双向漂移门（issue #11 判据3）。
//
// ToolCatalog 是控制台「工具」面板与 /ai/api/v2/ai/tools 的唯一来源；它与
// 注册表一旦分叉（硬编码目录、过滤漏项、别名误曝光），模型就会照着目录调
// 到不存在的名字——43 环境那次 `list_projects` 就是这一类。本测试按 risk
// matrix 的双向对账口径钉住：目录里的每个名字必须真注册、真能调起来，
// 注册表里的每个名字也必须出现在目录里。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

func TestToolCatalogMatchesRegistryBothWays(t *testing.T) {
	svc, _ := newFixture(t, nil)
	catalog := svc.ToolCatalog()
	if len(catalog) == 0 {
		t.Fatal("目录为空（注册表工具必须全部曝光）")
	}

	registered := map[string]bool{}
	for _, n := range svc.registry.Names() {
		registered[n] = true
	}
	advertised := map[string]bool{}
	for _, item := range catalog {
		if item.Name == "" || item.Kind == "" {
			t.Fatalf("目录条目缺字段: %+v", item)
		}
		if advertised[item.Name] {
			t.Fatalf("目录重复条目: %s", item.Name)
		}
		advertised[item.Name] = true
		// 目录 → 注册表：广告的名字必须存在（issue #11 核心判据）。
		if !registered[item.Name] {
			t.Errorf("目录广告了未注册的工具 %q", item.Name)
		}
		// 归一后仍必须命中（旧词形不是目录词形）。
		if canon, ok := svc.registry.Resolve(item.Name); !ok || canon != item.Name {
			t.Errorf("目录工具 %q 归一异常: %q ok=%v", item.Name, canon, ok)
		}
	}
	// 注册表 → 目录：漏广告 = 模型永远调不到。
	for n := range registered {
		if !advertised[n] {
			t.Errorf("注册工具 %q 未进 /tools 目录（漏广告）", n)
		}
	}

	// 判据3：目录逐名空参执行，不得出现「工具未注册」。
	tctx := &tools.ToolContext{SessionID: "sess_catalog", UserID: "u_catalog"}
	for _, item := range catalog {
		out, err := svc.registry.Execute(context.Background(), item.Name,
			json.RawMessage(`{}`), tctx)
		if err != nil && (strings.Contains(err.Error(), "unknown tool") ||
			strings.Contains(err.Error(), "工具未注册")) {
			t.Errorf("目录工具 %q 执行被判未注册: %v", item.Name, err)
		}
		if strings.Contains(out, `"error":"unknown_tool"`) {
			t.Errorf("目录工具 %q 执行回了未注册信封: %s", item.Name, out)
		}
	}
}

// TestResolveToolNameLegacyForms 模型回执归一面：旧词形/裸名必须归一到现名，
// 查无此名时保留原名（供未注册判定）。
func TestResolveToolNameLegacyForms(t *testing.T) {
	svc, _ := newFixture(t, nil)
	cases := map[string]string{
		"list_memories": "manage_list_memories",
		"update_memory": "manage_update_memory",
		"echo":          "echo",         // 现名原样
		"no_such_tool":  "no_such_tool", // 未知名原样（保留原词供未注册判定）
	}
	for in, want := range cases {
		if got := svc.resolveToolName(in); got != want {
			t.Errorf("resolveToolName(%q) = %q, want %q", in, got, want)
		}
	}
}
