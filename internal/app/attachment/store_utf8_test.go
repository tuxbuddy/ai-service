package attachment

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestExtractTextUTF8BoundaryProbe 4096 字节探测边界切到多字节汉字时，
// 合法文本不能被误判为 binary。
func TestExtractTextUTF8BoundaryProbe(t *testing.T) {
	data := append(bytes.Repeat([]byte("a"), 4095), []byte("中文测试")...)
	kind, text := ExtractText("note.txt", "application/octet-stream", data)
	if kind != "text" {
		t.Fatalf("kind = %q, want text (valid UTF-8 file must not be misclassified)", kind)
	}
	if !utf8.ValidString(text) {
		t.Fatalf("extracted text is not valid UTF-8")
	}
}

// TestExtractTextTruncationStaysValidUTF8 MaxTextBytes 截断必须落在 rune
// 边界，不产生非法 UTF-8 尾字节。
func TestExtractTextTruncationStaysValidUTF8(t *testing.T) {
	data := append(bytes.Repeat([]byte("a"), MaxTextBytes-1), []byte("中文中文中文")...)
	kind, text := ExtractText("big.txt", "text/plain", data)
	if kind != "text" {
		t.Fatalf("kind = %q, want text", kind)
	}
	if !utf8.ValidString(text) {
		t.Fatalf("truncated text is not valid UTF-8")
	}
	if len(text) > MaxTextBytes {
		t.Fatalf("text len = %d, exceeds MaxTextBytes %d", len(text), MaxTextBytes)
	}
	if !strings.HasPrefix(text, "aaa") {
		t.Fatalf("unexpected text prefix")
	}
}
