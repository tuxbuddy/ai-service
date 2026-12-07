package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

func newTestStore(t *testing.T) *TaskStore {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newTestTask(id string) *model.Task {
	now := time.Now().UTC()
	return &model.Task{
		ID:        id,
		IP:        "10.0.0.1",
		Targets:   []string{"10.0.0.1"},
		SSHPort:   22,
		Command:   "echo hi",
		Status:    model.StatusPending,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// Patch 修改 SSHPort 后应真正写回数据库，而不是被静默丢弃。
func TestTaskStore_PatchPersistsSSHPort(t *testing.T) {
	s := newTestStore(t)
	if err := s.Put(newTestTask("t1")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if err := s.Patch("t1", func(tk *model.Task) error {
		tk.SSHPort = 2222
		return nil
	}); err != nil {
		t.Fatalf("Patch: %v", err)
	}

	got, err := s.Get("t1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.SSHPort != 2222 {
		t.Fatalf("SSHPort=%d want 2222（Patch 未写回 ssh_port）", got.SSHPort)
	}
}

// Patch 的其余可变字段应与 Put 保持一致地持久化。
func TestTaskStore_PatchPersistsOtherFields(t *testing.T) {
	s := newTestStore(t)
	if err := s.Put(newTestTask("t2")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	finished := time.Now().UTC()
	if err := s.Patch("t2", func(tk *model.Task) error {
		tk.Status = model.StatusSuccess
		tk.ExitCode = 0
		tk.Output = "done"
		tk.SSHPort = 2200
		tk.FinishedAt = &finished
		return nil
	}); err != nil {
		t.Fatalf("Patch: %v", err)
	}

	got, err := s.Get("t2")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != model.StatusSuccess || got.Output != "done" || got.SSHPort != 2200 {
		t.Fatalf("Patch 未完整写回: %+v", got)
	}
	if got.FinishedAt == nil {
		t.Fatal("FinishedAt 未写回")
	}
}
