package ansible

import (
	"context"
	"os"
	"testing"
)

// 验证 AnsibleExecutor.WithSSHPort 合并任务级 SSH 端口覆盖（回归保护）。
func TestExecutor_WithSSHPort_MergedLookup(t *testing.T) {
	base := &HostSSH{Port: 22, User: "root"}
	e := NewExecutor(&DispatchConfig{Port: 22}, func(string) *HostSSH { return base })

	// 无端口覆盖：直接返回全局 lookup
	lookup := e.mergedLookup()
	if got := lookup("10.0.0.1"); got.Port != 22 {
		t.Errorf("base lookup port=%d want 22", got.Port)
	}

	// 端口覆盖 2222：合并后端口为 2222，其余沿用全局（user=root）
	e2 := e.WithSSHPort(2222).(*Executor)
	lookup2 := e2.mergedLookup()
	got := lookup2("10.0.0.1")
	if got.Port != 2222 {
		t.Errorf("merged port=%d want 2222", got.Port)
	}
	if got.User != "root" {
		t.Errorf("merged user=%q want root", got.User)
	}

	// 原始 executor 不被修改（不可变，并发安全）
	if e.sshPort != 0 {
		t.Errorf("original executor sshPort mutated: %d (want 0)", e.sshPort)
	}
}

// WithSSHPort 对未命中 per_host 的目标：返回仅含端口的 HostSSH。
func TestExecutor_WithSSHPort_NilBaseLookup(t *testing.T) {
	e := NewExecutor(&DispatchConfig{Port: 22}, func(string) *HostSSH { return nil })
	e2 := e.WithSSHPort(2222).(*Executor)
	got := e2.mergedLookup()("10.0.0.1")
	if got == nil || got.Port != 2222 {
		t.Fatalf("got=%+v want port 2222", got)
	}
}

// Execute 在缺配置 / 空目标时返回 dispatch_error，不 panic。
func TestExecutor_Execute_NilConfigAndEmptyTargets(t *testing.T) {
	e := NewExecutor(nil, nil)
	res, err := e.Execute(nil, []string{"10.0.0.1"}, "echo")
	if err != nil {
		t.Fatalf("err=%v want nil (err reserved for catastrophic)", err)
	}
	if res.Status != "dispatch_error" {
		t.Errorf("nil config status=%s want dispatch_error", res.Status)
	}

	e2 := NewExecutor(&DispatchConfig{Port: 22}, nil)
	res2, _ := e2.Execute(nil, nil, "echo")
	if res2.Status != "dispatch_error" {
		t.Errorf("empty targets status=%s want dispatch_error", res2.Status)
	}
}

func TestExecutor_Execute_CleansTaskDirOnRunError(t *testing.T) {
	workDir := t.TempDir()
	e := NewExecutor(&DispatchConfig{
		Binary:  "definitely-missing-ansible-binary",
		Port:    22,
		User:    "root",
		WorkDir: workDir,
	}, nil)

	res, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi")
	if err != nil {
		t.Fatalf("err=%v want nil", err)
	}
	if res.Status != "dispatch_error" {
		t.Fatalf("status=%s want dispatch_error", res.Status)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", workDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("task dir leaked under %s: %v", workDir, entries)
	}
}
