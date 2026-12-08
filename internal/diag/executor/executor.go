// Package executor 定义指令下发后端抽象。
//
// 现有三个实现：
//   - internal/ansible.Executor：通过 ansible CLI ad-hoc script 模块经 SSH 执行（回退/兼容后端）；
//   - internal/tms.Executor：通过 旧系统控制面 TMS（agent mTLS 通道）下发 run_artifact 任务；
//   - internal/manage.Executor：通过 manage-service 原生 REST 下发 run_artifact ops 任务
//     （末端由其 agent 通道投递：legacy TCP 帧 + mTLS 推送或 HTTP 模式拉取）。
//
// task.Service 面向本接口编排（写脚本 -> Execute -> 落库），不再直接依赖具体后端，
// 从而可在「SSH+Ansible」与「agent 通道（tms / manage）」之间通过配置切换，并最终去除 SSH/Ansible 运行时依赖。
package executor

import (
	"context"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// Executor 指令下发后端抽象：在 targets 上执行 script，返回聚合结果。
//
// script 为将在目标机执行的 bash 正文（含 shebang 与 set +e 包装，由调用方组装）；
// 各实现自行决定承载方式（ansible 经 script 模块下发本地脚本；tms 经 args_b64 传入通用 run.sh 制品）。
//
// 返回的 *ExecuteResult 始终非 nil（即便出错也会给出可落库的终态）；
// error 仅用于真正异常且无法构造有意义结果的场景，调用方应在 result 为 nil 时回退使用。
type Executor interface {
	Execute(ctx context.Context, targets []string, script string) (*ExecuteResult, error)
}

// SSHPortOverrider 由支持「按任务覆盖 SSH 端口」的后端可选实现（目前仅 ansible）。
// 实现须返回新的 Executor 实例，避免并发任务共享可变状态。
// TMS 后端不实现本接口——任务级 ssh_port 在 agent 通道模式下无意义、被忽略。
type SSHPortOverrider interface {
	WithSSHPort(port int) Executor
}

// MachineResult 单台目标机的执行结果（TMS 后端逐机可解析；Ansible 后端通常聚合为单条）。
type MachineResult struct {
	IP       string `json:"ip"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
}

// ExecuteResult 聚合执行结果，供 task.Service 落库。
type ExecuteResult struct {
	// Results 逐机结果（可空）；用于结构化展示与测试断言，落库时由 Output 折叠。
	Results []MachineResult `json:"results,omitempty"`
	// Output 落库的合并输出（Ansible 为 ansible 合并 stdout/stderr；TMS 为逐机输出拼接）。
	Output string `json:"output"`
	// ExitCode 聚合退出码（全 0 为 0；任一非 0 取首个非 0；无退出码信息时按状态推断）。
	ExitCode int `json:"exit_code"`
	// Status 终态：success / failed / timeout / dispatch_error。
	Status model.TaskStatus `json:"status"`
	// Msg 失败或调度错误时的说明（脱敏，不含 token/secret/user_id）。
	Msg string `json:"msg,omitempty"`
}
