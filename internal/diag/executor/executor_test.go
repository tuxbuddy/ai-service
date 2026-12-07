package executor

import "testing"

func TestNormalizeHosts(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, nil},
		{"dedup", []string{"1.1.1.1", "1.1.1.1", "2.2.2.2"}, []string{"1.1.1.1", "2.2.2.2"}},
		{"trim", []string{"  1.1.1.1  ", "", "2.2.2.2"}, []string{"1.1.1.1", "2.2.2.2"}},
		{"order", []string{"b", "a", "b"}, []string{"b", "a"}},
	}
	for _, c := range cases {
		got := NormalizeHosts(c.in)
		if len(got) != len(c.want) {
			t.Errorf("%s: len=%d want %d (%v)", c.name, len(got), len(c.want), got)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s[%d]=%q want %q", c.name, i, got[i], c.want[i])
			}
		}
	}
}

func TestRedact(t *testing.T) {
	cases := []struct {
		in     string
		leaked string
	}{
		{"token=sk-abcdefghijklmnopqrstuvwxyz", "sk-abcdef"},
		{"Authorization: Bearer eyJabc.eyJdef.ghi", "eyJabc"},
		{"api_key=secret123", "secret123"},
		{"user_id=42", "user_id=42"},
		{"X-User-Name: admin", "admin"},
	}
	for _, c := range cases {
		out := Redact(c.in)
		if contains(out, c.leaked) {
			t.Errorf("Redact(%q) leaked %q: %q", c.in, c.leaked, out)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
