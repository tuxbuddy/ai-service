// Package probes 实现「按需内核探针工具」的控制面客户端（ai-service #5）：
// 对接 manage-service 远程诊断任务 REST（docs/DIAGNOSIS.md 节点契约的控制面半边）：
//
//	GET  /api/v1/diagnosis-templates                    白名单模板目录
//	POST /api/v1/projects/:pid/diagnosis-tasks          创建（approved 必须显式 true）
//	GET  /api/v1/diagnosis-tasks/:id                    详情（状态/内联证据/制品引用）
//	POST /api/v1/diagnosis-tasks/:id/cancel             取消（触发节点探针卸载闭环）
//	POST /api/v1/diagnosis-tasks/:id/reconcile          显式对账
//
// 白名单与时长上限在客户端预校验（提前给 AI 可读错误），控制面仍是最终权威：
// 非白名单模板 / 缺审批 / 高危模板越权都会被 manage-service 拒绝并记审计。
// 探针的实际挂载/卸载在节点侧（manage-agent）执行，本包只编排意图。
package probes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// manage-service REST 路径。
const (
	endpointTemplates      = "api/v1/diagnosis-templates"
	endpointProjectTasks   = "api/v1/projects/%d/diagnosis-tasks"
	endpointTaskByID       = "api/v1/diagnosis-tasks/%d"
	endpointTaskCancel     = "api/v1/diagnosis-tasks/%d/cancel"
	endpointTaskReconcile  = "api/v1/diagnosis-tasks/%d/reconcile"
	endpointQuickSearchFmt = "api/v1/instances/quick-search?keyword=%s"
)

// 白名单模板（对齐 manage-service internal/app/diagnosis 与 docs/DIAGNOSIS.md）。
const (
	TemplateCPUProfile  = "cpu_profile"
	TemplateSchedOffCPU = "sched_offcpu"
	TemplateBlockIOSlow = "blockio_slow"
	TemplateNetPath     = "net_path"
)

// 时长约束：缺省 60s，硬上限 600s（manage-service 侧 DIAGNOSIS_MAX_DURATION_SEC
// 可调低，本地上限是防御性封顶——禁止 AI 自动下发无 TTL 的常驻探针）。
const (
	DefaultDurationSec = 60
	MaxDurationSec     = 600
)

// 白名单注册表：模板 → 风险级别 / 所需节点能力（工具目录展示用）。
var whitelist = map[string]struct{ Risk, Capability string }{
	TemplateCPUProfile:  {Risk: "medium", Capability: "ebpf.oncpu"},
	TemplateSchedOffCPU: {Risk: "medium", Capability: "ebpf.offcpu"},
	TemplateBlockIOSlow: {Risk: "medium", Capability: "ebpf.blockio"},
	TemplateNetPath:     {Risk: "high", Capability: "ebpf.net"},
}

// IsWhitelisted 模板是否在白名单内。
func IsWhitelisted(template string) bool {
	_, ok := whitelist[strings.ToLower(strings.TrimSpace(template))]
	return ok
}

// WhitelistNames 白名单模板名（稳定顺序）。
func WhitelistNames() []string {
	return []string{TemplateCPUProfile, TemplateSchedOffCPU, TemplateBlockIOSlow, TemplateNetPath}
}

// 响应体上限。
const respLimit = 4 << 20

// Client manage-service 诊断任务控制面客户端。token 为服务级令牌；chat 面
// 工具经 WithToken 按请求转发用户 JWT（对齐 tools.ManagerClient 语义）。
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient 创建客户端；httpClient 为 nil 时使用默认 30s 超时。
func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   token,
		http:    httpClient,
	}
}

// WithToken 返回携带请求级令牌的客户端副本（用户 JWT 转发）。
func (c *Client) WithToken(token string) *Client {
	if strings.TrimSpace(token) == "" {
		return c
	}
	cp := *c
	cp.token = strings.TrimSpace(token)
	return &cp
}

// Template 白名单模板条目（对齐 manage-service diagnosis.Template）。
type Template struct {
	Name               string `json:"Name"`
	Description        string `json:"Description"`
	RiskLevel          string `json:"RiskLevel"`
	RequiredCapability string `json:"RequiredCapability"`
	DefaultDurationSec int    `json:"DefaultDurationSec"`
	MaxDurationSec     int    `json:"MaxDurationSec"`
	ProducesArtifact   bool   `json:"ProducesArtifact"`
}

// ArtifactRef 诊断制品引用（火焰图/profile；下载走 manage-service artifact 通道）。
type ArtifactRef struct {
	ArtifactID   uint64 `json:"artifact_id"`
	SHA256       string `json:"sha256"`
	Bytes        int64  `json:"bytes"`
	TTLHours     int    `json:"ttl_hours"`
	DownloadPath string `json:"download_path"`
}

// TaskView 诊断任务视图（对齐 manage-service diagnosis.View 的 JSON 形态）。
type TaskView struct {
	ID                 uint64          `json:"id"`
	ProjectID          uint64          `json:"project_id"`
	AgentID            uint64          `json:"agent_id"`
	ResourceID         string          `json:"resource_id,omitempty"`
	Template           string          `json:"template"`
	Status             string          `json:"status"`
	AttemptID          int             `json:"attempt_id,omitempty"`
	RiskLevel          string          `json:"risk_level,omitempty"`
	RequiredCapability string          `json:"required_capability,omitempty"`
	DurationSec        int             `json:"duration_sec"`
	Params             json.RawMessage `json:"params,omitempty"`
	Summary            string          `json:"summary"`
	Message            string          `json:"message,omitempty"`
	// Evidence 内联结构化证据（延迟分布摘要/Top 阻塞栈/异常事件列表）。
	Evidence json.RawMessage `json:"evidence,omitempty"`
	// Artifact 制品引用（火焰图等）；DownloadPath 在 TTL 内可下载。
	Artifact        *ArtifactRef `json:"artifact,omitempty"`
	ActualRuntimeMs int64        `json:"actual_runtime_ms"`
	// UnloadConfirmed 节点已确认卸载探针（取消/租约超时闭环的落定标记）。
	UnloadConfirmed bool       `json:"unload_confirmed"`
	UnloadedAt      *time.Time `json:"unloaded_at,omitempty"`
	OperatorName    string     `json:"operator_name,omitempty"`
	ApprovedByName  string     `json:"approved_by_name,omitempty"`
	LeasedAt        *time.Time `json:"leased_at,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// CreateInput 创建入参（客户端预校验规则见 ValidateCreate）。
type CreateInput struct {
	ProjectID   uint64
	AgentID     uint64
	Template    string
	DurationSec int
	// Params 目标过滤（pid/cgroup/container/iface/sample_rate_hz 等），
	// 仅接受 JSON 对象；键集由节点侧按模板能力解释，不认识的键被忽略。
	Params json.RawMessage
	// Approved 必须显式 true：chat 面该标记在用户确认卡片批准后才置位
	//（NeedsConfirm → 确认落库 → 执行链），本包不做隐式放行。
	Approved bool
}

// ValidateCreate 创建前的客户端预校验：白名单模板 / 显式审批 / 时长封顶 /
// params 必须是 JSON 对象。与 manage-service 的拒绝顺序保持同构。
func ValidateCreate(in *CreateInput) error {
	if in.ProjectID == 0 {
		return errors.New("project_id 为空（诊断任务按项目隔离）")
	}
	if in.AgentID == 0 {
		return errors.New("agent_id 为空（需指定目标节点）")
	}
	tpl := strings.ToLower(strings.TrimSpace(in.Template))
	if !IsWhitelisted(tpl) {
		return fmt.Errorf("template %q 不在诊断白名单内（允许：%s）",
			in.Template, strings.Join(WhitelistNames(), "/"))
	}
	if !in.Approved {
		return errors.New("诊断任务需要显式用户确认（approved=true）；请在控制台批准后再发起")
	}
	if in.DurationSec <= 0 {
		in.DurationSec = DefaultDurationSec
	}
	if in.DurationSec > MaxDurationSec {
		return fmt.Errorf("duration_sec %d 超过客户端上限 %d（探针必须限时运行）",
			in.DurationSec, MaxDurationSec)
	}
	raw := bytes.TrimSpace(in.Params)
	if len(raw) > 0 {
		if raw[0] != '{' || raw[len(raw)-1] != '}' {
			return errors.New("params 必须是 JSON 对象（目标过滤键值，不是数组/标量）")
		}
		if !json.Valid(raw) {
			return errors.New("params 不是合法 JSON")
		}
	}
	return nil
}

// envelope manage-service 统一响应信封 {code, message, data}。
type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// EnvelopeError 业务非 0 响应。
type EnvelopeError struct {
	Code    int
	Message string
}

func (e *EnvelopeError) Error() string {
	return fmt.Sprintf("manage code=%d msg=%s", e.Code, e.Message)
}

// do 执行请求并解包信封 data 字段。
func (c *Client) do(ctx context.Context, method, subPath string, body []byte) (json.RawMessage, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/"+subPath, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("manage 请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, respLimit))
	if err != nil {
		return nil, fmt.Errorf("manage 读取响应失败: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("manage HTTP %d: %s", resp.StatusCode, truncateStr(string(raw), 512))
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s: 解析响应失败: %s", subPath, truncateStr(string(raw), 512))
	}
	if env.Code != 0 {
		return nil, &EnvelopeError{Code: env.Code, Message: env.Message}
	}
	return env.Data, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

// ListTemplates 拉取控制面白名单模板目录（风险/能力/时长约束以控制面为准）。
func (c *Client) ListTemplates(ctx context.Context) ([]*Template, error) {
	data, err := c.do(ctx, http.MethodGet, endpointTemplates, nil)
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		List []*Template `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("diagnosis-templates: 解析响应失败: %w", err)
	}
	return wrapped.List, nil
}

// CreateTask 创建一次限时诊断任务。先本地预校验（白名单/审批/时长/params），
// 再交控制面（最终权威：角色/归属/高危超管审批在服务端复核）。
func (c *Client) CreateTask(ctx context.Context, in CreateInput) (*TaskView, error) {
	if err := ValidateCreate(&in); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(in.Params)) == 0 {
		in.Params = json.RawMessage(`{}`)
	}
	body, err := json.Marshal(map[string]any{
		"agent_id":     in.AgentID,
		"template":     strings.ToLower(strings.TrimSpace(in.Template)),
		"duration_sec": in.DurationSec,
		"params":       in.Params,
		"approved":     in.Approved,
	})
	if err != nil {
		return nil, err
	}
	data, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf(endpointProjectTasks, in.ProjectID), body)
	if err != nil {
		return nil, err
	}
	return parseTask(data, "create")
}

// GetTask 查询任务详情（状态/内联证据/制品引用/卸载确认）。
func (c *Client) GetTask(ctx context.Context, taskID uint64) (*TaskView, error) {
	if taskID == 0 {
		return nil, errors.New("task_id 为空")
	}
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(endpointTaskByID, taskID), nil)
	if err != nil {
		return nil, err
	}
	return parseTask(data, "get")
}

// CancelTask 显式取消。canceled 只是「不再等待证据」；节点探针卸载由其
// 下次 Pull 时的卸载指令驱动，probe_unload 回传后 UnloadConfirmed 落定。
func (c *Client) CancelTask(ctx context.Context, taskID uint64) (*TaskView, error) {
	if taskID == 0 {
		return nil, errors.New("task_id 为空")
	}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf(endpointTaskCancel, taskID), nil)
	if err != nil {
		return nil, err
	}
	return parseTask(data, "cancel")
}

// ReconcileTask 显式对账：unknown/failed 任务重查节点侧真实状态并收敛。
func (c *Client) ReconcileTask(ctx context.Context, taskID uint64) (*TaskView, error) {
	if taskID == 0 {
		return nil, errors.New("task_id 为空")
	}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf(endpointTaskReconcile, taskID), nil)
	if err != nil {
		return nil, err
	}
	return parseTask(data, "reconcile")
}

// ResolveAgent 按 IP 解析 agent_id/project_id（quick-search；创建任务时
// 只拿到 IP 的调用方先用它桥接）。
func (c *Client) ResolveAgent(ctx context.Context, ip string) (agentID, projectID uint64, err error) {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return 0, 0, errors.New("probes: 目标 IP 为空")
	}
	data, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf(endpointQuickSearchFmt, url.QueryEscape(ip)), nil)
	if err != nil {
		return 0, 0, err
	}
	var wrapped struct {
		List []struct {
			ID        uint64 `json:"id"`
			IP        string `json:"ip"`
			ProjectID uint64 `json:"project_id"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return 0, 0, fmt.Errorf("quick-search: 解析响应失败: %w", err)
	}
	if len(wrapped.List) == 0 {
		return 0, 0, fmt.Errorf("probes: 未在管控面找到 IP %s 对应的实例", ip)
	}
	for _, row := range wrapped.List {
		if strings.TrimSpace(row.IP) == ip {
			return row.ID, row.ProjectID, nil
		}
	}
	return wrapped.List[0].ID, wrapped.List[0].ProjectID, nil
}

func parseTask(data json.RawMessage, op string) (*TaskView, error) {
	var wrapped struct {
		Task *TaskView `json:"task"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("%s: 解析响应失败: %w", op, err)
	}
	if wrapped.Task == nil || wrapped.Task.ID == 0 {
		return nil, fmt.Errorf("%s: 响应缺少 task.id", op)
	}
	return wrapped.Task, nil
}
