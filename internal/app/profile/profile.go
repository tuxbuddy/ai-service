// Package profile Agent Profile 配置化定义（issue #4）。
//
// 专业运维 Agent（Linux/Kubernetes/Network/…）不各建仓库：同一执行引擎按
// Profile 装载不同工具集、技能、策略与预算。Profile 是**声明数据**，增删
// 走 CRUD（GORM 表 agent_profiles），不改二进制、不动主链路。
//
// 生效面（chat 包在轮首解析会话绑定的 Profile）：
//   - SystemPrompt：系统提示身份段覆盖；
//   - Skills：always 注入面收窄为所选技能子集（引用 skills.Discover 条目）；
//   - ToolsetAllow/Deny：模型可见工具面 + 执行面兜底拒绝；
//   - Policy：permgate 白/黑名单/模式覆盖（只收窄不放行，空字段沿用配置）；
//   - Model / MaxToolHops / MaxToolCalls / SessionDeadlineSec：模型与预算缺省。
//
// 未绑定 Profile 的会话 = 现行为逐字节不变（缺省面）。
package profile

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// 存储层错误（errors.Is 判定）。
var (
	// ErrNotFound Profile 不存在。
	ErrNotFound = errors.New("profile: not found")
	// ErrInvalidName 名字不合 slug 词表（绑定与路由键，必须稳定可读）。
	ErrInvalidName = errors.New("profile: invalid name")
	// ErrDuplicate 同名 Profile 已存在。
	ErrDuplicate = errors.New("profile: already exists")
	// ErrUnavailable 存储未装配（db 未初始化）。
	ErrUnavailable = errors.New("profile: store unavailable")
)

// namePattern slug 词表：小写字母开头，[a-z0-9_-]，≤64。
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// ValidName 判名字是否合法（绑定/路由键的稳定词形）。
func ValidName(name string) bool { return namePattern.MatchString(name) }

// ProfilePolicy permgate 覆盖（空字段沿用服务配置——只收窄不放行）。
type ProfilePolicy struct {
	// Mode 会话模式覆盖（default / readonly / yolo；空 = 沿用配置）。
	Mode string `json:"mode,omitempty"`
	// Allow 配置级白名单覆盖（非空 = 替换配置白名单）。
	Allow []string `json:"allow,omitempty"`
	// Deny 配置级黑名单覆盖（非空 = 替换配置黑名单）。
	Deny []string `json:"deny,omitempty"`
}

// Configured 判策略是否有任何覆盖声明。
func (p ProfilePolicy) Configured() bool {
	return strings.TrimSpace(p.Mode) != "" || len(p.Allow) > 0 || len(p.Deny) > 0
}

// Profile 一个 Agent Profile（API 形态 + 轮首装配输入）。
type Profile struct {
	// Name slug：会话绑定键与路由键（ValidName）。
	Name string `json:"name"`
	// DisplayName 展示名（控制台选择器）。
	DisplayName string `json:"display_name,omitempty"`
	// Description 职责描述（审计面：这个 Agent 是干什么的）。
	Description string `json:"description,omitempty"`
	// SystemPrompt 系统提示覆盖（空 = 沿用服务配置身份段）。
	SystemPrompt string `json:"system_prompt,omitempty"`
	// Skills 技能名清单（引用 skills.Discover 条目；空 = 缺省 always 注入面）。
	Skills []string `json:"skills,omitempty"`
	// ToolsetAllow 模型可见 + 可执行的工具白名单（空 = 不限定）。
	ToolsetAllow []string `json:"toolset_allow,omitempty"`
	// ToolsetDeny 工具黑名单（压过 allow 与一切放行）。
	ToolsetDeny []string `json:"toolset_deny,omitempty"`
	// Policy permgate 覆盖（只收窄不放行）。
	Policy ProfilePolicy `json:"policy,omitempty"`
	// Model 模型提示（空 = 沿用请求/缺省选择）。
	Model string `json:"model,omitempty"`
	// MaxToolHops / MaxToolCalls 回合预算缺省（0 = 沿用服务配置）。
	MaxToolHops  int `json:"max_tool_hops,omitempty"`
	MaxToolCalls int `json:"max_tool_calls,omitempty"`
	// SessionDeadlineSec 会话墙钟缺省（0 = 沿用服务配置）。
	SessionDeadlineSec int `json:"session_deadline_sec,omitempty"`

	CreatedAt time.Time `json:"created_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Validate 校验声明自洽（CRUD 入口 fail-fast：坏配置不落库）。
func (p *Profile) Validate() error {
	if !ValidName(p.Name) {
		return ErrInvalidName
	}
	return nil
}

// ToolAllowed 工具集判定（执行面与模型面共用单源）：
// deny 压过一切；allow 非空时必须在册（不在册 = 不开放）。
func (p *Profile) ToolAllowed(name string) bool {
	if p == nil {
		return true
	}
	for _, d := range p.ToolsetDeny {
		if d == name {
			return false
		}
	}
	if len(p.ToolsetAllow) == 0 {
		return true
	}
	for _, a := range p.ToolsetAllow {
		if a == name {
			return true
		}
	}
	return false
}
