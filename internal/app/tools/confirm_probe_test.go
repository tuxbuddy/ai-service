package tools

import (
	"encoding/json"
	"testing"
)

func TestRegisterConfirmProbeGated(t *testing.T) {
	t.Setenv(ConfirmProbeEnv, "0")
	reg := NewRegistry()
	if RegisterConfirmProbe(reg) {
		t.Fatal("probe must stay off when env is not 1")
	}
	if _, ok := reg.Get("manage_confirm_probe"); ok {
		t.Fatal("tool registered without env")
	}

	t.Setenv(ConfirmProbeEnv, "1")
	if !RegisterConfirmProbe(reg) {
		t.Fatal("probe should register when env is 1")
	}
	tool, ok := reg.Get("manage_confirm_probe")
	if !ok {
		t.Fatal("tool missing after register")
	}
	probe, ok := tool.(interface {
		NeedsConfirm(json.RawMessage) bool
	})
	if !ok {
		t.Fatalf("probe must implement NeedsConfirm, got %T", tool)
	}
	if !probe.NeedsConfirm(nil) {
		t.Fatal("probe must always require confirmation")
	}
}
