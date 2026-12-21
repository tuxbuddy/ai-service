package tools

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateKeepsValidUTF8(t *testing.T) {
	got := truncate("中文中文中文", 4)
	if !utf8.ValidString(got) {
		t.Fatalf("truncate produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("truncate missing suffix: %q", got)
	}
	// 4 bytes 只能放下一个 3 字节汉字，不能出现半个汉字。
	if got != "中..." {
		t.Fatalf("truncate = %q, want %q", got, "中...")
	}
}
