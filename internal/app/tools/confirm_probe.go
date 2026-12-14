package tools

import (
	"context"
	"encoding/json"
	"os"
)

// ConfirmProbeEnv 是确认演练工具的开关（=1 时注册 confirm_probe）。
// 43 环境目前只有 manage_* 只读工具，没有需要二次确认的写操作；用这个无副作用的
// 演练工具验证「挂起 → 确认卡片 → 批准/拒绝 → 继续执行」整条链路。
const ConfirmProbeEnv = "AI_CONFIRM_PROBE"

// confirmProbeTool 演练工具：声明 NeedsConfirm，执行只回显，不改任何数据。
type confirmProbeTool struct{}

func (t *confirmProbeTool) Name() string { return "manage_confirm_probe" }

// RiskLevel 执行只回显、无副作用 → 低危（issue #10 矩阵）；NeedsConfirm
// 恒真压过低危放行（零值配置下仍逐次问，演练语义不变）。
func (t *confirmProbeTool) RiskLevel() RiskLevel { return RiskLow }

func (t *confirmProbeTool) Description() string {
	return "演练用工具：执行前必须由用户在控制台确认；执行结果只回显确认，不产生任何实际变更。"
}

func (t *confirmProbeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"reason":{"type":"string","description":"本次演练说明"}}}`)
}

// NeedsConfirm 恒为真：所有调用都要走用户确认。
func (t *confirmProbeTool) NeedsConfirm(json.RawMessage) bool { return true }

func (t *confirmProbeTool) Execute(_ context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	return map[string]any{"ok": true, "message": "confirm probe executed", "arguments": string(args)}, nil
}

// RegisterConfirmProbe 按环境开关注册演练工具；返回是否注册。
func RegisterConfirmProbe(reg *Registry) bool {
	if os.Getenv(ConfirmProbeEnv) != "1" {
		return false
	}
	reg.Register(&confirmProbeTool{})
	return true
}
