package db

import (
	"strings"
	"testing"
)

// TestSQLiteDSN：生产 DSN 必须同时带 WAL / busy_timeout / immediate 事务三项。
// 缺 immediate 时，WAL 下"先 SELECT 再 INSERT"的事务升级写锁会返回
// SQLITE_BUSY_SNAPSHOT（busy_timeout 对它无效），并发写瞬时失败。
func TestSQLiteDSN(t *testing.T) {
	dsn := sqliteDSN("/data/app.db")
	for _, want := range []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=synchronous(NORMAL)",
		"_txlock=immediate",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("dsn %q missing %q", dsn, want)
		}
	}
	// 调用方显式配置的 DSN 原样透传。
	explicit := "file:/x.db?_pragma=busy_timeout(1)"
	if got := sqliteDSN(explicit); got != explicit {
		t.Fatalf("explicit dsn must pass through, got %q", got)
	}
}
