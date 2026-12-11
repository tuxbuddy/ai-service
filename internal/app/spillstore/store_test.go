package spillstore

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestPutPageRoundtripAndIsolation：落档 → 分页取回；会话隔离（跨会话读
// 不到）与定位符守卫（路径逃逸拒收）。
func TestPutPageRoundtripAndIsolation(t *testing.T) {
	st := New(t.TempDir())
	if !st.Enabled() {
		t.Fatal("store with root must be enabled")
	}
	if err := st.Put("s1", "m1", "原文内容"); err != nil {
		t.Fatalf("put: %v", err)
	}
	page, err := st.Page("s1", "m1", 0, 1024)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if page.Content != "原文内容" || !page.EOF || page.Total != int64(len("原文内容")) {
		t.Fatalf("roundtrip mismatch: %+v", page)
	}
	// 会话隔离：另一会话同名定位符读不到。
	if _, err := st.Page("s2", "m1", 0, 1024); err == nil {
		t.Fatal("cross-session read must fail")
	}
	// 定位符守卫：路径逃逸在写读两侧都拒。
	if err := st.Put("s1", "../evil", "x"); err == nil {
		t.Fatal("bad file name must be rejected on write")
	}
	if _, err := st.Page("s1", "../evil", 0, 10); err == nil {
		t.Fatal("bad locator must be rejected on read")
	}
	if err := st.Put("", "m1", "x"); err == nil {
		t.Fatal("empty session id must be rejected")
	}
}

// TestPruneAllRemovesExpiredAndEmptyDirs：按龄收敛 + 空会话目录顺手删。
func TestPruneAllRemovesExpiredAndEmptyDirs(t *testing.T) {
	dir := t.TempDir()
	st := New(dir)
	if err := st.Put("s1", "m1", "old"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "s1", "m1")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	st.PruneAll(KeepNewest, TTL)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("expired spill must be pruned, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "s1")); !os.IsNotExist(err) {
		t.Fatalf("empty session dir must be removed, stat err=%v", err)
	}
}

// TestDisabledStoreShortCircuits：nil / 空 root 面全部短路。
func TestDisabledStoreShortCircuits(t *testing.T) {
	var st *Store
	if st.Enabled() {
		t.Fatal("nil store must be disabled")
	}
	if err := st.Put("s", "n", "c"); err == nil {
		t.Fatal("nil store put must fail")
	}
	if New("  ").Enabled() {
		t.Fatal("blank root must be disabled")
	}
}
