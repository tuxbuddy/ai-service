package mcp

import (
	"strings"
	"testing"
)

func TestReadStderrLinesCapsOverlongLine(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	r := strings.NewReader(long + "\nsecond\n")
	var got []string
	readStderrLines(r, func(line string) { got = append(got, line) })
	if len(got) != 2 {
		t.Fatalf("lines = %d, want 2", len(got))
	}
	if len(got[0]) > maxStderrLineBytes+64 {
		t.Fatalf("overlong line not capped: len=%d", len(got[0]))
	}
	if !strings.Contains(got[0], "truncated") {
		t.Fatalf("overlong line missing truncation marker")
	}
	if got[1] != "second" {
		t.Fatalf("second line = %q", got[1])
	}
}
