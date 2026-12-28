package eval

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putDrill(t *testing.T, dir, id, class, layer string, pass bool) DrillRef {
	t.Helper()
	ref := DrillRef{ID: id, Class: class, Layer: layer, File: id + ".json", Fields: make(map[string]string)}
	artifact := map[string]any{"result": "PASS", "run_id": id}
	if !pass {
		artifact["result"] = "FAIL"
		artifact["reason"] = "worker stopped"
	}
	for _, key := range drillPhases[layer] {
		name := "record_" + key
		ref.Fields[key] = name
		artifact[name] = map[string]any{"test_only": key}
		if !pass {
			break
		}
	}
	raw, err := json.Marshal(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, ref.File), raw, 0600); err != nil {
		t.Fatal(err)
	}
	ref.SHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	return ref
}

func putList(t *testing.T, dir string, refs ...DrillRef) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"version": 1, "runs": refs})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "runs.json")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func verifiedExample(t *testing.T, cases []FaultCase, class, layer string) *DrillSet {
	t.Helper()
	dir := t.TempDir()
	list := putList(t, dir, putDrill(t, dir, "example", class, layer, true))
	drills, err := LoadDrills(list, cases)
	if err != nil {
		t.Fatal(err)
	}
	return drills
}
func TestDrillsCountOnlyTheirOwnLayerAndKeepFailures(t *testing.T) {
	cases := []FaultCase{{ID: "test", FaultClass: "cpu"}, {ID: "storage", FaultClass: "io"}}
	dir := t.TempDir()
	first := putDrill(t, dir, "local", "cpu", RealFaultLayer, true)
	incomplete := putDrill(t, dir, "with-error", "cpu", RealFaultLayer, false)
	end := putDrill(t, dir, "full", "io", E2ELayer, true)
	drills, err := LoadDrills(putList(t, dir, end, first, incomplete), cases)
	if err != nil {
		t.Fatal(err)
	}
	m := BuildCoverage(cases, nil, nil, drills)
	if err = m.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.Counts[RealFaultLayer] != (CoverageCount{Run: 2, Passed: 1}) || m.Counts[E2ELayer] != (CoverageCount{Run: 1, Passed: 1}) || len(m.Drills) != 3 || m.ReplayClassesPassed != 0 || m.LiveClassesPassed != 0 || m.RealFaultClassesPassed != 0 || m.E2EClassesPassed != 1 {
		t.Fatalf("unexpected totals %+v", m)
	}
	cpu, io := m.Classes[0], m.Classes[1]
	if cpu.RealFault.Status != CoverageFailed || !strings.Contains(cpu.RealFault.Reason, "with-error") || cpu.E2E.Status != CoverageNotRun ||
		io.RealFault.Status != CoverageNotRun || io.E2E.Status != CoveragePassed {
		t.Fatalf("missing or conflated layers %+v", m)
	}
	if md := m.Markdown(); !strings.Contains(md, first.SHA256) || !strings.Contains(md, "真实故障") || strings.Contains(md, "本机") || strings.Contains(md, "test_only") {
		t.Fatal("missing source identity or unexpected claims or evidence exposure")
	}
	m.RealFaultClassesPassed = 1
	if m.Validate() == nil {
		t.Fatal("inflated count")
	}
	m.RealFaultClassesPassed = 0
	m.Classes[0].RealFault.Status = CoveragePassed
	if m.Validate() == nil {
		t.Fatal("ignored observed failure")
	}
}
func TestDrillsPositiveAndDigestBinding(t *testing.T) {
	cases := []FaultCase{{ID: "case", FaultClass: "cpu"}}
	m := BuildCoverage(cases, nil, nil, verifiedExample(t, cases, "cpu", RealFaultLayer))
	if m.RealFaultClassesPassed != 1 || m.E2EClassesPassed != 0 || m.Classes[0].RealFault.Status != CoveragePassed || m.Validate() != nil {
		t.Fatal("unmerged real fault result missing")
	}
	for _, name := range []string{"wrong stage", "incomplete", "empty", "wrong class", "unrecognized layer", "missing evidence", "traversal", "symlink", "digest", "same digest", "same id", "reused field", "duplicate layer", "invented status", "string flags", "trailing"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			r := putDrill(t, dir, "demo", "cpu", E2ELayer, true)
			other := putDrill(t, dir, "local", "cpu", RealFaultLayer, true)
			switch name {
			case "incomplete":
				delete(r.Fields, "approval")
			case "wrong stage":
				r.Fields["fake"] = "observed"
			case "wrong class":
				r.Class = "unlisted"
			case "empty":
				r.Fields["plan"] = ""
			case "unrecognized layer":
				r.Layer = "fake"
			case "missing evidence":
				r.Fields["collection"] = "absent"
			case "traversal":
				r.File = "../escape.json"
			case "symlink":
				outside := filepath.Join(t.TempDir(), "example.json")
				if err := os.Rename(filepath.Join(dir, r.File), outside); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dir, r.File)); err != nil {
					t.Skip(err)
				}
			case "digest":
				r.SHA256 = strings.Repeat("0", 64)
			case "same digest":
				other.File, other.SHA256 = r.File, r.SHA256
			case "same id":
				other.ID = r.ID
			case "reused field":
				r.Fields["analysis"] = r.Fields["detection"]
			case "duplicate layer":
				other = r
				other.ID = "second"
			case "invented status", "string flags":
				data, err := os.ReadFile(filepath.Join(dir, r.File))
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]any
				if err = json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				if name == "invented status" {
					fields["result"] = "ASSUMED"
				} else {
					fields[r.Fields["analysis"]] = "  "
				}
				data, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				r.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
				if err = os.WriteFile(filepath.Join(dir, r.File), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			list := putList(t, dir, r, other)
			if name == "trailing" {
				f, err := os.OpenFile(list, os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteString("{}"); err != nil {
					t.Fatal(err)
				}
				f.Close()
			}
			if _, err := LoadDrills(list, cases); err == nil {
				t.Fatal("unconfirmed pass")
			}
		})
	}
}
