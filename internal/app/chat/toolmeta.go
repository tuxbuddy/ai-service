// toolmeta.go — role=tool 消息的落库元数据与会话级工具汇总（issue #13）。
//
// 调用时 name / 耗时 / 字节数 / 失败分类都是现成的（executeTool 返回值、
// rtCallMeta 簿记），此前只把 tool_call_id + name 塞进 Extra，duration_ms
// 等干脆没落——会话详情里 9 条 tool 消息 name/duration_ms 全是 null，排查
// 「哪个工具最慢、调了几次」只能按字节和顺序反推。
//
// 现在：Extra 里一次性落全（不加列、不动表结构），session.Message 读取面
// 拍平到顶层字段，detail 原样返回；会话级汇总由 ToolSummary 机械聚合。
package chat

import (
	"encoding/json"
	"fmt"

	"github.com/oagentkit/guardx/toolfail"

	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// ToolMeta role=tool 消息的 Extra 载荷（落库形态；读取面见
// session.Message.loadToolMeta）。
//
// DurationMs 不带 omitempty：tool 消息的耗时字段恒在 JSON 里（拒绝/未执行
// 记 0），消费方拿到的不会是 null——issue #13 的判据就是「非 null」。
type ToolMeta struct {
	Readings    *tools.OperatorReadings `json:"operator_readings,omitempty"`
	ToolCallID  string                  `json:"tool_call_id,omitempty"`
	ConfirmID   string                  `json:"confirm_id,omitempty"`
	Name        string                  `json:"name,omitempty"`
	DurationMs  int64                   `json:"duration_ms"`
	ArgBytes    int                     `json:"arg_bytes,omitempty"`
	ResultBytes int                     `json:"result_bytes,omitempty"`
	ErrorClass  string                  `json:"error_class,omitempty"`
	Denied      bool                    `json:"denied,omitempty"`
	// Approved 用户确认结果（仅确认流路径；指针形以保留 false）。
	Approved *bool `json:"approved,omitempty"`
}

// ToolHistoryContent 将有工具名的历史诊断投影为可回放的结果。
// 对话详情和续聊使用同一口径。调用方仍以原文计算历史用量。
func ToolHistoryContent(m *session.Message) string {
	name := m.Name
	if name == "" {
		name = extraField(m.Extra, "name")
	}
	return tools.DiagnosisHistoryContent(name, m.Content)
}

// PrepareToolDisplay applies the normal history filter, then enriches only
// the HTTP response copy. Remove the private metadata key even on invalid or
// unsupported records. Subsequent turns read the unchanged stored Content.
func PrepareToolDisplay(m *session.Message, allow tools.ReadingAccess) {
	m.Content = ToolHistoryContent(m)
	if len(m.Extra) == 0 {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(m.Extra, &fields) != nil {
		m.Extra = nil
		return
	}
	payload, ok := fields["operator_readings"]
	if !ok {
		return
	}
	delete(fields, "operator_readings")
	m.Extra = mustJSON(fields)
	var meta ToolMeta
	if json.Unmarshal(m.Extra, &meta) != nil || meta.Denied || meta.ErrorClass != "" || (meta.Approved != nil && !*meta.Approved) || (m.Name != "" && m.Name != meta.Name) {
		return
	}
	var readings tools.OperatorReadings
	if allow != nil && json.Unmarshal(payload, &readings) == nil && readings.Review != nil && allow(readings.Review.CitationSource) {
		m.Content = readings.Display(meta.Name, m.Content)
	}
}

// ToolSummaryMsgs 会话详情附带的工具汇总（issue #13 判据2）：
// {"tool_calls":9,"tool_bytes":35577,"slowest":"manage_list_instances:412ms"}。
//
// tool_bytes 取 Content 实际字节（旧消息没有 result_bytes 兜底）；
// slowest 取 duration_ms 最大的一条（无耗时数据时为空串，不编造）。
func ToolSummaryMsgs(msgs []*session.Message) map[string]any {
	calls := 0
	bytes := 0
	slowestName := ""
	var slowestMs int64 = -1
	for _, m := range msgs {
		if m == nil || m.Role != "tool" {
			continue
		}
		calls++
		bytes += len(m.Content)
		if m.DurationMs != nil && *m.DurationMs > slowestMs {
			slowestMs = *m.DurationMs
			slowestName = m.Name
		}
	}
	slowest := ""
	if slowestMs >= 0 && slowestName != "" {
		slowest = fmt.Sprintf("%s:%dms", slowestName, slowestMs)
	}
	return map[string]any{
		"tool_calls": calls,
		"tool_bytes": bytes,
		"slowest":    slowest,
	}
}

// boolPtr 布尔取址（ToolMeta.Approved 要保留 false，指针形不可省略）。
func boolPtr(v bool) *bool { return &v }

// errorClassOf 执行错误 → 失败分类词（guardx/toolfail 单源；成功为空）。
func errorClassOf(err error) string {
	if err == nil {
		return ""
	}
	return string(toolfail.Classify(err))
}
