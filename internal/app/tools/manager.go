package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/pkg/httpjson"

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

func (c *ManagerClient) get(ctx context.Context, path string, tctx *ToolContext) (any, error) {
	resp, err := httpjson.DoRaw(ctx, c.httpClient, httpjson.Request{
		Method: http.MethodGet,
		URL:    c.baseURL + path,
		Header: func(h http.Header) {
			token := c.StaticToken
			if token == "" && tctx != nil {
				token = tctx.RawJWT
			}
			if token != "" {
				h.Set("Authorization", "Bearer "+token)
			}
		},
	}, 2<<20)
	if err != nil {
		return nil, fmt.Errorf("manager %s: %w", path, err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("manager %s: status %d: %s", path, resp.StatusCode, truncate(string(resp.Body), 300))
	}
	var out any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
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
	agentID = strings.TrimSpace(agentID)
	ip = strings.TrimSpace(ip)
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
		// 精确匹配 ip 字段：缺少 ip 或 ip 不一致都不能当作命中，避免 LIKE
		// 命中的主机名/缺失字段行把任务派到错误主机。
		if rowIP := strings.TrimSpace(strField(m, "ip")); rowIP == "" || rowIP != ip {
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

// agentPathTool 表驱动的实例查询工具：按 agent_id/ip 解析实例后 GET
// 一个固定子路径。ips/describe/packages/inventory 四个工具除名称、描述、
// 路径后缀外完全同构——新增同类工具只需往 registerManagerTools 的表里加一行。
type agentPathTool struct {
	client *ManagerClient
	name   string
	desc   string
	suffix string // 追加在 /api/v1/agents/{id} 之后的子路径（空 = 详情本身）
}

func (t *agentPathTool) Name() string { return t.name }

// RiskLevel 表驱动实例查询（全部 GET 只读）→ 低危（issue #10 矩阵）。
func (t *agentPathTool) RiskLevel() RiskLevel { return RiskLow }

func (t *agentPathTool) Description() string { return t.desc }
func (t *agentPathTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
		"ip":       map[string]any{"type": "string", "description": "或按 IP 解析实例"},
	})
}

func (t *agentPathTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		AgentID string `json:"agent_id"`
		IP      string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	id, err := t.client.resolveAgentID(ctx, tctx, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	return t.client.get(ctx, "/api/v1/agents/"+id+t.suffix, tctx)
}

// ManagerListInstancePatchesTool 补丁清单（管控面暂未提供 REST 时返回说明）。
type ManagerListInstancePatchesTool struct{ Client *ManagerClient }

func (t *ManagerListInstancePatchesTool) Name() string { return "manage_list_instance_patches" }

// RiskLevel 只读静态说明（无后端调用）→ 低危（issue #10 矩阵）。
func (t *ManagerListInstancePatchesTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerListInstancePatchesTool) Description() string {
	return "查询实例补丁清单。注意：当前管控面版本未暴露补丁清单接口。"
}
func (t *ManagerListInstancePatchesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"agent_id": map[string]any{"type": "string", "description": "实例（agent）ID"},
	})
}

func (t *ManagerListInstancePatchesTool) Execute(_ context.Context, _ json.RawMessage, _ *ToolContext) (any, error) {
	return map[string]any{
		"patches": []any{},
		"note":    "manager 后端未提供补丁清单 REST；可通过 manage_describe_instance 查看资产信息",
	}, nil
}

// ManagerListMetricsMetaTool 指标元数据。
type ManagerListMetricsMetaTool struct{ Client *ManagerClient }

func (t *ManagerListMetricsMetaTool) Name() string { return "manage_list_metrics_meta" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *ManagerListMetricsMetaTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerListMetricsMetaTool) Description() string {
	return "列出管控面采集的指标元数据（名称/描述/标签）。"
}
func (t *ManagerListMetricsMetaTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"keyword": map[string]any{"type": "string", "description": "可选名称过滤"},
	})
}

func (t *ManagerListMetricsMetaTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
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

// ManagerListProjectsTool 项目（部门）列表：把项目名映射成 ID，供按项目统计实例使用。
type ManagerListProjectsTool struct{ Client *ManagerClient }

func (t *ManagerListProjectsTool) Name() string { return "manage_list_projects" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *ManagerListProjectsTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerListProjectsTool) Description() string {
	return "列出当前用户可见的项目（部门）及其 ID。按项目查询主机时先获取 project_id。若有 next_offset，用相同关键词和该 offset 继续查询。"
}
func (t *ManagerListProjectsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"keyword": map[string]any{"type": "string", "description": "可选：按项目名称/英文简称过滤"},
		"offset":  map[string]any{"type": "integer", "minimum": 0, "description": "起始位置，首次省略，续查传上次返回的 next_offset"},
	})
}

func (t *ManagerListProjectsTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Keyword string `json:"keyword"`
		Offset  int    `json:"offset"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid project query: %w", err)
		}
	}
	if in.Offset < 0 {
		return nil, fmt.Errorf("offset must be non-negative")
	}
	// Manage 每页最多 100 行。只返回定位部门所需的字段，给聊天服务的
	// 16000 字节结果上限留出汇总空间。单个大部门列表可以按 offset 续查。
	const listBudget = 15000
	size := 100
	rows := make([]any, 0, size)
	seen := make(map[uint64]bool)
	used := 0
	offset := in.Offset
	keyword := strings.TrimSpace(in.Keyword)
	for {
		page := offset/size + 1
		path := fmt.Sprintf("/api/v1/projects?page=%d&page_size=%d", page, size)
		if keyword != "" {
			path += "&keyword=" + url.QueryEscape(keyword)
		}
		res, err := t.Client.get(ctx, path, tctx)
		if err != nil {
			return nil, err
		}
		data, _ := res.(map[string]any)
		// ManagerClient.get 通过 json.Unmarshal 解码，计数应为非负整数。
		count, ok := data["total"].(float64)
		if !ok || count < 0 || float64(int(count)) != count {
			return nil, fmt.Errorf("invalid manager project list")
		}
		total := int(count)
		if actual := int(numField(data, "page_size")); actual > 0 && actual < size {
			size = actual
			if page != offset/size+1 {
				continue
			}
		}
		if actual := int(numField(data, "page")); actual > 0 && actual != page {
			return nil, fmt.Errorf("manager returned project page %d, expected %d", actual, page)
		}
		items := toSlice(data)
		start := offset % size
		if len(items) > size || (len(items) > 0 && offset-start > total-len(items)) {
			return nil, fmt.Errorf("manager project page %d exceeds reported size or total", page)
		}
		if offset < total && len(items) <= start {
			return nil, fmt.Errorf("manager project page %d ended before total %d", page, total)
		}
		for i := start; i < len(items); i++ {
			item, _ := items[i].(map[string]any)
			id := numField(item, "id")
			if id == 0 || seen[id] {
				return nil, fmt.Errorf("invalid or repeated project on page %d, please refresh", page)
			}
			row := map[string]any{"id": id, "name": strField(item, "name")}
			for _, key := range []string{"en_name", "my_role"} {
				if value := strField(item, key); value != "" {
					row[key] = value
				}
			}
			encoded, err := json.Marshal(row)
			if err != nil {
				return nil, err
			}
			if used+len(encoded)+1 > listBudget {
				if len(rows) == 0 {
					return nil, fmt.Errorf("project %d exceeds result size limit", id)
				}
				return map[string]any{"list": rows, "total": total, "offset": in.Offset, "returned": len(rows), "complete": false, "next_offset": offset}, nil
			}
			seen[id] = true
			used += len(encoded) + 1
			rows = append(rows, row)
			offset++
		}
		if offset >= total {
			return map[string]any{"list": rows, "total": total, "offset": in.Offset, "returned": len(rows), "complete": true}, nil
		}
		if len(items) != size {
			return nil, fmt.Errorf("incomplete manager project page %d", page)
		}
	}
}

// ManagerListInstancesTool 实例列表：支持按项目/状态/关键字过滤，是主机计数与在线率统计的入口。
type ManagerListInstancesTool struct{ Client *ManagerClient }

func (t *ManagerListInstancesTool) Name() string { return "manage_list_instances" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *ManagerListInstancesTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerListInstancesTool) Description() string {
	return "分页列出受管主机（实例）：返回精简行（id/hostname/ip/status/online/agent_version/os_name/arch/project_id/last_seen_at）" +
		"与 summary（offline/online/allowed/blocked 计数：scope=all_matched 表示返回行数等于匹配总数、计数即全量；" +
		"scope=current_page 表示只统计当前页）。统计总数/在线/离线/封禁直接读 summary，不要靠翻页凑数。" +
		"可按项目、状态（allowed/blocked）、关键字过滤；未给 project_id 时用当前项目，仍为空则查全部可见主机。"
}
func (t *ManagerListInstancesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"project_id": map[string]any{"type": "string", "description": "项目（部门）ID；省略则用当前项目，仍为空时查全部可见项目"},
		"status":     map[string]any{"type": "string", "description": "状态过滤：allowed（准入）/blocked（封禁）"},
		"keyword":    map[string]any{"type": "string", "description": "按主机名/IP 关键字过滤"},
		"page":       map[string]any{"type": "string", "description": "页码，默认 1"},
		"page_size":  map[string]any{"type": "string", "description": "每页条数，默认 50、最大 100"},
	})
}

func (t *ManagerListInstancesTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		ProjectID string `json:"project_id"`
		Status    string `json:"status"`
		Keyword   string `json:"keyword"`
		Page      string `json:"page"`
		PageSize  string `json:"page_size"`
	}
	_ = json.Unmarshal(args, &in)
	page := clampInt(strings.TrimSpace(in.Page), 1, 1, 1000)
	// page_size 钳到服务端真实上限（issue #15）：manage-service
	// normalizePaging 的 maxPageSize=100（internal/app/agent/service.go，
	// /api/v1/agents 与 /projects/:id/instances 同源），超限会被服务端改写，
	// 提前钳制让描述「最大 100」与实际发出的请求一致。
	size := clampInt(strings.TrimSpace(in.PageSize), 50, 1, 100)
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
	res, err := t.Client.get(ctx, path, tctx)
	if err != nil {
		return nil, err
	}
	return compactInstanceList(res, page, size), nil
}

// compactInstanceList 把实例列表收敛成「精简行 + 在线/封禁汇总」。
//
// 为什么不在工具层直接回吐服务端原对象：每行 29 个字段约 800 字节，
// 23 台主机 = 19KB，超过回灌模型的 16KB 截断阈值后被截成 9 条预览；
// 模型拿不到全量行、也没有在线/封禁计数，只能按 IP 前缀拆关键字分页
// 绕路（2026-12-15 实测「多少台在线」仍发了 15 次工具调用，issue #12 回归）。
// 这里只保留定位与判断所需字段（约 1/6 体积），并附 summary：
// 当前页计数 scope=current_page；当返回行数 == 服务端 total 时 scope=all_matched，
// 模型一次调用即可直接回答总数/在线/离线/封禁。
func compactInstanceList(res any, page, size int) any {
	m, ok := res.(map[string]any)
	if !ok {
		return res
	}
	rows := toSlice(m)
	if rows == nil {
		return res
	}
	type row = map[string]any
	out := make([]row, 0, len(rows))
	counts := map[string]int{"online": 0, "offline": 0, "allowed": 0, "blocked": 0}
	for _, raw := range rows {
		r, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		item := row{
			"id":            r["id"],
			"hostname":      r["hostname"],
			"ip":            r["ip"],
			"status":        r["status"],
			"online":        r["online"],
			"agent_version": r["agent_version"],
			"os_name":       r["os_name"],
			"arch":          r["arch"],
			"project_id":    r["project_id"],
			"last_seen_at":  r["last_seen_at"],
		}
		out = append(out, item)
		switch strField(r, "online") {
		case "online":
			counts["online"]++
		case "offline":
			counts["offline"]++
		}
		switch strField(r, "status") {
		case "allowed":
			counts["allowed"]++
		case "blocked":
			counts["blocked"]++
		}
	}
	total := 0
	if n, ok := m["total"].(float64); ok {
		total = int(n)
	}
	scope := "current_page"
	if len(out) == total {
		scope = "all_matched"
	}
	outMap := map[string]any{
		"list": out,
		"summary": map[string]any{
			"scope": scope, "returned": len(out), "total": m["total"],
			"online": counts["online"], "offline": counts["offline"],
			"allowed": counts["allowed"], "blocked": counts["blocked"],
		},
		"total": m["total"], "page": m["page"], "page_size": m["page_size"],
	}
	if m["page"] == nil {
		outMap["page"] = page
	}
	if m["page_size"] == nil {
		outMap["page_size"] = size
	}
	return outMap
}

// ManagerGetAssetContextTool 主机业务归属摘要（Ark 经 manage-service 聚合的
// 授权只读摘要：部门/环境、关联应用、负责人、最近变更）。缺少项目上下文时
// 直接拒绝，不跨项目猜测。
type ManagerGetAssetContextTool struct{ Client *ManagerClient }

func (t *ManagerGetAssetContextTool) Name() string { return "manage_get_instance_asset_context" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *ManagerGetAssetContextTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ManagerGetAssetContextTool) Description() string {
	return "查询主机已授权的业务归属摘要（部门/环境、关联应用、应用/环境/主机负责人、最近变更）。" +
		"只读；state=linked 表示已核实匹配，unlinked 表示最近清单无匹配，restricted 表示权限或范围不足，" +
		"stale 表示超过同步新鲜度，unavailable/disabled 表示未配置或不可达。跨项目与不存在统一 404。"
}
func (t *ManagerGetAssetContextTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"project_id": map[string]any{"type": "string", "description": "项目（部门）ID；省略则用当前项目"},
		"agent_id":   map[string]any{"type": "string", "description": "主机（agent）ID"},
		"ip":         map[string]any{"type": "string", "description": "或按 IP 解析主机"},
	})
}

func (t *ManagerGetAssetContextTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		ProjectID string `json:"project_id"`
		AgentID   string `json:"agent_id"`
		IP        string `json:"ip"`
	}
	_ = json.Unmarshal(args, &in)
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" && tctx != nil {
		projectID = strings.TrimSpace(tctx.ProjectID)
	}
	if projectID == "" {
		return nil, fmt.Errorf("project_id is required for asset context")
	}
	id, err := t.Client.resolveAgentID(ctx, tctx, strings.TrimSpace(in.AgentID), strings.TrimSpace(in.IP))
	if err != nil {
		return nil, err
	}
	return t.Client.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/instances/"+url.PathEscape(id)+"/asset-context", tctx)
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

// RegisterManagerTools 组装 manage_* 工具；ManagerBaseURL 未配置时跳过。
func RegisterManagerTools(r *Registry, cfg *conf.IntegrationConfig) bool {
	client := NewManagerClient(cfg)
	if client == nil {
		return false
	}
	for _, spec := range []agentPathTool{
		{name: "manage_list_instance_ips", desc: "查询管控面上某实例的全部 IP（内网/外网/额外映射）。", suffix: "/ips"},
		{name: "manage_describe_instance", desc: "查询实例详情（主机名/系统/内核/资产信息）。", suffix: ""},
		{name: "manage_list_instance_packages", desc: "查询实例的软件包清单（来自 agent 上报的 inventory）。", suffix: "/packages"},
		{name: "manage_list_instance_system_args", desc: "查询实例的系统参数（sysctl/system args，来自 inventory）。", suffix: "/inventory"},
	} {
		spec := spec
		spec.client = client
		r.Register(&spec)
	}
	r.Register(&ManagerListInstancePatchesTool{Client: client})
	r.Register(&ManagerListMetricsMetaTool{Client: client})
	r.Register(&ManagerListProjectsTool{Client: client})
	r.Register(&ManagerListInstancesTool{Client: client})
	r.Register(&ManagerGetAssetContextTool{Client: client})
	r.Register(&ManagerListEvidenceTool{Client: client})
	r.Register(&ManagerGetEvidenceTool{Client: client})
	r.Register(&ManagerRemediationSuggestionTool{Client: client})
	return true
}
