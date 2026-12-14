package tools_test

// naming_test.go — 工具命名统一 + 目录↔注册表双向漂移门（issue #11 判据3）。
//
// 三道闸：
//  1. 词形统一：静态工具名必须全部带 NamePrefix（manage_）——三种前缀混排
//     正是 43 环境模型猜错 `list_projects` 的根因；
//  2. 双向漂移：目录（Names / ToOpenAIFormat）↔ 注册表必须逐名相等，且
//     目录里每个名字空参执行一次不得出现「工具未注册」——今天就能抓住
//     「广告了没注册」这一类 bug（同 risk matrix 的双向对账口径）；
//  3. 旧词形归一：改名前的裸名 / ocm_* / ai_* 必须归一到现名并可执行，
//     未知名必须回结构化 {"error":"unknown_tool","candidates":[...]}。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

// namingRegistry 全量静态注册表（与 risk matrix 同一套组装）。
// 记忆工具要落库——先开 sqlite，再建注册表（memory.NewStore 取的是
// 构造时刻的 db.GetDB()）。
func namingRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	tmp, err := os.MkdirTemp("", "aisvc-naming-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	g, err := sqlitedrv.Open("file:" + filepath.Join(tmp, "t.db") + "?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	prev := db.DB
	db.DB = g
	t.Cleanup(func() { db.DB = prev })
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	return fullRegistry(t)
}

// TestStaticToolNamesUnifiedPrefix 判据1：静态工具词形统一（manage_ 前缀）。
func TestStaticToolNamesUnifiedPrefix(t *testing.T) {
	reg := namingRegistry(t)
	for _, name := range reg.Names() {
		if !strings.HasPrefix(name, tools.NamePrefix) {
			t.Errorf("工具 %q 不带统一前缀 %q（issue #11：目录词形必须一致）",
				name, tools.NamePrefix)
		}
	}
}

// TestCatalogMatchesRegistryBidirectional 判据3（双向漂移门）：
// 目录 ↔ 注册表逐名相等，且目录里每个名字都能真正调起来。
func TestCatalogMatchesRegistryBidirectional(t *testing.T) {
	reg := namingRegistry(t)

	names := reg.Names()
	if len(names) == 0 {
		t.Fatal("注册表为空")
	}
	registered := map[string]bool{}
	for _, n := range names {
		registered[n] = true
	}

	// 对账 1：OpenAI 目录（模型可见面）→ 注册表。
	defs := reg.ToOpenAIFormat()
	seenDef := map[string]bool{}
	for _, d := range defs {
		seenDef[d.Function.Name] = true
		if !registered[d.Function.Name] {
			t.Errorf("模型可见工具 %q 未注册（广告了不存在的名字）", d.Function.Name)
		}
	}
	// 对账 2：注册表 → 模型可见面（漏广告 = 模型永远调不到）。
	for n := range registered {
		if !seenDef[n] {
			t.Errorf("注册工具 %q 未进模型可见目录（漏广告）", n)
		}
	}

	// 对账 3：目录逐名空参执行一次——不得出现「工具未注册」（issue #11 判据3）。
	tctx := &tools.ToolContext{SessionID: "sess_naming", UserID: "u_naming"}
	for _, n := range names {
		out, err := reg.Execute(context.Background(), n, json.RawMessage(`{}`), tctx)
		if err != nil && (strings.Contains(err.Error(), "unknown tool") ||
			strings.Contains(err.Error(), "工具未注册")) {
			t.Errorf("目录工具 %q 执行被判未注册: %v", n, err)
		}
		if strings.Contains(out, `"error":"unknown_tool"`) {
			t.Errorf("目录工具 %q 执行回了未注册信封: %s", n, out)
		}
	}
}

// TestLegacyToolNamesResolve 判据2：旧词形/裸名归一到现名——
// 43 环境那次失败调用（list_projects）与历史记忆里的 ocm_*/ai_* 都要命中。
func TestLegacyToolNamesResolve(t *testing.T) {
	reg := namingRegistry(t)
	cases := map[string]string{
		// 现场翻车的那个名字：裸名补前缀即可命中。
		"list_projects":  "manage_list_projects",
		"list_instances": "manage_list_instances",
		// 改名前的裸词形。
		"list_memories":           "manage_list_memories",
		"update_memory":           "manage_update_memory",
		"read_spill":              "manage_read_spill",
		"confirm_probe":           "manage_confirm_probe",
		"use_skill":               "manage_use_skill",
		"diagnose_machine":        "manage_diagnose_machine",
		"collect_kernel_evidence": "manage_collect_kernel_evidence",
		// 旧前缀词形。
		"ocm_list_projects":   "manage_list_projects",
		"ocm_list_instances":  "manage_list_instances",
		"ai_metrics_query":    "manage_metrics_query",
		"ai_metrics_overview": "manage_metrics_overview",
		// 现名原样。
		"manage_list_projects": "manage_list_projects",
	}
	for in, want := range cases {
		got, ok := reg.Resolve(in)
		if !ok {
			t.Errorf("Resolve(%q) 未命中（旧词形必须归一）", in)
			continue
		}
		if got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
		}
		if _, exists := reg.Get(in); !exists {
			t.Errorf("Get(%q) 未取到工具（归一后必须可取）", in)
		}
	}

	// 归一到的名字必须真能执行（不是只解析不执行）。
	out, err := reg.Execute(context.Background(), "list_projects", json.RawMessage(`{}`),
		&tools.ToolContext{SessionID: "s", UserID: "u"})
	if err != nil && strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("裸名 list_projects 仍被判未注册: %v", err)
	}
	if strings.Contains(out, `"error":"unknown_tool"`) {
		t.Fatalf("裸名 list_projects 回了未注册信封: %s", out)
	}
}

// TestUnknownToolStructuredReply 判据2：真正查无此名 → 结构化纠正建议，
// 不是一句中文。
func TestUnknownToolStructuredReply(t *testing.T) {
	reg := namingRegistry(t)
	out, err := reg.Execute(context.Background(), "manage_list_instance",
		json.RawMessage(`{}`), &tools.ToolContext{SessionID: "s", UserID: "u"})
	if err != nil {
		t.Fatalf("未注册名不应上抛错误（回执即结果）: %v", err)
	}
	var payload struct {
		Error      string   `json:"error"`
		Tool       string   `json:"tool"`
		Candidates []string `json:"candidates"`
		Hint       string   `json:"hint"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("回执不是合法 JSON: %s", err)
	}
	if payload.Error != "unknown_tool" {
		t.Fatalf("error = %q, want unknown_tool", payload.Error)
	}
	if len(payload.Candidates) == 0 {
		t.Fatalf("candidates 为空（必须给纠正建议）: %s", out)
	}
	found := false
	for _, c := range payload.Candidates {
		if c == "manage_list_instances" {
			found = true
		}
	}
	if !found {
		t.Fatalf("candidates 缺近邻 manage_list_instances: %s", out)
	}
	if payload.Hint == "" {
		t.Fatal("hint 为空")
	}
}

// TestRewriteLegacyNames 判据4：读取面把旧词形迁移到现名（长期记忆 /
// 依赖库写死的 hint 文案），现名本身不被二次改写。
func TestRewriteLegacyNames(t *testing.T) {
	in := "先用 list_projects 拿 project_id，再 ocm_list_instances 分页；" +
		"ai_metrics_query 查指标；read_spill 取回存档；" +
		"已迁移的 manage_list_projects 保持原样。"
	got := tools.RewriteLegacyNames(in)
	want := "先用 manage_list_projects 拿 project_id，再 manage_list_instances 分页；" +
		"manage_metrics_query 查指标；manage_read_spill 取回存档；" +
		"已迁移的 manage_list_projects 保持原样。"
	if got != want {
		t.Fatalf("迁移文案不符:\n got: %s\nwant: %s", got, want)
	}
	if tools.RewriteLegacyNames("") != "" {
		t.Fatal("空串必须原样返回")
	}
}
