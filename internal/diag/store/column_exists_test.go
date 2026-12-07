package store

import (
	"path/filepath"
	"testing"
)

func openColumnTestStore(t *testing.T) *TaskStore {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "column.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// columnExists 应拒绝非法表名，避免 PRAGMA 拼接被误用。
func TestTaskStore_ColumnExistsRejectsInvalidTable(t *testing.T) {
	s := openColumnTestStore(t)

	for _, table := range []string{
		"tasks; DROP TABLE tasks",
		"tasks)--",
		"",
		"1tasks",
		"ta sks",
	} {
		if _, err := s.columnExists(table, "id"); err == nil {
			t.Errorf("columnExists(%q) 未报错，非法表名应被拒绝", table)
		}
	}
}

// 合法表名仍应正常工作。
func TestTaskStore_ColumnExistsAcceptsValidTable(t *testing.T) {
	s := openColumnTestStore(t)

	ok, err := s.columnExists("tasks", "ssh_port")
	if err != nil {
		t.Fatalf("columnExists: %v", err)
	}
	if !ok {
		t.Fatal("ssh_port 列应存在")
	}

	ok, err = s.columnExists("tasks", "no_such_column")
	if err != nil {
		t.Fatalf("columnExists: %v", err)
	}
	if ok {
		t.Fatal("no_such_column 不应存在")
	}
}
