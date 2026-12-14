package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
)

// MsgETLClient 时序指标旁路客户端：旧 旧系统 msg-etl 的 tRPC JSON 面板
// （/trpc.manage.msg_etl.Metrics/*）。响应信封 {"success":bool,"data":...}。
// 鉴权转发用户 JWT（对齐上游 head_key 行为）。
type MsgETLClient struct {
	baseURL    string
	httpClient *http.Client
}

// NewMsgETLClient 构造；baseURL 为空时工具组不注册。
func NewMsgETLClient(cfg *conf.IntegrationConfig) *MsgETLClient {
	if cfg.MsgETLBaseURL == "" {
		return nil
	}
	return &MsgETLClient{
		baseURL:    strings.TrimRight(cfg.MsgETLBaseURL, "/"),
		httpClient: netguard.GuardedHTTPClient(15 * time.Second),
	}
}

// call 发起 tRPC JSON POST；success=false 视为业务错误。
func (c *MsgETLClient) call(ctx context.Context, method string, reqBody any, tctx *ToolContext) (any, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/trpc.manage.msg_etl.Metrics/"+method, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tctx != nil && tctx.RawJWT != "" {
		req.Header.Set("Authorization", "Bearer "+tctx.RawJWT)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("msg_etl %s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("msg_etl %s: status %d: %s", method, resp.StatusCode, truncate(string(raw), 300))
	}
	var envelope struct {
		Success bool   `json:"success"`
		ErrMsg  string `json:"err_msg"`
		Data    any    `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode msg_etl response: %w", err)
	}
	if !envelope.Success {
		return nil, fmt.Errorf("msg_etl %s: %s", method, envelope.ErrMsg)
	}
	return envelope.Data, nil
}

// normalizeRFC3339 时间归一（RFC3339 UTC，对齐上游）。
func normalizeRFC3339(t string) (string, error) {
	if t == "" {
		return "", fmt.Errorf("time is required (RFC3339)")
	}
	parsed, err := time.Parse(time.RFC3339, t)
	if err != nil {
		return "", fmt.Errorf("invalid time %q: %w", t, err)
	}
	return parsed.UTC().Format(time.RFC3339), nil
}

// AIMetricsOverviewTool 指标总览。
type AIMetricsOverviewTool struct{ Client *MsgETLClient }

func (t *AIMetricsOverviewTool) Name() string { return "manage_metrics_overview" }

// RiskLevel 只读指标查询（ListMetricsData）→ 低危（issue #10 矩阵）。
func (t *AIMetricsOverviewTool) RiskLevel() RiskLevel { return RiskLow }

func (t *AIMetricsOverviewTool) Description() string {
	return "查询目标机器近期指标总览（CPU/内存/磁盘/网络等常用指标的最新概要）。"
}
func (t *AIMetricsOverviewTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"ip"}, map[string]any{
		"ip":      map[string]any{"type": "string", "description": "目标机 IP"},
		"minutes": map[string]any{"type": "integer", "description": "回看分钟数，默认 30"},
	})
}

func (t *AIMetricsOverviewTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		IP      string `json:"ip"`
		Minutes int    `json:"minutes"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.IP == "" {
		return nil, fmt.Errorf("ip is required")
	}
	if in.Minutes <= 0 {
		in.Minutes = 30
	}
	end := time.Now().UTC()
	start := end.Add(-time.Duration(in.Minutes) * time.Minute)
	return t.Client.call(ctx, "ListMetricsData", map[string]any{
		"ip":        in.IP,
		"start":     start.Format(time.RFC3339),
		"end":       end.Format(time.RFC3339),
		"page_size": 200,
	}, tctx)
}

// AIMetricsQueryTool 指标点查。
type AIMetricsQueryTool struct{ Client *MsgETLClient }

func (t *AIMetricsQueryTool) Name() string { return "manage_metrics_query" }

// RiskLevel 只读指标查询（ListMetricsData）→ 低危（issue #10 矩阵）。
func (t *AIMetricsQueryTool) RiskLevel() RiskLevel { return RiskLow }

func (t *AIMetricsQueryTool) Description() string {
	return "按指标名与时间窗查询机器指标数据点。时间用 RFC3339（如 2026-01-02T15:04:05Z）。"
}
func (t *AIMetricsQueryTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"ip", "metric", "start", "end"}, map[string]any{
		"ip":     map[string]any{"type": "string", "description": "目标机 IP"},
		"metric": map[string]any{"type": "string", "description": "指标名"},
		"start":  map[string]any{"type": "string", "description": "开始时间 RFC3339"},
		"end":    map[string]any{"type": "string", "description": "结束时间 RFC3339"},
		"tags":   map[string]any{"type": "object", "description": "可选标签过滤"},
	})
}

func (t *AIMetricsQueryTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		IP     string         `json:"ip"`
		Metric string         `json:"metric"`
		Start  string         `json:"start"`
		End    string         `json:"end"`
		Tags   map[string]any `json:"tags"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if in.IP == "" || in.Metric == "" {
		return nil, fmt.Errorf("ip and metric are required")
	}
	start, err := normalizeRFC3339(in.Start)
	if err != nil {
		return nil, err
	}
	end, err := normalizeRFC3339(in.End)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"ip": in.IP, "metric": in.Metric, "start": start, "end": end}
	if in.Tags != nil {
		body["tags"] = in.Tags
	}
	return t.Client.call(ctx, "ListMetricsData", body, tctx)
}

// AIMetricsSeriesTool 指标时间序列。
type AIMetricsSeriesTool struct{ Client *MsgETLClient }

func (t *AIMetricsSeriesTool) Name() string { return "manage_metrics_series" }

// RiskLevel 只读指标查询（ListMetricsSeries）→ 低危（issue #10 矩阵）。
func (t *AIMetricsSeriesTool) RiskLevel() RiskLevel { return RiskLow }

func (t *AIMetricsSeriesTool) Description() string {
	return "按时间窗查询指标聚合序列（avg/min/max，用于趋势判断）。时间用 RFC3339。"
}
func (t *AIMetricsSeriesTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"ip", "metric", "start", "end"}, map[string]any{
		"ip":     map[string]any{"type": "string", "description": "目标机 IP"},
		"metric": map[string]any{"type": "string", "description": "指标名"},
		"start":  map[string]any{"type": "string", "description": "开始时间 RFC3339"},
		"end":    map[string]any{"type": "string", "description": "结束时间 RFC3339"},
		"step":   map[string]any{"type": "string", "description": "聚合步长，如 1m/5m，默认 1m"},
	})
}

func (t *AIMetricsSeriesTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		IP     string `json:"ip"`
		Metric string `json:"metric"`
		Start  string `json:"start"`
		End    string `json:"end"`
		Step   string `json:"step"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if in.IP == "" || in.Metric == "" {
		return nil, fmt.Errorf("ip and metric are required")
	}
	start, err := normalizeRFC3339(in.Start)
	if err != nil {
		return nil, err
	}
	end, err := normalizeRFC3339(in.End)
	if err != nil {
		return nil, err
	}
	if in.Step == "" {
		in.Step = "1m"
	}
	return t.Client.call(ctx, "ListMetricsSeries", map[string]any{
		"ip": in.IP, "metric": in.Metric, "start": start, "end": end, "step": in.Step,
	}, tctx)
}

// RegisterMsgETLTools 组装 ai_metrics_* 工具；MsgETLBaseURL 未配置时跳过。
func RegisterMsgETLTools(r *Registry, cfg *conf.IntegrationConfig) bool {
	client := NewMsgETLClient(cfg)
	if client == nil {
		return false
	}
	r.Register(&AIMetricsOverviewTool{Client: client})
	r.Register(&AIMetricsQueryTool{Client: client})
	r.Register(&AIMetricsSeriesTool{Client: client})
	return true
}
