package manage

import (
	"encoding/json"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/diag/target"
)

// taskScope is immutable once the dispatch request has been built. A
// terminal status cannot substitute for an exact set of per-agent reports.
type taskScope struct {
	project uint64
	hosts   map[uint64]string
}

func (s taskScope) matches(task *TaskView) bool {
	if task == nil || task.ID == 0 || task.ProjectID != s.project || task.Action != "run_artifact" || task.AttemptID != 1 ||
		len(s.hosts) == 0 || len(s.hosts) != len(task.Targets) {
		return false
	}
	seen := make(map[uint64]bool, len(task.Targets))
	for _, row := range task.Targets {
		ip, ok := s.hosts[row.AgentID]
		if !ok || seen[row.AgentID] || row.TaskID != task.ID || row.AgentMissing || !target.SameAddress(ip, row.IP) {
			return false
		}
		seen[row.AgentID] = true
	}
	return true
}

// Older taskrunner reports can omit a zero exit code. In that case accept
// a success status or the bridge's text result. Never coerce an explicit
// malformed exit code, a failed target or an empty report to success.
func confirmsSuccess(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	var status string
	if v, exists := fields["status"]; exists {
		if json.Unmarshal(v, &status) != nil || !strings.EqualFold(status, "success") {
			return false
		}
	}
	if v, exists := fields["exit_code"]; exists {
		var code *int
		return json.Unmarshal(v, &code) == nil && code != nil && *code == 0
	}
	if status != "" {
		return true
	}
	for _, key := range []string{"content", "output_preview"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}
