// Package tms 实现 Executor 接口的 TMS 后端：通过 旧系统控制面 tms/api HTTP 接口
// （agent mTLS 通道）下发 run_artifact 任务，替代 SSH+Ansible。
//
// 本包自包含与 旧系统 对接所需的请求/响应结构与 envelope 解析，不跨仓 import
// 旧系统 代码（参考 旧系统控制面/manager/backend/services/sysdiagnose/dependence/tms
// 与 tms/api/docs/api-reference.md、envelope-protocol.md 契约）。
package tms

import (
	"encoding/json"
	"strings"
)

// envelope 旧系统 所有 POST 接口的统一响应信封。
// code 可能是整数 0（部分接口）或字符串 "OK"（上传接口），两种形式均视为成功。
type envelope struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	TraceID string          `json:"trace_id,omitempty"`
	Data    json.RawMessage `json:"data"`
}

// isSuccess 判断业务语义是否成功（code 为 0 或 "OK"，大小写与空白不敏感）。
func (e *envelope) isSuccess() bool {
	s := strings.TrimSpace(strings.Trim(string(e.Code), `"`))
	return s == "0" || strings.EqualFold(s, "ok")
}

// ------------------------------ Publish ------------------------------

// targetsBody publish 的 targets 字段，仅支持按 IP 下发（publish 端点）。
type targetsBody struct {
	Ips []string `json:"ips,omitempty"`
}

// publishBody /ops_tasks/publish 请求体。
type publishBody struct {
	Action         string      `json:"action"`                    // 固定 "run_artifact"
	ArtifactMD5    string      `json:"artifact_md5"`              // 制品 MD5，由 Upload 返回
	ArgsB64        string      `json:"args_b64,omitempty"`        // base64 编码的脚本载荷
	Targets        targetsBody `json:"targets"`                   // 下发目标（仅 ips）
	TimeoutSeconds int         `json:"timeout_seconds,omitempty"` // 超时（秒），上限 1800
}

// publishResultData /ops_tasks/publish 响应 data。
type publishResultData struct {
	TaskID              string `json:"task_id"`       // 旧系统 主键（uuid）
	TaskIDInt64         uint64 `json:"task_id_int64"` // 稳定派生的 int64 主键
	AcceptedTargetCount int32  `json:"accepted_target_count"`
}

// ------------------------------ Query / Detail ------------------------------

// queryBody /ops_tasks/query 请求体。
type queryBody struct {
	TaskIDInt64 uint64 `json:"task_id_int64"`
}

// taskAggregate 查询接口返回的任务级聚合字段。
type taskAggregate struct {
	TaskIDInt64  uint64 `json:"task_id_int64"`
	DeployStatus string `json:"deploy_status"` // PENDING/DISPATCHING/RUNNING/SUCCESS/PARTIAL_SUCCESS/FAILED/CANCELED/TIMEOUT
	TotalNum     int64  `json:"total_num"`
	SuccNum      int64  `json:"succ_num"`
	FailNum      int64  `json:"fail_num"`
	RunningNum   int64  `json:"running_num"`
}

// queryResultData /ops_tasks/query 响应 data。
type queryResultData struct {
	Task taskAggregate `json:"task"`
}

// detailBody /ops_tasks/detail 请求体。
type detailBody struct {
	TaskIDInt64 uint64 `json:"task_id_int64"`
	Page        int    `json:"page"`
	PageSize    int    `json:"page_size"`
}

// detailTarget detail 响应中的单台目标机结果。
type detailTarget struct {
	AgentID         int64  `json:"agent_id"`
	IP              string `json:"ip"`
	DeployStatus    string `json:"deploy_status"` // SUCCESS/FAILED/RUNNING/PENDING/...
	ExitCode        int64  `json:"exit_code"`
	Output          string `json:"output"`
	OutputTruncated bool   `json:"output_truncated"`
	OutputRef       string `json:"output_ref"`
	ErrorMessage    string `json:"error_message"`
}

// detailResultData /ops_tasks/detail 响应 data。
type detailResultData struct {
	Task    taskAggregate  `json:"task"`
	Targets []detailTarget `json:"targets"`
	Total   int64          `json:"total"`
}

// ------------------------------ Upload ------------------------------

// uploadResultData /artifacts/upload 响应 data。
type uploadResultData struct {
	MD5 string `json:"md5"`
}
