package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	RealFaultLayer = "real_fault"
	E2ELayer       = "e2e"
)

var (
	drillID     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)
	drillPhases = map[string][]string{
		RealFaultLayer: {"target", "load", "observations", "before", "after"},
		E2ELayer:       {"detection", "localization", "collection", "analysis", "plan", "approval", "execution", "verification"},
	}
)

// DrillRef maps each stage to a distinct top-level field of a local JSON artifact.
// Outcomes are read from the artifact itself. Never send these files to a model.
type DrillRef struct {
	ID     string            `json:"id"`
	Class  string            `json:"class"`
	Layer  string            `json:"layer"`
	File   string            `json:"file"`
	SHA256 string            `json:"sha256"`
	Fields map[string]string `json:"fields"`
}

type DrillResult struct {
	DrillRef
	Status string `json:"status"`
}

type DrillSet struct{ runs []DrillResult }

func readLimited(root *os.Root, name string, max int64) ([]byte, error) {
	if !filepath.IsLocal(name) || filepath.Ext(name) != ".json" {
		return nil, fmt.Errorf("演练产物必须是清单目录内的 JSON 文件")
	}
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > max || info.Size() == 0 {
		return nil, fmt.Errorf("演练文件为空、超出限制或类型错误")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("演练文件超出限制")
	}
	return b, nil
}

// Reject missing and placeholder fields. This is a structural integrity check,
// not a substitute for review of the target identity or causal interpretation.
func useful(raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case float64:
		return true // zero is a valid observation
	}
	return false
}

func (r DrillRef) inspect(raw []byte) (DrillResult, error) {
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != r.SHA256 {
		return DrillResult{}, fmt.Errorf("SHA-256 与产物不一致")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return DrillResult{}, err
	}
	var outcome string
	if err := json.Unmarshal(fields["result"], &outcome); err != nil || outcome != "PASS" && outcome != "FAIL" {
		return DrillResult{}, fmt.Errorf("产物必须提供 result 为 PASS 或 FAIL")
	}
	status := CoveragePassed
	if outcome == "FAIL" {
		status = CoverageFailed
		var why string
		if json.Unmarshal(fields["reason"], &why) != nil || strings.TrimSpace(why) == "" {
			return DrillResult{}, fmt.Errorf("失败演练缺少 reason")
		}
	}
	if len(r.Fields) == 0 {
		return DrillResult{}, fmt.Errorf("缺少阶段证据")
	}
	seen := map[string]bool{"result": true, "reason": true}
	for _, stage := range drillPhases[r.Layer] {
		name, present := r.Fields[stage]
		if !present && status == CoverageFailed {
			continue
		}
		if seen[name] || strings.TrimSpace(name) == "" || !useful(fields[name]) {
			return DrillResult{}, fmt.Errorf("阶段 %s 缺证据或重复使用同一字段", stage)
		}
		seen[name] = true
	}
	if len(r.Fields) != len(seen)-2 {
		return DrillResult{}, fmt.Errorf("包含未识别的阶段")
	}
	return DrillResult{DrillRef: r, Status: status}, nil
}

// LoadDrills checks the manifest before any inference. A repeated file under a
// new ID cannot increase the number of exercises or satisfy another layer.
func LoadDrills(path string, cases []FaultCase) (*DrillSet, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := readLimited(root, filepath.Base(path), 1<<20)
	if err != nil {
		return nil, err
	}
	var list struct {
		Version int        `json:"version"`
		Runs    []DrillRef `json:"runs"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&list); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF || list.Version != 1 || len(list.Runs) == 0 || len(list.Runs) > 512 {
		return nil, fmt.Errorf("演练清单版本或记录数不合法")
	}
	classes := map[string]bool{}
	for i := range cases {
		classes[cases[i].Class()] = true
	}
	hashes := map[string]bool{}
	ids := map[string]bool{}
	set := &DrillSet{}
	budget := int64(256 << 20)
	for _, ref := range list.Runs {
		if !drillID.MatchString(ref.ID) || !classes[ref.Class] || len(drillPhases[ref.Layer]) == 0 {
			return nil, fmt.Errorf("无效的演练编号、类别或层 %q", ref.ID)
		}
		if ids[ref.ID] || hashes[ref.SHA256] {
			return nil, fmt.Errorf("重复编号或重复产物 %s", ref.ID)
		}
		ids[ref.ID] = true
		hashes[ref.SHA256] = true
		raw, err := readLimited(root, ref.File, min(budget, 32<<20))
		if err != nil {
			return nil, fmt.Errorf("演练 %s 读取失败 %w", ref.ID, err)
		}
		budget -= int64(len(raw))
		result, err := ref.inspect(raw)
		if err != nil {
			return nil, fmt.Errorf("演练 %s 校验失败 %w", ref.ID, err)
		}
		set.runs = append(set.runs, result)
	}
	sort.Slice(set.runs, func(i, j int) bool { return set.runs[i].ID < set.runs[j].ID })
	return set, nil
}

func drillCell(runs []DrillResult, class, layer string) CoverageCell {
	missing := NotRunReasonE2E
	if layer == RealFaultLayer {
		missing = NotRunReasonFault
	}
	cell := CoverageCell{Status: CoverageNotRun, Reason: missing}
	var failed []string
	for _, r := range runs {
		if r.Class != class || r.Layer != layer {
			continue
		}
		if r.Status == CoveragePassed {
			cell = CoverageCell{Status: CoveragePassed}
		} else {
			failed = append(failed, r.ID)
		}
	}
	if len(failed) > 0 {
		return CoverageCell{Status: CoverageFailed, Reason: "未通过的演练 " + strings.Join(failed, "、")}
	}
	return cell
}
