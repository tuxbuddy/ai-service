package catalog

import (
	"strings"
	"testing"

	"github.com/oekit/pkg/shellx"
)

func TestResolveRejectsBacktickParams(t *testing.T) {
	tests := []struct {
		name     string
		presetID string
		params   map[string]string
	}{
		{
			name:     "find_process proc_name",
			presetID: "find_process",
			params:   map[string]string{"proc_name": "nginx`id`"},
		},
		{
			name:     "mtr_probe target_ip",
			presetID: "mtr_probe",
			params:   map[string]string{"target_ip": "127.0.0.1`id`"},
		},
		{
			name:     "ping_host target_ip",
			presetID: "ping_host",
			params:   map[string]string{"target_ip": "127.0.0.1`id`"},
		},
		{
			name:     "cat_file_safe path",
			presetID: "cat_file_safe",
			params:   map[string]string{"path": "/tmp/app`id`.log"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Resolve(tt.presetID, tt.params); err == nil {
				t.Fatalf("Resolve(%q) succeeded for a backtick parameter", tt.presetID)
			}
		})
	}
}

func TestCatFileSafeResolvesPathBeforeReading(t *testing.T) {
	script, err := Resolve("cat_file_safe", map[string]string{"path": "/var/log/app/current.log"})
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	for _, want := range []string{
		`resolved="$(readlink -f -- "$requested"`,
		`case "$resolved" in`,
		`/var/log/*|/tmp/*|/etc/*`,
		`cat -- "$resolved"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("generated script missing %q:\n%s", want, script)
		}
	}

	if strings.Contains(script, `cat -- "$requested"`) {
		t.Fatalf("generated script reads the unresolved path:\n%s", script)
	}
}

func TestShellQuoteEscapesEmbeddedQuotes(t *testing.T) {
	got := shellx.Quote("/tmp/a'b")
	want := "'/tmp/a'\\''b'"
	if got != want {
		t.Fatalf("shellx.Quote() = %q, want %q", got, want)
	}
}
