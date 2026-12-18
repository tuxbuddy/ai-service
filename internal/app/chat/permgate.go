// permgate.go — 工具调用许可判定（guardx/permgate 判据单源）。
//
// 谁在什么模式下对什么输入得到 allow/ask/deny：15 段优先级状态机
// （顺序踩坑固化，勿在调用侧重排）。与工具自报能力融合：
//   - NeedsConfirm(args) → Capability.AlwaysAsk（逐次确认，不可被模式/白名单绕过）
//   - ReadOnly() bool    → Capability.ReadOnly（只读档放行面）
//
// 零值配置（判定链未启用）不默认放行（issue #10 收敛，fail closed）：按
// 工具风险级分档（单源 tools.EffectiveRisk）——low 放行，高危/未声明走审批；
// 显式配置走判定链，行为与配置前一致。
//
// 会话钥匙：Ask 挂起、用户批准后 AllowForSession——本会话同类调用不再问。
package chat

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/oagentkit/guardx/permgate"
	"github.com/oekit/authx/uidgen"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// confirmVerdict 许可判定三态（checkConfirm 返回）。
type confirmVerdict int

const (
	verdictAllow confirmVerdict = iota // 放行：直接执行
	verdictAsk                         // 询问：挂起 user_confirm
	verdictDeny                        // 拒绝：不执行，回灌模型
)

// ruleUnknownTool 未注册工具的拒绝规则位：Reason 里放的是结构化纠正建议
// （{"error":"unknown_tool","candidates":[...]}），回喂时原样透出。
const ruleUnknownTool = "tool.unknown"

// newPermgate 从配置构造许可判定服务。
// OnConfigWarn 走 logx（fail-loud：清单外字段的内容级规则静默失配是
// deny 规则最坏的失效形态，必须有告警出口）。
func newPermgate(cfg conf.PermgateConfig, logger logx.Logger) *permgate.Service {
	allowed := map[string]bool{}
	for _, t := range cfg.AllowedTools {
		allowed[t] = true
	}
	disallowed := map[string]bool{}
	for _, t := range cfg.DisallowedTools {
		disallowed[t] = true
	}
	return &permgate.Service{
		AllowedTools:    allowed,
		DisallowedTools: disallowed,
		SubjectKeys:     cfg.SubjectKeys,
		ProjectRules:    toRuleset(cfg.Rules),
		OnConfigWarn:    func(msg string) { logger.Warn("permgate config", "msg", msg) },
	}
}

// toRuleset 三档规则转换。
func toRuleset(rc conf.PermgateRulesConfig) permgate.Ruleset {
	return permgate.Ruleset{
		Allow: toRules(rc.Allow),
		Ask:   toRules(rc.Ask),
		Deny:  toRules(rc.Deny),
	}
}

func toRules(in []conf.PermgateRuleConfig) []permgate.Rule {
	out := make([]permgate.Rule, 0, len(in))
	for _, r := range in {
		out = append(out, permgate.Rule{ToolName: r.Tool, Content: r.Content})
	}
	return out
}

// toolCapability 工具自报能力 → permgate.Capability（可选接口融合）。
func toolCapability(t tools.Tool, args json.RawMessage) permgate.Capability {
	cap := permgate.Capability{}
	if nc, ok := t.(interface{ NeedsConfirm(json.RawMessage) bool }); ok {
		cap.AlwaysAsk = nc.NeedsConfirm(args)
	}
	if ro, ok := t.(interface{ ReadOnly() bool }); ok {
		cap.ReadOnly = ro.ReadOnly()
	}
	return cap
}

// permgateConfigured 判定配置是否非零值（决定是否启用判定链）。
// 返回 false 不等于放行：零值分支在 checkConfirm 里按风险级 fail-closed 收敛
// （issue #10），只有显式配置才走判定链。
func permgateConfigured(cfg conf.PermgateConfig) bool {
	return cfg.Mode != "" && cfg.Mode != "default" ||
		len(cfg.AllowedTools) > 0 || len(cfg.DisallowedTools) > 0 ||
		len(cfg.SubjectKeys) > 0 ||
		len(cfg.Rules.Allow) > 0 || len(cfg.Rules.Ask) > 0 || len(cfg.Rules.Deny) > 0
}

// checkConfirm 许可判定三态：
//   - permgate.Check（配置驱动：白/黑名单、三档规则、模式、会话钥匙）优先；
//   - 工具 NeedsConfirm 经 Capability.AlwaysAsk 融合进判定链第一段；
//   - unknown tool → Deny（与 invoke tool-exists 环同口径）。
//
// Ask 分支保留挂起落库（confirmID + parts 片段，控制台回放可重建卡片）。
func (s *Service) checkConfirm(ctx context.Context, tc llm.ToolCall, sess *session.Session, tctx *tools.ToolContext) (confirmVerdict, string, permgate.Decision) {
	// 工具名归一（issue #11）：旧词形/裸名先落到现名，判定、挂起卡片与
	// 执行面拿到的恒是注册表里的名字。
	tc.Function.Name = s.resolveToolName(tc.Function.Name)
	t, ok := s.registry.Get(tc.Function.Name)
	if !ok {
		// 未注册：回结构化纠正建议（issue #11 判据2），不是一句裸中文。
		return verdictDeny, "", permgate.Decision{
			Behavior: permgate.Deny, RuleID: ruleUnknownTool,
			Reason: tools.UnknownToolResult(tc.Function.Name,
				tools.SuggestCandidates(tc.Function.Name, s.registry.Names(), 3)),
		}
	}
	p := profileFrom(ctx)
	// Profile 工具集（issue #4，执行面兜底）：模型请求了 Profile 不开放的
	// 工具 → 拒绝（与模型面过滤同源 ToolAllowed；模型面只是不展示，这里
	// 才是不可执行的硬边界）。
	if p != nil && !s.toolAllowedByProfile(p, tc.Function.Name) {
		return verdictDeny, "", permgate.Decision{
			Behavior: permgate.Deny,
			Reason:   "profile toolset: " + tc.Function.Name + " not allowed by agent profile",
		}
	}
	// Profile 策略名单直判（deny 压过一切；allow 非空必须在册）。名单覆盖
	// **不**激活整条判定链——否则缺省「放行」会被 permgate 的兜底 ask 意外
	// 收紧（只收窄不放行的口径见 docs：profile policy 只裁名单与模式）。
	if p != nil && p.Policy.Configured() {
		name := tc.Function.Name
		if slices.ContainsFunc(p.Policy.Deny, func(v string) bool {
			return s.resolveToolName(v) == name
		}) {
			return verdictDeny, "", permgate.Decision{
				Behavior: permgate.Deny,
				Reason:   "profile policy: " + name + " denied by agent profile",
			}
		}
		if len(p.Policy.Allow) > 0 && !slices.ContainsFunc(p.Policy.Allow, func(v string) bool {
			return s.resolveToolName(v) == name
		}) {
			return verdictDeny, "", permgate.Decision{
				Behavior: permgate.Deny,
				Reason:   "profile policy: " + name + " not in agent profile allowlist",
			}
		}
	}
	args := json.RawMessage(tc.Function.Arguments)
	cap := toolCapability(t, args)

	// 判定服务与模式（Profile 策略覆盖：空字段沿用配置——只收窄不放行；
	// 模式覆盖激活判定链，名单覆盖走上面的直判）。
	gate, mode, gateEnabled := s.gateFor(p)

	// 零值配置（issue #10 收敛，fail closed）：跳过判定链，但不再默认放行——
	// 按工具风险级分档（单源 tools.EffectiveRisk）：
	//   - 工具自报 NeedsConfirm → 恒问（逐次确认语义不变，压过低危放行）；
	//   - RiskLow（只读）→ 放行（零值配置下唯一免审批档）；
	//   - 高危 / 未声明风险级 → 走审批（挂起落库同 ask 路径，判据：
	//     未声明风险级的工具在零值配置下走审批）。
	// 显式配置（白/黑名单、三档规则、非 default 模式、Profile 模式覆盖）
	// 仍走下方判定链，行为与配置前一致。
	if !gateEnabled {
		if cap.AlwaysAsk {
			return s.askConfirm(tc, sess, tctx, args, permgate.Decision{
				Behavior: permgate.Ask, RuleID: "tool.alwaysAsk",
				Reason: "tool requires confirmation",
			})
		}
		if tools.IsReadOnlyRisk(t) {
			return verdictAllow, "", permgate.Decision{
				Behavior: permgate.Allow, RuleID: "risk.low",
				Reason: "零值配置：低危（只读）工具放行",
			}
		}
		return s.askConfirm(tc, sess, tctx, args, permgate.Decision{
			Behavior: permgate.Ask, RuleID: "risk.fail_closed",
			Reason: "零值配置 fail-closed：未声明/高危工具需审批",
		})
	}

	dec := gate.Check(ctx, tc.Function.Name, string(args), permgate.Mode(mode), cap)
	switch dec.Behavior {
	case permgate.Allow:
		return verdictAllow, "", dec
	case permgate.Deny:
		return verdictDeny, "", dec
	default: // permgate.Ask
		return s.askConfirm(tc, sess, tctx, args, dec)
	}
}

// askConfirm 挂起确认（confirmID + parts 片段落库 + SavePending 登记）。
func (s *Service) askConfirm(tc llm.ToolCall, sess *session.Session, tctx *tools.ToolContext,
	args json.RawMessage, dec permgate.Decision) (confirmVerdict, string, permgate.Decision) {
	confirmID := "cf_" + uidgen.UUIDWithHyphen()
	// 挂起标记写入消息流（持久化），确认后续跑时可回溯。
	// parts 里同时落一份 user_confirm 片段：刷新会话时历史回放才能重建确认卡片
	//（只写 confirm_request 的话，控制台拿不到 message/options，卡片会消失）。
	part := UserConfirmPart(confirmID, tc.Function.Name, args, confirmScope(tc, tctx))
	msgID := "msg_" + uidgen.UUIDWithHyphen()
	if _, err := s.sessions.AppendMessages(context.Background(), sess.SessionID, []*session.Message{{
		MessageID:      msgID,
		Role:           "assistant",
		Content:        "等待用户确认执行 " + tc.Function.Name,
		ConfirmRequest: mustJSON(map[string]any{"confirm_id": confirmID, "tool": tc.Function.Name}),
		Parts:          mustJSON([]any{part}),
	}}); err != nil {
		// 挂起消息落库失败=刷新后确认卡片消失（SavePending 仍在、流仍可续）——
		// 必须可见，不能静默。
		logx.Default().Warn("confirm pending message persist failed",
			logx.ErrKey, err, "session", sess.SessionID, "confirm_id", confirmID)
	}
	// 挂起登记（ResolveConfirm 消费；TTL 600s）。写入失败必须 fail-loud
	//（issue #2）：静默丢弃时用户点「确认」后控制面查无此单，确认流无声卡死。
	// 这里上抛为 deny（不执行 + 回灌用户可理解的原因），工具回合能感知并终止。
	if err := s.confirms.SavePending(&PendingConfirm{
		ConfirmID: confirmID,
		SessionID: sess.SessionID,
		ToolName:  tc.Function.Name,
		Arguments: args,
		ProjectID: tctx.ProjectID,
		MessageID: msgID,
		CreatedAt: time.Now(),
	}); err != nil {
		logx.Default().Warn("save pending confirm failed, deny tool call",
			logx.ErrKey, err, "tool", tc.Function.Name, "confirm_id", confirmID)
		return verdictDeny, "", permgate.Decision{
			Behavior: permgate.Deny,
			Reason:   "确认项登记失败（确认存储暂不可用），本次调用已拒绝，请稍后重试",
		}
	}
	return verdictAsk, confirmID, dec
}
