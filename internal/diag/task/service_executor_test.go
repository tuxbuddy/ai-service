package task

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/executor"
	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
	"github.com/tuxbuddy/tuxai-service/internal/diag/store"
)

// newTestStore 构造临时 SQLite TaskStore。
func newTestStore(t *testing.T) *store.TaskStore {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

// fakeExecutor 用于验证 Service.runAsync 的状态映射。
type fakeExecutor struct {
	result *executor.ExecuteResult
	err    error
}

func (f *fakeExecutor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	return f.result, f.err
}

func newServiceWithFake(t *testing.T, res *executor.ExecuteResult) (*Service, func()) {
	t.Helper()
	st := newTestStore(t)
	fe := &fakeExecutor{result: res}
	svc := NewService(st, fe, 5*time.Second, nil, map[string][]string{}, 10, nil)
	return svc, func() { _ = st.Close() }
}

// waitForStatus 轮询任务直至终态或超时。
func waitForStatus(t *testing.T, svc *Service, id string) *model.Task {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := svc.Get(id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		switch got.Status {
		case model.StatusSuccess, model.StatusFailed, model.StatusTimeout, model.StatusDispError:
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("task did not reach terminal status")
	return nil
}

func TestRunAsync_Success(t *testing.T) {
	res := &executor.ExecuteResult{Status: model.StatusSuccess, Output: "ok", ExitCode: 0}
	svc, cleanup := newServiceWithFake(t, res)
	defer cleanup()
	tt, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "echo"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got := waitForStatus(t, svc, tt.ID)
	if got.Status != model.StatusSuccess {
		t.Errorf("status=%s want success", got.Status)
	}
	if got.Output != "ok" {
		t.Errorf("output=%q want ok", got.Output)
	}
}

func TestRunAsync_Failed(t *testing.T) {
	res := &executor.ExecuteResult{Status: model.StatusFailed, Output: "boom", ExitCode: 7}
	svc, cleanup := newServiceWithFake(t, res)
	defer cleanup()
	tt, _ := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "false"})
	got := waitForStatus(t, svc, tt.ID)
	if got.Status != model.StatusFailed {
		t.Errorf("status=%s want failed", got.Status)
	}
	if got.ExitCode != 7 {
		t.Errorf("exit=%d want 7", got.ExitCode)
	}
}

func TestRunAsync_Timeout(t *testing.T) {
	res := &executor.ExecuteResult{Status: model.StatusTimeout, Output: "partial", ExitCode: 124}
	svc, cleanup := newServiceWithFake(t, res)
	defer cleanup()
	tt, _ := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "sleep"})
	got := waitForStatus(t, svc, tt.ID)
	if got.Status != model.StatusTimeout {
		t.Errorf("status=%s want timeout", got.Status)
	}
}

func TestRunAsync_DispatchError(t *testing.T) {
	res := &executor.ExecuteResult{Status: model.StatusDispError, Msg: "unknown ips"}
	svc, cleanup := newServiceWithFake(t, res)
	defer cleanup()
	tt, _ := svc.Create(CreateRequest{IP: "10.0.0.99", Command: "echo"})
	got := waitForStatus(t, svc, tt.ID)
	if got.Status != model.StatusDispError {
		t.Errorf("status=%s want dispatch_error", got.Status)
	}
	if got.Msg != "unknown ips" {
		t.Errorf("msg=%q want unknown ips", got.Msg)
	}
}

// 兼容性：SSHPort 字段保留（仅对实现 SSHPortOverrider 的后端生效，tms/fake 忽略不报错）。
func TestCreate_SSHPortValidation(t *testing.T) {
	svc, cleanup := newServiceWithFake(t, &executor.ExecuteResult{Status: model.StatusSuccess})
	defer cleanup()
	if _, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "echo", SSHPort: 99999}); err == nil {
		t.Error("expected error for ssh_port out of range")
	}
}
