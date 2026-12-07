package model

import "time"

// TaskStatus 表示任务终态（OpenAPI 网关兼容语义）。
type TaskStatus string

const (
	StatusPending   TaskStatus = "pending"
	StatusRunning   TaskStatus = "running"
	StatusSuccess   TaskStatus = "success"
	StatusFailed    TaskStatus = "failed"
	StatusTimeout   TaskStatus = "timeout"
	StatusDispError TaskStatus = "dispatch_error"
)

type Task struct {
	ID         string     `json:"id"`
	IP         string     `json:"ip"`
	Targets    []string   `json:"targets,omitempty"`
	// SSHPort 为本任务覆盖的 SSH 端口（0 表示仅用 config 中 ansible.port / per_host.port）。
	SSHPort    int        `json:"ssh_port,omitempty"`
	Command    string     `json:"command"`
	PresetID   string     `json:"preset_id,omitempty"`
	Title      string     `json:"title,omitempty"`
	ParamsJSON string     `json:"params_json,omitempty"`
	Status     TaskStatus `json:"status"`
	ExitCode   int        `json:"exit_code,omitempty"`
	Output     string     `json:"output,omitempty"`
	Msg        string     `json:"msg,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}
