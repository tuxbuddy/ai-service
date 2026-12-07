package ansible

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tuxbuddy/tuxai-service/internal/diag/executor"
	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

// Executor 将现有「写 inventory + ansible -m script」执行层封装为 executor.Executor，
// 作为 SSH+Ansible 回退/兼容后端。
type Executor struct {
	cfg     *DispatchConfig
	hostSSH func(string) *HostSSH
	// sshPort 任务级 SSH 端口覆盖（0 表示用 config 中 ansible.port / per_host.port）。
	sshPort int
}

// NewExecutor 创建 AnsibleExecutor。cfg 与 hostSSH 均可为 nil（执行时返回 dispatch_error）。
func NewExecutor(cfg *DispatchConfig, hostSSH func(string) *HostSSH) *Executor {
	return &Executor{cfg: cfg, hostSSH: hostSSH}
}

// WithSSHPort 实现 executor.SSHPortOverrider：返回带任务级端口覆盖的副本（不可变，并发安全）。
func (e *Executor) WithSSHPort(port int) executor.Executor {
	if port <= 0 || e == nil {
		return e
	}
	cp := *e
	cp.sshPort = port
	return &cp
}

// Execute 实现 executor.Executor。
func (e *Executor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	if e == nil || e.cfg == nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: "ansible config missing"}, nil
	}
	hosts := NormalizeHosts(targets)
	if len(hosts) == 0 {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: "任务缺少 targets"}, nil
	}

	taskDir, err := randomTaskDir(e.cfg.WorkDir)
	if err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: err.Error()}, nil
	}
	defer os.RemoveAll(taskDir)
	lookup := e.mergedLookup()
	if err := WriteTaskDirForHosts(taskDir, hosts, e.cfg, lookup); err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: err.Error()}, nil
	}
	scriptPath := filepath.Join(taskDir, "remote_diag.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: err.Error()}, nil
	}

	out, exit, runErr := RunScript(ctx, e.cfg, taskDir, scriptPath)
	res := &executor.ExecuteResult{Output: out}
	if runErr != nil {
		// 保持原有行为：ctx 超时与 ansible 调用错误统一映射为 dispatch_error。
		res.Status = model.StatusDispError
		res.Msg = runErr.Error()
		return res, nil
	}
	res.ExitCode = exit
	if exit != 0 {
		res.Status = model.StatusFailed
	} else {
		res.Status = model.StatusSuccess
	}
	return res, nil
}

// mergedLookup 在全局 hostSSH 之上合并本任务的 SSHPort 覆盖。
func (e *Executor) mergedLookup() func(string) *HostSSH {
	if e.sshPort <= 0 {
		return e.hostSSH
	}
	port := e.sshPort
	return func(h string) *HostSSH {
		base := e.hostSSH(h)
		if base == nil {
			return &HostSSH{Port: port}
		}
		m := *base
		m.Port = port
		return &m
	}
}

// randomTaskDir 在 workDir 下生成唯一任务目录名。
func randomTaskDir(workDir string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成任务目录: %w", err)
	}
	dir := filepath.Join(workDir, "task-"+hex.EncodeToString(b[:]))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}
