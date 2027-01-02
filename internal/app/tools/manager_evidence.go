package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// manager_evidence.go 统一证据查询（manage-service Evidence Query Plane）：
// 让 AI 诊断可以按资源 / kind 拉取补丁评估、修复验证与诊断任务的结构化证据，
// 把结论与既有 evidence_id 关联起来（Evidence Contract：结论可追溯）。

// ManagerListEvidenceTool 查询项目内统一证据列表。
type ManagerListEvidenceTool struct{ Client *ManagerClient }

func (t *ManagerListEvidenceTool) Name() string { return "manage_list_evidence" }

// RiskLevel 只读查询 → 低危。
func (t *ManagerListEvidenceTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerListEvidenceTool) Description() string {
	return "列出项目内统一证据（补丁评估 patch.compliance、版本复核 patch.version、修复效果验证 verification.result、诊断 diagnosis.* 和 BPF 事件）。可按 resource_id / kind / source 过滤；用于把当前诊断结论与历史评估/验证证据关联。引用 evidence_id 和采集时间。stale 或缺少证据时不得声称已经修复。"
}

func (t *ManagerListEvidenceTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"project_id":  map[string]any{"type": "string", "description": "项目 ID（可选，缺省用控制台当前项目）"},
		"resource_id": map[string]any{"type": "string", "description": "资源 ID（如 agent uuid），可选"},
		"kind":        map[string]any{"type": "string", "description": "证据类型，精确或前缀匹配：patch.compliance / verification.result / diagnosis（命中 diagnosis.*）"},
		"source":      map[string]any{"type": "string", "description": "来源域：patch / verification / diagnosis / bpf，可选"},
		"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "返回条数上限，缺省 50"},
	})
}

func (t *ManagerListEvidenceTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		ProjectID  string `json:"project_id"`
		ResourceID string `json:"resource_id"`
		Kind       string `json:"kind"`
		Source     string `json:"source"`
		Limit      int    `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid evidence query: %w", err)
		}
	}
	projectID, err := scopedProject(in.ProjectID, tctx)
	if err != nil {
		return nil, err
	}
	if in.Limit < 0 || len(in.ResourceID) > 128 || len(in.Kind) > 128 {
		return nil, fmt.Errorf("invalid evidence filters")
	}
	switch in.Source {
	case "", "patch", "verification", "diagnosis", "bpf":
	default:
		return nil, fmt.Errorf("unsupported evidence source")
	}
	q := url.Values{}
	if v := strings.TrimSpace(in.ResourceID); v != "" {
		q.Set("resource_id", v)
	}
	if v := strings.TrimSpace(in.Kind); v != "" {
		q.Set("kind", v)
	}
	if v := strings.TrimSpace(in.Source); v != "" {
		q.Set("source", v)
	}
	if in.Limit > 0 {
		limit := in.Limit
		if limit > 200 {
			limit = 200
		}
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/evidence"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return t.Client.userRead(ctx, path, tctx)
}

// ManagerGetEvidenceTool 按 evidence_id 取单条统一证据。
type ManagerGetEvidenceTool struct{ Client *ManagerClient }

func (t *ManagerGetEvidenceTool) Name() string { return "manage_get_evidence" }

// RiskLevel 只读查询 → 低危。
func (t *ManagerGetEvidenceTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerGetEvidenceTool) Description() string {
	return "按 evidence_id 查询单条统一证据（含 resource_id / kind / quality / reason / observed_at / ref）。"
}

func (t *ManagerGetEvidenceTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"evidence_id"}, map[string]any{
		"evidence_id": map[string]any{"type": "string", "description": "证据 ID（如 patch-assess-xxxx / verify 证据 ID / diag-7）"},
		"project_id":  map[string]any{"type": "string", "description": "项目 ID（可选，缺省用控制台当前项目）"},
	})
}

func (t *ManagerGetEvidenceTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		EvidenceID string `json:"evidence_id"`
		ProjectID  string `json:"project_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid evidence lookup: %w", err)
	}
	evidenceID := strings.TrimSpace(in.EvidenceID)
	if !evidenceIDPattern.MatchString(evidenceID) {
		return nil, fmt.Errorf("evidence_id is required")
	}
	projectID, err := scopedProject(in.ProjectID, tctx)
	if err != nil {
		return nil, err
	}
	return t.Client.userRead(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/evidence/"+url.PathEscape(evidenceID), tctx)
}

var evidenceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:._-]{0,255}$`)

func scopedProject(raw string, tctx *ToolContext) (string, error) {
	if tctx == nil || strings.TrimSpace(tctx.RawJWT) == "" {
		return "", fmt.Errorf("authenticated user required")
	}
	raw = strings.TrimSpace(raw)
	current := strings.TrimSpace(tctx.ProjectID)
	if raw == "" {
		raw = current
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != raw || current != "" && current != raw {
		return "", fmt.Errorf("valid project_id within the current project required")
	}
	return raw, nil
}

// Never let service credentials change an interactive user's project scope.
func (c *ManagerClient) userRead(ctx context.Context, path string, tctx *ToolContext) (any, error) {
	if c == nil || c.httpClient == nil || tctx == nil || strings.TrimSpace(tctx.RawJWT) == "" {
		return nil, fmt.Errorf("user-scoped Manage access is unavailable")
	}
	scoped := *c
	scoped.StaticToken = ""
	transport := *c.httpClient
	transport.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return fmt.Errorf("unexpected Manage redirect") }
	scoped.httpClient = &transport
	data, err := scoped.get(ctx, path, tctx)
	if err != nil {
		return nil, fmt.Errorf("Manage query failed or access denied")
	}
	if m, ok := data.(map[string]any); ok {
		if code, ok := m["code"]; ok && !eqNum(code, 0) {
			return nil, fmt.Errorf("Manage did not authorize or complete this query")
		}
	}
	return data, nil
}

func (c *ManagerClient) CanReadProject(ctx context.Context, project uint64, rawJWT string) bool {
	if project == 0 {
		return false
	}
	id := strconv.FormatUint(project, 10)
	result, err := c.userRead(ctx, "/api/v1/projects/"+id+"/evidence?limit=1", &ToolContext{RawJWT: rawJWT, ProjectID: id})
	if err != nil {
		return false
	}
	envelope, ok := result.(map[string]any)
	if !ok {
		return false
	}
	_, ok = envelope["list"].([]any)
	return ok
}

type ManagerRemediationSuggestionTool struct{ Client *ManagerClient }

func (*ManagerRemediationSuggestionTool) Name() string         { return "manage_suggest_remediation" }
func (*ManagerRemediationSuggestionTool) RiskLevel() RiskLevel { return RiskLow }
func (*ManagerRemediationSuggestionTool) Description() string {
	return "按已完成的诊断任务或关联告警查询同主机可修复项。只读。引用证据编号，区分相关性和根因。审批和执行由用户在补丁修复页面完成。"
}
func (*ManagerRemediationSuggestionTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"project_id":        map[string]any{"type": "string", "description": "当前项目 ID"},
		"diagnosis_task_id": map[string]any{"type": "integer", "minimum": 1, "description": "已完成的诊断任务 ID，和 alert_id 二选一"},
		"alert_id":          map[string]any{"type": "integer", "minimum": 1, "description": "已关联诊断的告警 ID"},
	})
}
func (t *ManagerRemediationSuggestionTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		ProjectID string `json:"project_id"`
		Diagnosis uint64 `json:"diagnosis_task_id"`
		Alert     uint64 `json:"alert_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || (in.Diagnosis == 0) == (in.Alert == 0) {
		return nil, fmt.Errorf("supply either diagnosis_task_id or alert_id")
	}
	project, err := scopedProject(in.ProjectID, tctx)
	if err != nil {
		return nil, err
	}
	q := "diagnosis_task_id=" + strconv.FormatUint(in.Diagnosis, 10)
	if in.Alert != 0 {
		q = "alert_id=" + strconv.FormatUint(in.Alert, 10)
	}
	return t.Client.userRead(ctx, "/api/v1/projects/"+project+"/remediation/suggestions?"+q, tctx)
}
