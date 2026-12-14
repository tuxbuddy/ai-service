// risk.go — 工具风险等级单源（issue #10：工具风险等级与高危枚举全覆盖矩阵）。
//
// 每个工具必须显式声明风险级（RiskLevel() 方法），缺声明即视为高危
// （fail closed）——零值 permgate 配置下按本分级收敛放行/审批：
//   - RiskLow  只读/无副作用（查询、列举、回读）→ 零值配置直接放行；
//   - RiskHigh 变更类 / AI 诊断发起 / 探针下发 → 零值配置走审批（ask）。
//
// 覆盖面由 risk_matrix_test.go 对账（工具清单 ↔ 分级矩阵双向无漏项）；
// 动态注册的 MCP 工具无法静态枚举，缺声明一律按高危生效（EffectiveRisk）。
//
// 显式 permgate 配置（白/黑名单、三档规则、非 default 模式、Profile 模式
// 覆盖）不读本分级——运维给了值就按值判（行为与配置前一致）；风险级只
// 收敛「配置缺失时的默认放行」这一个洞。
package tools

// RiskLevel 工具风险等级（词表仅 low / high；词表外值同未声明按高危处理）。
type RiskLevel string

const (
	// RiskLow 只读档：读后无副作用的查询/列举/回读类工具。
	RiskLow RiskLevel = "low"
	// RiskHigh 高危档：变更类写操作、AI 诊断会话发起、探针下发等有副作用操作。
	RiskHigh RiskLevel = "high"
)

// RiskDeclarer 工具显式风险级声明（注册期自报；矩阵测试要求全覆盖）。
type RiskDeclarer interface {
	RiskLevel() RiskLevel
}

// EffectiveRisk 工具生效风险级：显式声明的 low / high；未声明或词表外值
// 一律返回 RiskHigh（缺声明即视为高危，fail closed——MCP 等动态工具的
// 缺省档）。
func EffectiveRisk(t Tool) RiskLevel {
	d, ok := t.(RiskDeclarer)
	if !ok {
		return RiskHigh
	}
	switch d.RiskLevel() {
	case RiskLow:
		return RiskLow
	case RiskHigh:
		return RiskHigh
	default:
		// 词表外值（拼写错误/自造档位）不得静默降级，按高危兜底。
		return RiskHigh
	}
}

// IsReadOnlyRisk 生效风险级是否为低危（只读）——放行面判读的单源入口。
func IsReadOnlyRisk(t Tool) bool {
	return EffectiveRisk(t) == RiskLow
}
