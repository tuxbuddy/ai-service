package tools_test

// risk_matrix_test.go — 工具风险等级与高危枚举全覆盖矩阵（issue #10 判据2）。
//
// 对账是双向的：
//   - 注册表 → 矩阵：每个注册工具必须在基准表（wantRiskMatrix）里有条目
//     （新增工具忘记分级即失败）；
//   - 矩阵 → 注册表：基准表每个条目必须真实注册（过期条目即失败）；
//   - 条目 → 声明：每个工具必须实现 RiskDeclarer、词表内（low/high）、
//     且与基准一致（缺声明/词表外值/分级漂移即失败）。
//
// 动态注册的 MCP 工具无法静态枚举，不进基准表；本测试断言其「无声明 →
// 按高危生效」的缺省规则（缺声明即视为高危）。审批覆盖率 = 已声明风险级
// 工具数 / 注册工具数，本测试要求静态面 100%；矩阵表随 -v 输出。

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/memory"
	"github.com/tuxbuddy/ai-service/internal/app/skills"
	"github.com/tuxbuddy/ai-service/internal/app/spillstore"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// wantRiskMatrix 全量静态工具 → 期望风险级（对账基准；新增工具必须在此登记）。
//
// 分级口径（issue #10）：只读/无副作用 → low；变更类、AI 诊断会话发起、
// 探针下发 → high；保护性写（cancel，副作用方向是收敛）沿用既有约定 → low。
//
//nolint:gochecknoglobals // 矩阵基准是只读常量表。
var wantRiskMatrix = map[string]tools.RiskLevel{
	// memory
	"manage_update_memory": tools.RiskHigh, // 写入/覆盖长期记忆（变更类）
	"manage_list_memories": tools.RiskLow,

	// spill / skills
	"manage_read_spill": tools.RiskLow, // 分页取回存档
	"manage_use_skill":  tools.RiskLow, // 只回读技能内容

	// diag（diagagent 会话面）
	"manage_diagnose_machine":               tools.RiskHigh, // AI 诊断会话发起
	"manage_get_diagnosis_session":          tools.RiskLow,
	"manage_list_recent_diagnosis_sessions": tools.RiskLow,
	"manage_list_diagnosis_presets":         tools.RiskLow,
	"manage_search_diagnosis_kb":            tools.RiskLow,

	// diag evidence / 按需探针（manage-service 控制面）
	"manage_collect_kernel_evidence":  tools.RiskLow,  // 被动证据拉取（只读）
	"manage_list_diagnosis_templates": tools.RiskLow,  // 模板目录
	"manage_start_kernel_diagnostic":  tools.RiskHigh, // 探针下发（另 NeedsConfirm 恒问）
	"manage_get_kernel_diagnostic":    tools.RiskLow,  // 任务查询
	"manage_cancel_kernel_diagnostic": tools.RiskLow,  // 保护性写（既有约定不逐次确认）

	// manager（全部 GET 查询）
	"manage_list_instance_ips":          tools.RiskLow,
	"manage_describe_instance":          tools.RiskLow,
	"manage_list_instance_packages":     tools.RiskLow,
	"manage_list_instance_system_args":  tools.RiskLow,
	"manage_list_instance_patches":      tools.RiskLow,
	"manage_list_metrics_meta":          tools.RiskLow,
	"manage_list_projects":              tools.RiskLow,
	"manage_list_instances":             tools.RiskLow,
	"manage_get_instance_asset_context": tools.RiskLow,
	"manage_suggest_remediation":        tools.RiskLow,
	"manage_get_evidence":               tools.RiskLow,
	"manage_list_evidence":              tools.RiskLow,

	// msg_etl（ListMetrics* 只读查询）
	"manage_metrics_overview": tools.RiskLow,
	"manage_metrics_query":    tools.RiskLow,
	"manage_metrics_series":   tools.RiskLow,

	// 演练工具（回显无副作用；NeedsConfirm 恒问压过低危放行）
	"manage_confirm_probe": tools.RiskLow,
}

// fullRegistry 组装全部静态注册工具（与 cmd/server/bootstrap buildRegistry
// 同一套 Register* 门禁，测试内全开：dummy URL 不拨号 + env 开关置位）。
// MCP 不在此注册（动态来源，见 TestEffectiveRiskMCPUnclassifiedIsHigh）。
func fullRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	tools.RegisterMemoryTools(reg, memory.NewStore())
	if !tools.RegisterReadSpill(reg, spillstore.New(t.TempDir())) {
		t.Fatal("read_spill must register with spill dir configured")
	}
	t.Setenv(tools.ConfirmProbeEnv, "1")
	if !tools.RegisterConfirmProbe(reg) {
		t.Fatal("confirm_probe must register with env enabled")
	}
	diagCfg := &conf.DiagConfig{
		DiagagentBaseURL: "http://127.0.0.1:1",
		DiagliteBaseURL:  "http://127.0.0.1:1",
	}
	if !tools.RegisterDiagTools(reg, diagCfg) {
		t.Fatal("diag tools must register with diagagent base url")
	}
	t.Setenv(tools.EnvDiagEvidenceBaseURL, "http://127.0.0.1:1")
	if !tools.RegisterDiagEvidenceTools(reg, diagCfg) {
		t.Fatal("diag evidence tools must register with env + diagagent base url")
	}
	if !tools.RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: "http://127.0.0.1:1"}) {
		t.Fatal("manager tools must register with manager base url")
	}
	if !tools.RegisterMsgETLTools(reg, &conf.IntegrationConfig{MsgETLBaseURL: "http://127.0.0.1:1"}) {
		t.Fatal("msg_etl tools must register with msg_etl base url")
	}
	if !skills.RegisterUseSkill(reg, []*skills.Skill{{
		Name: "demo", Type: "requested", Content: "demo", SourcePath: "/tmp/demo.md",
	}}) {
		t.Fatal("use_skill must register with callable skills present")
	}
	return reg
}

// TestToolRiskMatrixCoverage 全覆盖矩阵对账（issue #10 判据2：工具清单与
// 风险级矩阵可对账、无漏项）+ 矩阵表输出（tool → risk → confirm-policy）。
func TestToolRiskMatrixCoverage(t *testing.T) {
	reg := fullRegistry(t)
	names := reg.Names()

	// 对账 1：注册表 → 矩阵（新增工具未登记 = 漏项）。
	registered := map[string]bool{}
	for _, n := range names {
		registered[n] = true
		if _, ok := wantRiskMatrix[n]; !ok {
			t.Errorf("工具 %q 未登记进风险级矩阵（新增工具必须在 wantRiskMatrix 登记分级）", n)
		}
	}
	// 对账 2：矩阵 → 注册表（过期条目 = 漏注册）。
	for n := range wantRiskMatrix {
		if !registered[n] {
			t.Errorf("矩阵条目 %q 未注册（门禁变化或条目过期，须对账）", n)
		}
	}

	// 对账 3：逐工具显式声明 + 词表 + 与基准一致。
	declared := 0
	rows := make([][4]string, 0, len(names))
	for _, n := range names {
		tl, ok := reg.Get(n)
		if !ok {
			t.Fatalf("registry.Names 与 Get 不一致: %q", n)
		}
		want, inMatrix := wantRiskMatrix[n]
		d, ok := tl.(tools.RiskDeclarer)
		if !ok {
			t.Errorf("工具 %q 缺风险级声明（RiskLevel()）——缺声明即视为高危，静态工具必须显式声明", n)
			continue
		}
		got := d.RiskLevel()
		if got != tools.RiskLow && got != tools.RiskHigh {
			t.Errorf("工具 %q 风险级 %q 词表外（只允许 low/high）", n, got)
			continue
		}
		if inMatrix && got != want {
			t.Errorf("工具 %q 分级漂移：声明 %q，矩阵基准 %q", n, got, want)
		}
		if tools.EffectiveRisk(tl) != got {
			t.Errorf("工具 %q EffectiveRisk=%q 与声明 %q 不一致", n, tools.EffectiveRisk(tl), got)
		}
		declared++

		// 矩阵表行：tool → risk → confirm-policy（零值配置下的判定档）。
		confirm := "allow"
		if nc, ok := tl.(interface{ NeedsConfirm(json.RawMessage) bool }); ok && nc.NeedsConfirm(nil) {
			confirm = "ask（NeedsConfirm 恒问）"
		} else if got == tools.RiskHigh {
			confirm = "ask（高危 fail-closed）"
		}
		rows = append(rows, [4]string{n, string(got), fmt.Sprintf("%v", got == tools.RiskLow), confirm})
	}

	// 审批覆盖率（缺什么 #3 的度量落点）：静态面必须 100%。
	coverage := 0.0
	if len(names) > 0 {
		coverage = float64(declared) / float64(len(names)) * 100
	}
	if declared != len(names) {
		t.Errorf("审批覆盖率 %.1f%%（%d/%d），必须 100%%：未声明工具在零值配置下走审批，但矩阵不允许漏项",
			coverage, declared, len(names))
	}

	// 矩阵表（-v 可见）：tool → risk → readonly → 零值配置判定。
	sort.Slice(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
	var b strings.Builder
	b.WriteString("\n| 工具 | 风险级 | 只读 | 零值配置判定 |\n|---|---|---|---|\n")
	for _, r := range rows {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", r[0], r[1], r[2], r[3]))
	}
	t.Logf("工具风险级全覆盖矩阵（%d/%d 已声明，覆盖率 %.1f%%）:%s",
		declared, len(names), coverage, b.String())
}

// noRiskTool 未实现 RiskDeclarer 的桩（模拟缺声明的动态工具）。
type noRiskTool struct{}

func (noRiskTool) Name() string        { return "no_risk" }
func (noRiskTool) Description() string { return "缺声明桩" }
func (noRiskTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (noRiskTool) Execute(context.Context, json.RawMessage, *tools.ToolContext) (any, error) {
	return nil, nil
}

// badRiskTool 词表外风险级的桩（拼写错误/自造档位）。
type badRiskTool struct{ noRiskTool }

func (badRiskTool) RiskLevel() tools.RiskLevel { return "medium" }

// TestEffectiveRiskFailClosed 缺声明/词表外值 → 一律按高危生效（fail closed，
// 判据1 的运行期口径：未声明风险级的工具在零值配置下走审批）。
func TestEffectiveRiskFailClosed(t *testing.T) {
	if got := tools.EffectiveRisk(noRiskTool{}); got != tools.RiskHigh {
		t.Fatalf("未声明必须按高危生效， got %q", got)
	}
	if got := tools.EffectiveRisk(badRiskTool{}); got != tools.RiskHigh {
		t.Fatalf("词表外值必须按高危生效， got %q", got)
	}
	if tools.IsReadOnlyRisk(noRiskTool{}) {
		t.Fatal("未声明工具不得进入只读放行面")
	}
}

// TestEffectiveRiskMCPUnclassifiedIsHigh MCP 动态工具无法静态枚举、不实现
// RiskDeclarer——缺省按高危生效（零值配置下走审批，缺声明即视为高危）。
func TestEffectiveRiskMCPUnclassifiedIsHigh(t *testing.T) {
	mcp := &tools.MCPTool{}
	if _, ok := any(mcp).(tools.RiskDeclarer); ok {
		t.Fatal("MCPTool 不得静态声明风险级（工具集动态，声明面在矩阵之外）")
	}
	if got := tools.EffectiveRisk(mcp); got != tools.RiskHigh {
		t.Fatalf("MCP 工具缺声明必须按高危生效， got %q", got)
	}
}
