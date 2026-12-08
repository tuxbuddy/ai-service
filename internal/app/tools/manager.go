package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
)

// ManagerClient 管控面（manage-service / 旧系统控制面 语义 REST）客户端。
// 端点对齐 manage-service /api/v1：agents/:id、agents/:id/ips、agents/:id/packages、
// agents/:id/inventory、metrics/meta。
type ManagerClient struct {
	baseURL string
	// StaticToken 服务级令牌（MANAGER_TOKEN）；为空时转发用户 JWT。
	StaticToken string
	httpClient  *http.Client
}

// NewManagerClient 构造；baseURL 为空时工具组不注册。
func NewManagerClient(cfg *conf.IntegrationConfig) *ManagerClient {
	if cfg.ManagerBaseURL == "" {
		return nil
	}
	return &ManagerClient{
		baseURL:     strings.TrimRight(cfg.ManagerBaseURL, "/"),
		StaticToken: cfg.ManagerToken,
		httpClient:  netguard.GuardedHTTPClient(15 * time.Second),
	}
}

// auth 优先服务令牌，否则转发用户 JWT（ToolContext.RawJWT）。
func (c *ManagerClient) auth(req *http.Request, tctx *ToolContext) {
	token := c.StaticToken
	if token == "" && tctx != nil {
		token = tctx.RawJWT
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func (c *ManagerClient) get(ctx context.Context, path string, tctx *ToolContext) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	c.auth(req, tctx)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("manager %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("manager %s: status %d: %s", path, resp.StatusCode, truncate(string(raw), 300))
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode manager response: %w", err)
	}
	// manage-service 信封 {code,message,data}：解包 data。
	if m, ok := out.(map[string]any); ok {
		if data, ok := m["data"]; ok && (m["code"] == nil || eqNum(m["code"], 0)) {
			return data, nil
		}
	}
	return out, nil
}

func eqNum(v any, want int) bool {
	switch n := v.(type) {
	case float64:
		return int(n) == want
	case int:
		return n == want
	}
	return false
}

// resolveAgentID 支持 agent_id 直接给出，或用 ip/sn/hostname 经 quick-search 解析。
// 注意 manage-service 的 quick-search 检索参数名为 keyword，且实例视图的 id 是数字。
func (c *ManagerClient) resolveAgentID(ctx context.Context, tctx *ToolContext, agentID, ip string) (string, error) {
	if agentID != "" {
		return agentID, nil
	}
	if ip == "" {
		return "", fmt.Errorf("agent_id or ip is required")
	}
	data, err := c.get(ctx, "/api/v1/instances/quick-search?keyword="+url.QueryEscape(ip), tctx)
	if err != nil {
		return "", err
	}
	for _, item := range toSlice(data) {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// 精确匹配 ip 字段，避免 LIKE 命中主机名等近邻行。
		if rowIP := strField(m, "ip"); rowIP != "" && rowIP != ip {
			continue
		}
		if id := strField(m, "agent_id", "agentId"); id != "" {
			return id, nil
		}
		if id := numField(m, "agent_id", "agentId", "id"); id > 0 {
			return strconv.FormatUint(id, 10), nil
		}
	}
	return "", fmt.Errorf("no instance resolved for ip %s", ip)
}

func toSlice(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case map[string]any:
		for _, key := range []string{"list", "items", "instances", "agents", "data"} {
			if s, ok := t[key].([]any); ok {
				return s
			}
		}
	}
	return nil
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// numField 取数字字段（manage-service 视图的 id/agent_id 为 JSON number）。
func numField(m map[string]any, keys ...string) uint64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			if v > 0 {
				return uint64(v)
			}
		case uint64:
			if v > 0 {
				return v
			}
		}
	}
	return 0
}

// ---------- 工具 ----------

// OCMListInstanceIPsTool 实例 IP 列表。
type OCMListInstanceIPsTool struct{ Client *ManagerClient }

func (t *OCMListInstanceIPsTool) Name() string { return "ocm_list_instance_ips" }
func (t *OCMListInstanceIPsTool) Description() string {
	return "查询管控面上某实例的全部 IP（内网/外网/额外映射）。"
}
func (t *OCMListInstanceIPsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
		"ip":       map[string]any{"type": "string", "description": "或按 IP 解析实例"},
	})
}

func (t *OCMListInstanceIPsTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		AgentID string `json:"agent_id"`
		IP      string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	id, err := t.Client.resolveAgentID(ctx, tctx, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	return t.Client.get(ctx, "/api/v1/agents/"+id+"/ips", tctx)
}

// OCMDescribeInstanceTool 实例详情。
type OCMDescribeInstanceTool struct{ Client *ManagerClient }

func (t *OCMDescribeInstanceTool) Name() string { return "ocm_describe_instance" }
func (t *OCMDescribeInstanceTool) Description() string {
	return "查询实例详情（主机名/系统/内核/资产信息）。"
}
func (t *OCMDescribeInstanceTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
		"ip":       map[string]any{"type": "string", "description": "或按 IP 解析实例"},
	})
}

func (t *OCMDescribeInstanceTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		AgentID string `json:"agent_id"`
		IP      string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	id, err := t.Client.resolveAgentID(ctx, tctx, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	return t.Client.get(ctx, "/api/v1/agents/"+id, tctx)
}

// OCMListInstancePackagesTool 软件清单。
type OCMListInstancePackagesTool struct{ Client *ManagerClient }

func (t *OCMListInstancePackagesTool) Name() string { return "ocm_list_instance_packages" }
func (t *OCMListInstancePackagesTool) Description() string {
	return "查询实例的软件包清单（来自 agent 上报的 inventory）。"
}
func (t *OCMListInstancePackagesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
		"ip":       map[string]any{"type": "string", "description": "或按 IP 解析实例"},
	})
}

func (t *OCMListInstancePackagesTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		AgentID string `json:"agent_id"`
		IP      string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	id, err := t.Client.resolveAgentID(ctx, tctx, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	return t.Client.get(ctx, "/api/v1/agents/"+id+"/packages", tctx)
}

// OCMListInstanceSystemArgsTool 内核参数清单。
type OCMListInstanceSystemArgsTool struct{ Client *ManagerClient }

func (t *OCMListInstanceSystemArgsTool) Name() string { return "ocm_list_instance_system_args" }
func (t *OCMListInstanceSystemArgsTool) Description() string {
	return "查询实例的系统参数（sysctl/system args，来自 inventory）。"
}
func (t *OCMListInstanceSystemArgsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
		"ip":       map[string]any{"type": "string", "description": "或按 IP 解析实例"},
	})
}

func (t *OCMListInstanceSystemArgsTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		AgentID string `json:"agent_id"`
		IP      string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	id, err := t.Client.resolveAgentID(ctx, tctx, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	return t.Client.get(ctx, "/api/v1/agents/"+id+"/inventory", tctx)
}

// OCMListInstancePatchesTool 补丁清单（管控面暂未提供 REST 时返回说明）。
type OCMListInstancePatchesTool struct{ Client *ManagerClient }

func (t *OCMListInstancePatchesTool) Name() string { return "ocm_list_instance_patches" }
func (t *OCMListInstancePatchesTool) Description() string {
	return "查询实例补丁清单。注意：当前管控面版本未暴露补丁清单接口。"
}
func (t *OCMListInstancePatchesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
	})
}

func (t *OCMListInstancePatchesTool) Execute(_ context.Context, _ json.RawMessage, _ *ToolContext) (any, error) {
	return map[string]any{
		"patches": []any{},
		"note":    "manager 后端未提供补丁清单 REST；可通过 ocm_describe_instance 查看资产信息",
	}, nil
}

// OCMListMetricsMetaTool 指标元数据。
type OCMListMetricsMetaTool struct{ Client *ManagerClient }

func (t *OCMListMetricsMetaTool) Name() string { return "ocm_list_metrics_meta" }
func (t *OCMListMetricsMetaTool) Description() string {
	return "列出管控面采集的指标元数据（名称/描述/标签）。"
}
func (t *OCMListMetricsMetaTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"keyword": map[string]any{"type": "string", "description": "可选名称过滤"},
	})
}

func (t *OCMListMetricsMetaTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Keyword string `json:"keyword"`
	}
	_ = json.Unmarshal(args, &in)
	path := "/api/v1/metrics/meta"
	if in.Keyword != "" {
		path += "?keyword=" + url.QueryEscape(in.Keyword)
	}
	return t.Client.get(ctx, path, tctx)
}

// OCMListProjectsTool 项目（部门）列表：把项目名映射成 ID，供按项目统计实例使用。
type OCMListProjectsTool struct{ Client *ManagerClient }

func (t *OCMListProjectsTool) Name() string { return "ocm_list_projects" }
func (t *OCMListProjectsTool) Description() string {
	return "列出当前用户可见的项目（部门）及其 ID。需要按项目统计或查询主机时，先用它拿到 project_id。"
}
func (t *OCMListProjectsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"keyword": map[string]any{"type": "string", "description": "可选：按项目名称/英文简称过滤"},
	})
}

func (t *OCMListProjectsTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Keyword string `json:"keyword"`
	}
	_ = json.Unmarshal(args, &in)
	path := "/api/v1/projects?page=1&page_size=200"
	if strings.TrimSpace(in.Keyword) != "" {
		path += "&keyword=" + url.QueryEscape(strings.TrimSpace(in.Keyword))
	}
	return t.Client.get(ctx, path, tctx)
}

// OCMListInstancesTool 实例列表：支持按项目/状态/关键字过滤，是主机计数与在线率统计的入口。
type OCMListInstancesTool struct{ Client *ManagerClient }

func (t *OCMListInstancesTool) Name() string { return "ocm_list_instances" }
func (t *OCMListInstancesTool) Description() string {
	return "分页列出受管主机（实例）：主机名、IP、状态、所属项目/环境、最后心跳。可按项目、状态、关键字过滤，" +
		"用于统计主机总数以及在线/离线/封禁数量。未给 project_id 时返回当前用户可见的全部主机。"
}
func (t *OCMListInstancesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"project_id": map[string]any{"type": "string", "description": "项目（部门）ID；省略则用当前项目，仍为空时查全部可见项目"},
		"status":     map[string]any{"type": "string", "description": "状态过滤：allowed（准入）/blocked（封禁）"},
		"keyword":    map[string]any{"type": "string", "description": "按主机名/IP 关键字过滤"},
		"page":       map[string]any{"type": "string", "description": "页码，默认 1"},
		"page_size":  map[string]any{"type": "string", "description": "每页条数，默认 50、最大 500"},
	})
}

func (t *OCMListInstancesTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		ProjectID string `json:"project_id"`
		Status    string `json:"status"`
		Keyword   string `json:"keyword"`
		Page      string `json:"page"`
		PageSize  string `json:"page_size"`
	}
	_ = json.Unmarshal(args, &in)
	page := clampInt(strings.TrimSpace(in.Page), 1, 1, 1000)
	size := clampInt(strings.TrimSpace(in.PageSize), 50, 1, 500)
	query := "?page=" + strconv.Itoa(page) + "&page_size=" + strconv.Itoa(size)
	if status := strings.TrimSpace(in.Status); status != "" {
		query += "&status=" + url.QueryEscape(status)
	}
	if keyword := strings.TrimSpace(in.Keyword); keyword != "" {
		query += "&keyword=" + url.QueryEscape(keyword)
	}
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" && tctx != nil {
		// 未显式指定时沿用控制台当前项目，避免把全部可见项目的主机混在一起统计。
		projectID = strings.TrimSpace(tctx.ProjectID)
	}
	path := "/api/v1/agents" + query
	if projectID != "" {
		path = "/api/v1/projects/" + url.PathEscape(projectID) + "/instances" + query
	}
	return t.Client.get(ctx, path, tctx)
}

// clampInt 解析可选整型参数并夹到 [min,max]，非法输入回落到 fallback。
func clampInt(raw string, fallback, min, max int) int {
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

// RegisterManagerTools 组装 ocm_* 工具；ManagerBaseURL 未配置时跳过。
func RegisterManagerTools(r *Registry, cfg *conf.IntegrationConfig) bool {
	client := NewManagerClient(cfg)
	if client == nil {
		return false
	}
	r.Register(&OCMListInstanceIPsTool{Client: client})
	r.Register(&OCMDescribeInstanceTool{Client: client})
	r.Register(&OCMListInstancePackagesTool{Client: client})
	r.Register(&OCMListInstanceSystemArgsTool{Client: client})
	r.Register(&OCMListInstancePatchesTool{Client: client})
	r.Register(&OCMListMetricsMetaTool{Client: client})
	r.Register(&OCMListProjectsTool{Client: client})
	r.Register(&OCMListInstancesTool{Client: client})
	return true
}
