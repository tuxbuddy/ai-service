package task

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/executor"
	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
	"github.com/tuxbuddy/tuxai-service/internal/diag/store"
)

// blockingExecutor 阻塞直到 ctx 取消或 release 关闭，用于观察关闭时的生命周期。
type blockingExecutor struct {
	started  chan struct{}
	release  chan struct{}
	canceled atomic.Bool
	// finished 在 Execute 返回后置位，用于断言落库发生在 goroutine 结束前。
	finished atomic.Bool
}

func newBlockingExecutor() *blockingExecutor {
	return &blockingExecutor{started: make(chan struct{}, 1), release: make(chan struct{})}
}

func (b *blockingExecutor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		b.canceled.Store(true)
		b.finished.Store(true)
		return &executor.ExecuteResult{Status: model.StatusTimeout, Msg: "canceled"}, ctx.Err()
	case <-b.release:
		b.finished.Store(true)
		return &executor.ExecuteResult{Status: model.StatusSuccess, Output: "ok"}, nil
	}
}

func newServiceWithExecutor(t *testing.T, exec executor.Executor) (*Service, *store.TaskStore) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "shutdown.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewService(st, exec, 30*time.Second, nil, map[string][]string{}, 10, nil), st
}

// Shutdown 应取消正在运行的后台任务，并等待其完成落库后再返回。
func TestService_ShutdownCancelsAndWaitsRunningTask(t *testing.T) {
	be := newBlockingExecutor()
	svc, _ := newServiceWithExecutor(t, be)

	tk, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "sleep"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	select {
	case <-be.started:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未启动")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if !be.canceled.Load() {
		t.Error("后台任务未收到取消信号")
	}
	// Shutdown 返回后 goroutine 必须已结束，任务状态也应已落库为终态。
	got, err := svc.Get(tk.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status == model.StatusRunning || got.Status == model.StatusPending {
		t.Errorf("Shutdown 后任务状态仍为 %s，应已落终态", got.Status)
	}
	if got.FinishedAt == nil {
		t.Error("Shutdown 后任务缺少 FinishedAt")
	}
}

// Shutdown 后不应再接受新任务。
func TestService_CreateRejectedAfterShutdown(t *testing.T) {
	be := newBlockingExecutor()
	close(be.release) // 任务立即完成
	svc, _ := newServiceWithExecutor(t, be)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if _, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "echo"}); err == nil {
		t.Fatal("Shutdown 后 Create 应返回错误")
	} else if !errors.Is(err, ErrShuttingDown) {
		t.Errorf("err=%v，应为 ErrShuttingDown", err)
	}
}

// 后台任务卡住不退出时，Shutdown 应在 ctx 超时后返回错误而非永久阻塞。
func TestService_ShutdownRespectsContextDeadline(t *testing.T) {
	stuck := &stuckExecutor{started: make(chan struct{}, 1)}
	svc, _ := newServiceWithExecutor(t, stuck)

	if _, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "sleep"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	select {
	case <-stuck.started:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未启动")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := svc.Shutdown(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("后台任务未退出时 Shutdown 应返回错误")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Shutdown 耗时 %v，未遵守 ctx 截止时间", elapsed)
	}
	close(stuck.done) // 释放卡住的 goroutine，避免影响后续用例
}

// stuckExecutor 忽略 ctx 取消，模拟无法及时退出的后台任务。
type stuckExecutor struct {
	started chan struct{}
	done    chan struct{}
}

func (s *stuckExecutor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	if s.done == nil {
		s.done = make(chan struct{})
	}
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.done
	return &executor.ExecuteResult{Status: model.StatusSuccess}, nil
}

// 正常完成的任务不应受 Shutdown 影响，Shutdown 应立即返回。
func TestService_ShutdownWithNoRunningTasks(t *testing.T) {
	be := newBlockingExecutor()
	close(be.release)
	svc, _ := newServiceWithExecutor(t, be)

	tk, err := svc.Create(CreateRequest{IP: "10.0.0.1", Command: "echo"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 先等任务自然完成，再关闭：验证 Shutdown 不会影响已终态的任务。
	waitForStatus(t, svc, tk.ID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("无在途任务时 Shutdown 耗时 %v，应立即返回", elapsed)
	}

	got, err := svc.Get(tk.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != model.StatusSuccess {
		t.Errorf("status=%s want success", got.Status)
	}
}

// 重复调用 Shutdown 应幂等，不 panic。
func TestService_ShutdownIdempotent(t *testing.T) {
	be := newBlockingExecutor()
	close(be.release)
	svc, _ := newServiceWithExecutor(t, be)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		if err := svc.Shutdown(ctx); err != nil {
			t.Fatalf("第 %d 次 Shutdown: %v", i+1, err)
		}
	}
}
