package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

// 时间字段损坏时应返回错误，而不是静默回落到零值时间。
func TestAssembleTask_InvalidTimeReturnsError(t *testing.T) {
	valid := time.Now().UTC().Format(time.RFC3339Nano)
	cases := []struct {
		name     string
		created  string
		updated  string
		started  sql.NullString
		finished sql.NullString
	}{
		{name: "created 损坏", created: "not-a-time", updated: valid},
		{name: "updated 损坏", created: valid, updated: "garbage"},
		{name: "started 损坏", created: valid, updated: valid, started: sql.NullString{String: "bad", Valid: true}},
		{name: "finished 损坏", created: valid, updated: valid, finished: sql.NullString{String: "bad", Valid: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := assembleTask("id", "10.0.0.1", "[]", "cmd", "", "", "", 22, "pending", 0, "", "",
				tc.created, tc.updated, tc.started, tc.finished)
			if err == nil {
				t.Fatal("时间解析失败应返回错误")
			}
		})
	}
}

// RFC3339（无纳秒）格式仍应被接受，保持向后兼容。
func TestAssembleTask_AcceptsRFC3339(t *testing.T) {
	ts := "2026-08-20T10:00:00Z"
	tk, err := assembleTask("id", "10.0.0.1", "[]", "cmd", "", "", "", 22, "pending", 0, "", "",
		ts, ts, sql.NullString{String: ts, Valid: true}, sql.NullString{String: ts, Valid: true})
	if err != nil {
		t.Fatalf("assembleTask: %v", err)
	}
	want, _ := time.Parse(time.RFC3339, ts)
	if !tk.CreatedAt.Equal(want) || !tk.UpdatedAt.Equal(want) {
		t.Fatalf("时间解析结果不符: created=%v updated=%v", tk.CreatedAt, tk.UpdatedAt)
	}
	if tk.StartedAt == nil || tk.FinishedAt == nil {
		t.Fatal("StartedAt/FinishedAt 应被解析")
	}
}

// started_at / finished_at 为空字符串（formatPtrTime 对 nil 的输出）时应视为未设置。
func TestAssembleTask_EmptyOptionalTimes(t *testing.T) {
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	tk, err := assembleTask("id", "10.0.0.1", "[]", "cmd", "", "", "", 22, "pending", 0, "", "",
		ts, ts, sql.NullString{String: "", Valid: true}, sql.NullString{String: "", Valid: true})
	if err != nil {
		t.Fatalf("assembleTask: %v", err)
	}
	if tk.StartedAt != nil || tk.FinishedAt != nil {
		t.Fatal("空时间字符串应视为未设置，而非解析错误")
	}
}

// 未设置可选时间的任务经 Put/Get 往返后不应报错，也不应得到零值时间。
// Put 会把 nil 的 StartedAt/FinishedAt 写成空字符串，读回时须视为未设置。
func TestTaskStore_RoundTripWithoutOptionalTimes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "roundtrip.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	now := time.Now().UTC()
	if err := s.Put(&model.Task{
		ID: "t1", IP: "10.0.0.1", Command: "echo hi",
		Status: model.StatusPending, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	got, err := s.Get("t1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.StartedAt != nil || got.FinishedAt != nil {
		t.Fatal("未设置的时间字段应为 nil")
	}
}
