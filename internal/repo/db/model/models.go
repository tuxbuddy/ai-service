// Package model GORM 模型：对齐上游 ai-service MySQL schema
// （sql/0001_initial_schema.up.sql），SQLite / MySQL / PostgreSQL 通用。
package model

import "time"

// V2Session 会话主表（v2_sessions）。
type V2Session struct {
	SessionID    string `gorm:"column:session_id;primaryKey;size:64"`
	UserID       string `gorm:"column:user_id;size:128;index:idx_v2s_user_status,priority:1"`
	UserFullName string `gorm:"column:user_full_name;size:255"`
	Summary      string `gorm:"column:summary;type:text"`
	// Title 列表用短标题（首问生成，≤24 字）；Summary 只服务上下文压缩，两者不可混用。
	Title string `gorm:"column:title;size:128"`
	// Status 会话状态：0=active 1=closed（对齐上游 INT 语义）。
	Status int `gorm:"column:status;default:0;index:idx_v2s_user_status,priority:2"`
	// EnabledMCPTools 启用的 MCP 工具名列表（JSON 数组字符串）。
	EnabledMCPTools string `gorm:"column:enabled_mcp_tools;type:text"`
	// Pinned 置顶：列表排序优先于 updated_at，跨设备一致。
	Pinned   bool       `gorm:"column:pinned;default:false"`
	PinnedAt *time.Time `gorm:"column:pinned_at"`
	// CancelRequestedAt 请求取消时间；非空 = 会话流需尽快终止。
	CancelRequestedAt *time.Time `gorm:"column:cancel_requested_at"`
	// ProfileName 绑定的 Agent Profile（issue #4；空 = 缺省行为）。
	ProfileName string    `gorm:"column:profile_name;size:64"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime;index"`
}

func (V2Session) TableName() string { return "v2_sessions" }

// 会话状态常量。
const (
	SessionStatusActive int = 0
	SessionStatusClosed int = 1
)

// V2SessionMessage 会话消息（v2_session_messages）；seq 会话内单调递增。
type V2SessionMessage struct {
	ID      int64  `gorm:"column:id;primaryKey;autoIncrement"`
	Session string `gorm:"column:session_id;size:64;uniqueIndex:uniq_v2m_session_seq,priority:1"`
	// MessageID 消息全局 ID（uuid）。
	MessageID string `gorm:"column:message_id;size:64;index"`
	// Role user | assistant | system | tool。
	Role string `gorm:"column:role;size:32"`
	// Content 文本正文。
	Content string `gorm:"column:content;type:text"`
	// Reasoning 思考过程（deep think / reasoning_content）。
	Reasoning string `gorm:"column:reasoning;type:text"`
	// Parts 多模态内容片段（原始 JSON 数组；可空）。
	Parts string `gorm:"column:parts;type:text"`
	// ConfirmRequest 用户确认请求（原始 JSON；可空）。工具确认流写入。
	ConfirmRequest string `gorm:"column:confirm_request;type:text"`
	// Extra 附加元数据（原始 JSON；可空）。
	Extra string `gorm:"column:extra;type:text"`
	// Timestamp 毫秒时间戳。
	Timestamp int64 `gorm:"column:timestamp"`
	Seq       int   `gorm:"column:seq;uniqueIndex:uniq_v2m_session_seq,priority:2"`
}

func (V2SessionMessage) TableName() string { return "v2_session_messages" }

// V2AIAttachment 聊天附件（v2_ai_attachments）：元数据与解析文本落库，
// 原始文件落磁盘（路径在 DataDir），按用户隔离。
type V2AIAttachment struct {
	ID        string    `gorm:"column:id;primaryKey;size:64"`
	UserID    string    `gorm:"column:user_id;size:128;index"`
	Name      string    `gorm:"column:name;size:255"`
	MIME      string    `gorm:"column:mime;size:128"`
	Kind      string    `gorm:"column:kind;size:32"`
	Path      string    `gorm:"column:path;size:512"`
	Size      int64     `gorm:"column:size"`
	Text      string    `gorm:"column:text;type:longtext"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime"`
}

func (V2AIAttachment) TableName() string { return "v2_ai_attachments" }

// ChatSession 旧版 v1 会话表（chat_sessions），保留最小兼容面。
type ChatSession struct {
	SessionID string    `gorm:"column:session_id;primaryKey;size:64"`
	StaffName string    `gorm:"column:staff_name;size:128"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime"`
}

func (ChatSession) TableName() string { return "chat_sessions" }

// UserPreference 用户偏好（user_preferences）：启用的 MCP 工具列表。
type UserPreference struct {
	UserID          string    `gorm:"column:user_id;primaryKey;size:128"`
	EnabledMCPTools string    `gorm:"column:enabled_mcp_tools;type:text"`
	CreatedAt       time.Time `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt       time.Time `gorm:"column:updated_at;autoUpdateTime"`
}

func (UserPreference) TableName() string { return "user_preferences" }

// AgentLog 请求审计日志（agent_logs）。
type AgentLog struct {
	ID          int64  `gorm:"column:id;primaryKey;autoIncrement"`
	Session     string `gorm:"column:session_id;size:64;index"`
	UserID      string `gorm:"column:user_id;size:128;index"`
	RequestType string `gorm:"column:request_type;size:64"`
	Type        string `gorm:"column:type;size:64"`
	// RequestTime 毫秒时间戳（对齐上游 BIGINT）。
	RequestTime int64  `gorm:"column:request_time;index"`
	StartedAt   int64  `gorm:"column:started_at"`
	EndedAt     int64  `gorm:"column:ended_at"`
	Payload     string `gorm:"column:payload;type:text"`
}

func (AgentLog) TableName() string { return "agent_logs" }

// AgentMemory 机器记忆（agent_memory）。
type AgentMemory struct {
	ID        int64  `gorm:"column:id;primaryKey;autoIncrement"`
	UserID    string `gorm:"column:user_id;size:128;index:idx_am_user_updated,priority:1"`
	MachineIP string `gorm:"column:machine_ip;size:64;index"`
	Title     string `gorm:"column:title;size:255"`
	Content   string `gorm:"column:content;type:text"`
	// Tags JSON 数组字符串。
	Tags      string    `gorm:"column:tags;type:text"`
	Payload   string    `gorm:"column:payload;type:text"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime;index:idx_am_user_updated,priority:2"`
}

func (AgentMemory) TableName() string { return "agent_memory" }

// AgentProfile Agent Profile 配置化定义（issue #4：专业运维 Agent 的
// 工具集/技能/策略/预算声明——配置即生效，增删不改二进制、不动主链路）。
// 列为 JSON 数组字符串（与 EnabledMCPTools 同形态）。
type AgentProfile struct {
	ID          uint   `gorm:"column:id;primaryKey;autoIncrement"`
	Name        string `gorm:"column:name;size:64;uniqueIndex"` // slug：绑定与路由键
	DisplayName string `gorm:"column:display_name;size:128"`
	Description string `gorm:"column:description;type:text"`
	// SystemPrompt 系统提示覆盖（空 = 沿用服务配置身份段）。
	SystemPrompt string `gorm:"column:system_prompt;type:text"`
	// Skills 技能名清单（JSON 数组；空 = 沿用缺省 always 注入面）。
	Skills string `gorm:"column:skills;type:text"`
	// ToolsetAllow / ToolsetDeny 工具集（JSON 数组；allow 空 = 不限定）。
	ToolsetAllow string `gorm:"column:toolset_allow;type:text"`
	ToolsetDeny  string `gorm:"column:toolset_deny;type:text"`
	// PolicyMode / PolicyAllow / PolicyDeny permgate 覆盖（JSON 数组；
	// 空字段沿用服务配置——profile 只收窄不放行）。
	PolicyMode  string `gorm:"column:policy_mode;size:16"`
	PolicyAllow string `gorm:"column:policy_allow;type:text"`
	PolicyDeny  string `gorm:"column:policy_deny;type:text"`
	// Model 模型提示（空 = 沿用请求/缺省选择）。
	Model string `gorm:"column:model;size:128"`
	// 预算/时限缺省（0 = 沿用服务配置）。
	MaxToolHops        int       `gorm:"column:max_tool_hops"`
	MaxToolCalls       int       `gorm:"column:max_tool_calls"`
	SessionDeadlineSec int       `gorm:"column:session_deadline_sec"`
	CreatedAt          time.Time `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt          time.Time `gorm:"column:updated_at;autoUpdateTime"`
}

func (AgentProfile) TableName() string { return "agent_profiles" }
