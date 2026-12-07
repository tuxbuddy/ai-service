package ansible

import (
	"strings"
	"testing"
)

func TestValidateHostAcceptsSingleIPOrHostname(t *testing.T) {
	tests := []string{
		"192.0.2.1",
		"2001:db8::1",
		"::1",
		"server",
		"123",
		"node-01.example.com",
		strings.Repeat("a", 63) + ".example",
	}

	for _, host := range tests {
		t.Run(host, func(t *testing.T) {
			if err := validateHost(host); err != nil {
				t.Fatalf("validateHost(%q) returned error: %v", host, err)
			}
		})
	}
}

func TestValidateHostRejectsInventorySyntaxAndInvalidHosts(t *testing.T) {
	tests := []string{
		"",
		"host name",
		"host\tname",
		"host\nname",
		"[]",
		":",
		",",
		"web[01:03]",
		"host,other",
		"fe80::1,",
		"[2001:db8::1]",
		"bad_name",
		"-node.example.com",
		"node-.example.com",
		"node..example.com",
		strings.Repeat("a", 64) + ".example",
		strings.Repeat("a", 254),
		"192.0.2.999",
	}

	for _, host := range tests {
		t.Run(host, func(t *testing.T) {
			if err := validateHost(host); err == nil {
				t.Fatalf("validateHost(%q) returned nil, want error", host)
			}
		})
	}
}
