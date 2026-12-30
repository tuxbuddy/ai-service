package tools

import (
	"encoding/json"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// SessionJSON is for audit/export. Chat tools expose a smaller view even
// during polling: the trace already contains the model's raw output before
// the agent validates the conclusion. Never feed that trace back to a model.
func sessionForChat(raw map[string]any, summary bool) map[string]any {
	view := make(map[string]any)
	for _, k := range []string{"id", "ip", "q", "status", "created_at", "started_at", "finished_at", "timed_out", "cases_status"} {
		if v, ok := raw[k]; ok {
			view[k] = v
		}
	}
	if !summary {
		for _, k := range []string{"task_ids", "evidence_ids"} {
			if v, ok := raw[k]; ok {
				view[k] = v
			}
		}
	}
	result := func(state, report string) map[string]any {
		view["diagnosis_review"] = state
		if !summary && report != "" {
			view["report"] = report
		}
		return view
	}
	switch raw["status"] {
	case "failed", "timeout", "cancelled":
		if !summary {
			if msg, ok := raw["error"].(string); ok {
				view["error"] = msg
			}
		}
		return result("failed", "")
	case "pending", "running":
		return result("pending", "")
	case "success":
	default:
		return result("invalid", "诊断状态未知，请重新查询会话并复核。")
	}
	report, _ := raw["report"].(string)
	var c *model.DiagnosisConclusion
	// Decode the documented fields only. Old stored replies can predate the
	// observation check and include rejected suggestions in the structured block.
	if raw["conclusion"] != nil {
		b, err := json.Marshal(raw["conclusion"])
		if err != nil || json.Unmarshal(b, &c) != nil || c == nil {
			view["conclusion"] = map[string]any{"valid": false}
			return result("invalid", "结论格式无效，请复核原始观测。")
		}
	}
	if code := c.HistoryConflict(report); code != "" {
		switch code {
		case "time_order", "trend_direction", "exit_signal":
		default:
			code = "unknown"
		}
		view["conclusion"] = map[string]any{"valid": false, "observation_conflict": code}
		return result("conflict", "结论与观测冲突，已暂停展示。请复核原始观测，暂不采用诊断建议。")
	}
	if c == nil {
		return result("legacy", report)
	}
	if !c.Valid || c.Status != model.ConclusionStatusUnverified && c.Status != model.ConclusionStatusBlocked {
		view["conclusion"] = map[string]any{"valid": false}
		return result("invalid", "结论未通过校验。请先复核证据，暂不采用诊断建议。")
	}
	if c.Status == model.ConclusionStatusBlocked {
		view["conclusion"] = map[string]any{"valid": true, "status": "blocked"}
		return result("blocked", "证据不足，暂无法确定根因。请补充缺失的观测。")
	}
	if summary {
		// The history path projects this row again. Keep the review state
		// stable without ever returning the report or root cause in a list.
		view["conclusion"] = map[string]any{"valid": true, "status": "unverified"}
	} else {
		c.InvalidReason = ""
		view["conclusion"] = c
	}
	return result("unverified", report)
}

func sessionsForChat(raw map[string]any) map[string]any {
	items, _ := raw["sessions"].([]any)
	rows := make([]any, 0, len(items))
	for _, item := range items {
		if row, ok := item.(map[string]any); ok {
			rows = append(rows, sessionForChat(row, true))
		}
	}
	return map[string]any{"sessions": rows}
}

// DiagnosisHistoryContent applies the same projection on previously stored
// tool results. The original message is left intact for audit.
func DiagnosisHistoryContent(name, content string) string {
	name = RewriteLegacyNames(name)
	switch name {
	case "manage_get_diagnosis_session", "manage_diagnose_machine", "manage_list_recent_diagnosis_sessions":
	default:
		return content
	}
	if !strings.HasPrefix(strings.TrimSpace(content), "{") {
		return content
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return "历史诊断结果不完整，请重新查询会话并复核。"
	}
	var view map[string]any
	switch {
	case raw["sessions"] != nil:
		view = sessionsForChat(raw)
	case raw["status"] != nil:
		view = sessionForChat(raw, false)
	default:
		return "历史诊断结果缺少会话状态，请重新查询并复核。"
	}
	b, err := json.Marshal(view)
	if err != nil {
		return "历史诊断结果不可用，请重新查询并复核。"
	}
	return string(b)
}
