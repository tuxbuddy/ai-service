package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/oekit/pkg/httpjson"
	"github.com/oekit/pkg/stringx"

	"github.com/oekit/concurrency/retry"
	"github.com/tuxbuddy/ai-service/internal/conf"

	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
)

// DiagClient 监控诊断上游客户端（diagagent 多轮诊断 + diaglite 网关）。
// 端点对齐 ops-mate diaglite/diagagent 的 HTTP API。
type DiagClient struct {
	agentBase   string // diagagent，如 http://127.0.0.1:8788
	liteBase    string // diaglite，如 http://127.0.0.1:8787
	authHeader  string // 完整头，如 "Authorization: Bearer xxx"
	agentToken  string // diagagent 独立令牌，不传给 diaglite
	httpClient  *http.Client
	pollEvery   time.Duration
	waitTimeout time.Duration
}

// NewDiagClient 从配置构造；DiagagentBaseURL 为空时 diag 工具组不注册。
func NewDiagClient(cfg *conf.DiagConfig) *DiagClient {
	timeout := time.Duration(cfg.RequestTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	wait := time.Duration(cfg.DefaultSessionTimeoutSec) * time.Second
	if wait <= 0 {
		wait = 30 * time.Minute
	}
	poll := time.Duration(cfg.PollIntervalSec * float64(time.Second))
	if poll <= 0 {
		poll = 5 * time.Second
	}
	client := netguard.GuardedHTTPClient(timeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &DiagClient{
		agentToken:  strings.TrimSpace(os.Getenv("DIAGAGENT_API_TOKEN")),
		agentBase:   strings.TrimRight(cfg.DiagagentBaseURL, "/"),
		liteBase:    strings.TrimRight(cfg.DiagliteBaseURL, "/"),
		authHeader:  cfg.AuthHeader,
		httpClient:  client,
		pollEvery:   poll,
		waitTimeout: wait,
	}
}

func (c *DiagClient) do(ctx context.Context, base, method, path string, body io.Reader) (map[string]any, error) {
	raw, err := c.doRaw(ctx, base, method, path, body)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("decode diag response: %w", err)
		}
	}
	return out, nil
}

// doRaw 执行请求并返回原始 JSON 响应体（结构化消费方——incident-case 导出
// 等——需要保留字段类型，不走 map[string]any 中转）。
func (c *DiagClient) doRaw(ctx context.Context, base, method, path string, body io.Reader) (json.RawMessage, error) {
	var payload []byte
	if body != nil {
		var err error
		payload, err = io.ReadAll(body)
		if err != nil {
			return nil, err
		}
	}
	resp, err := httpjson.DoRaw(ctx, c.httpClient, httpjson.Request{
		Method: method,
		URL:    base + path,
		Body:   payload,
		Header: func(h http.Header) {
			if body != nil {
				h.Set("Content-Type", "application/json")
			}
			if c.agentToken != "" && base == c.agentBase && strings.HasPrefix(path, "/v1/agent/") {
				h.Set("Authorization", "Bearer "+c.agentToken)
			} else if c.authHeader != "" {
				if k, v, ok := strings.Cut(c.authHeader, ":"); ok {
					h.Set(strings.TrimSpace(k), strings.TrimSpace(v))
				}
			}
		},
	}, 1<<20)
	if err != nil {
		return nil, err
	}
	if method == http.MethodGet && resp.StatusCode == http.StatusNotFound {
		return nil, ErrDiagnosticSourceMissing
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("diag upstream %s%s: status %d: %s", base, path, resp.StatusCode, truncate(string(resp.Body), 300))
	}
	return json.RawMessage(resp.Body), nil
}

// ErrDiagnosticSourceMissing only represents a 404 from the upstream.
// Never turn an invalid or mismatched response into a request to another source.
var ErrDiagnosticSourceMissing = errors.New("诊断来源不存在")

func (c *DiagClient) readByID(ctx context.Context, base, prefix, id string) (json.RawMessage, error) {
	if !sessionRef.MatchString(id) {
		return nil, errors.New("无效的诊断编号")
	}
	raw, err := c.doRaw(ctx, base, http.MethodGet, prefix+id, nil)
	if err != nil {
		return nil, err
	}
	var object struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &object) != nil || object.ID != id {
		return nil, errors.New("返回的诊断编号与请求不一致")
	}
	return raw, nil
}

// SessionJSON 按 ID 拉取 diagagent 会话原始 JSON（incident-case 导出用）。
func (c *DiagClient) SessionJSON(ctx context.Context, id string) (json.RawMessage, error) {
	return c.readByID(ctx, c.agentBase, "/v1/agent/sessions/", id)
}

// TaskJSON 按 ID 拉取 diaglite 任务原始 JSON（incident-case 导出用）。
func (c *DiagClient) TaskJSON(ctx context.Context, id string) (json.RawMessage, error) {
	return c.readByID(ctx, c.liteBase, "/v1/tasks/", id)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	out, _ := stringx.TruncBytes(s, n)
	return out + "..."
}

// createSession POST /v1/agent/sessions。
func (c *DiagClient) createSession(ctx context.Context, ip, q string) (string, error) {
	payload, _ := json.Marshal(map[string]string{"ip": ip, "q": q})
	out, err := c.do(ctx, c.agentBase, http.MethodPost, "/v1/agent/sessions", strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	id, _ := out["id"].(string)
	if !sessionRef.MatchString(id) {
		return "", fmt.Errorf("diagagent returned invalid session id")
	}
	return id, nil
}

// getSession GET /v1/agent/sessions/{id}。
func (c *DiagClient) getSession(ctx context.Context, id string) (map[string]any, error) {
	body, err := c.SessionJSON(ctx, id)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw["id"] != id {
		return nil, errors.New("无法核对诊断会话")
	}
	captureReview(ctx, id, raw)
	return sessionForChat(raw, false), nil
}

// waitSession 轮询到终态（对齐上游 wait_session 语义）。
func (c *DiagClient) waitSession(ctx context.Context, id string) (map[string]any, error) {
	var last map[string]any
	err := retry.Poll(ctx, c.pollEvery, c.waitTimeout, func() (bool, error) {
		sess, err := c.getSession(ctx, id)
		if err != nil {
			return false, err
		}
		last = sess
		switch status, _ := sess["status"].(string); status {
		case "success", "failed", "timeout", "cancelled":
			return true, nil
		}
		return false, nil
	})
	if err == nil {
		return last, nil
	}
	if errors.Is(err, retry.ErrTimeout) {
		if last == nil {
			last = map[string]any{}
		}
		last["timed_out"] = true
		return last, nil
	}
	return last, err
}

// DiagnoseMachineTool 发起多轮 LLM 诊断并等待最终报告。
type DiagnoseMachineTool struct{ Client *DiagClient }

func (t *DiagnoseMachineTool) Name() string { return "manage_diagnose_machine" }

// RiskLevel AI 诊断会话发起（diagagent 多轮执行面）→ 高危（issue #10 矩阵）。
func (t *DiagnoseMachineTool) RiskLevel() RiskLevel { return RiskHigh }

func (t *DiagnoseMachineTool) Description() string {
	return "对目标机器发起 AI 综合诊断：按问题自动选择只读检查项、收集证据并生成诊断报告（Markdown）。适合模糊问题，如\"机器负载高\"\"服务响应慢\"。"
}

func (t *DiagnoseMachineTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"ip", "question"}, map[string]any{
		"ip":       map[string]any{"type": "string", "description": "目标机 IP"},
		"question": map[string]any{"type": "string", "description": "诊断问题（自然语言）"},
		"timeout":  map[string]any{"type": "integer", "description": "最长等待秒数，默认 600"},
	})
}

func (t *DiagnoseMachineTool) Execute(ctx context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	var in struct {
		IP       string `json:"ip"`
		Question string `json:"question"`
		Timeout  int    `json:"timeout"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if in.IP == "" || in.Question == "" {
		return nil, fmt.Errorf("ip and question are required")
	}
	runCtx := ctx
	if in.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(in.Timeout)*time.Second)
		defer cancel()
	}
	id, err := t.Client.createSession(runCtx, in.IP, in.Question)
	if err != nil {
		return nil, err
	}
	sess, err := t.Client.waitSession(runCtx, id)
	if err != nil && sess == nil {
		return nil, err
	}
	return sess, nil
}

// GetDiagnosisSessionTool 查询诊断会话详情。
type GetDiagnosisSessionTool struct{ Client *DiagClient }

func (t *GetDiagnosisSessionTool) Name() string { return "manage_get_diagnosis_session" }

// RiskLevel 只读查询 → 低危（issue #10 矩阵）。
func (t *GetDiagnosisSessionTool) RiskLevel() RiskLevel { return RiskLow }

func (t *GetDiagnosisSessionTool) Description() string {
	return "按 ID 查询诊断会话状态与报告。"
}
func (t *GetDiagnosisSessionTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"session_id"}, map[string]any{
		"session_id": map[string]any{"type": "string", "description": "诊断会话 ID"},
	})
}

func (t *GetDiagnosisSessionTool) Execute(ctx context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.SessionID == "" {
		return nil, fmt.Errorf("session_id is required")
	}
	return t.Client.getSession(ctx, in.SessionID)
}

// ListRecentDiagnosisSessionsTool 最近诊断会话列表。
type ListRecentDiagnosisSessionsTool struct{ Client *DiagClient }

func (t *ListRecentDiagnosisSessionsTool) Name() string {
	return "manage_list_recent_diagnosis_sessions"
}

// RiskLevel 只读列举 → 低危（issue #10 矩阵）。
func (t *ListRecentDiagnosisSessionsTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ListRecentDiagnosisSessionsTool) Description() string {
	return "列出最近的诊断会话（状态/问题/IP）。"
}
func (t *ListRecentDiagnosisSessionsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"limit": map[string]any{"type": "integer", "description": "条数，默认 10"},
	})
}

func (t *ListRecentDiagnosisSessionsTool) Execute(ctx context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	var in struct {
		Limit int `json:"limit"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &in)
	}
	if in.Limit <= 0 {
		in.Limit = 10
	}
	raw, err := t.Client.do(ctx, t.Client.agentBase, http.MethodGet, fmt.Sprintf("/v1/agent/sessions?limit=%d", in.Limit), nil)
	if err != nil {
		return nil, err
	}
	return sessionsForChat(raw), nil
}

// ListDiagnosisPresetsTool 诊断检查项目录。
type ListDiagnosisPresetsTool struct{ Client *DiagClient }

func (t *ListDiagnosisPresetsTool) Name() string { return "manage_list_diagnosis_presets" }

// RiskLevel 只读目录 → 低危（issue #10 矩阵）。
func (t *ListDiagnosisPresetsTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ListDiagnosisPresetsTool) Description() string {
	return "列出可用的只读诊断检查项（preset 目录）。"
}
func (t *ListDiagnosisPresetsTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{})
}

func (t *ListDiagnosisPresetsTool) Execute(ctx context.Context, _ json.RawMessage, _ *ToolContext) (any, error) {
	return t.Client.do(ctx, t.Client.liteBase, http.MethodGet, "/v1/catalog?compact=1", nil)
}

// SearchDiagnosisKBTool 诊断知识库检索（diaglite 内置 RAG）。
type SearchDiagnosisKBTool struct{ Client *DiagClient }

func (t *SearchDiagnosisKBTool) Name() string { return "manage_search_diagnosis_kb" }

// RiskLevel 只读检索 → 低危（issue #10 矩阵）。
func (t *SearchDiagnosisKBTool) RiskLevel() RiskLevel { return RiskLow }

func (t *SearchDiagnosisKBTool) Description() string {
	return "在诊断知识库（运维文档语料）中检索相关条目。"
}
func (t *SearchDiagnosisKBTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"query"}, map[string]any{
		"query": map[string]any{"type": "string", "description": "检索关键词"},
		"limit": map[string]any{"type": "integer", "description": "条数，默认 5"},
	})
}

func (t *SearchDiagnosisKBTool) Execute(ctx context.Context, args json.RawMessage, _ *ToolContext) (any, error) {
	var in struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Query == "" {
		return nil, fmt.Errorf("query is required")
	}
	if in.Limit <= 0 {
		in.Limit = 5
	}
	return t.Client.do(ctx, t.Client.liteBase, http.MethodGet,
		fmt.Sprintf("/v1/rag/search?q=%s&limit=%d", urlQueryEscape(in.Query), in.Limit), nil)
}

func urlQueryEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, " ", "%20"), "&", "%26")
}

// RegisterDiagTools 组装 diag 工具；DiagagentBaseURL 未配置时跳过。
func RegisterDiagTools(r *Registry, cfg *conf.DiagConfig) bool {
	if cfg == nil || cfg.DiagagentBaseURL == "" {
		return false
	}
	c := NewDiagClient(cfg)
	r.Register(&DiagnoseMachineTool{Client: c})
	r.Register(&GetDiagnosisSessionTool{Client: c})
	r.Register(&ListRecentDiagnosisSessionsTool{Client: c})
	if cfg.DiagliteBaseURL != "" {
		r.Register(&ListDiagnosisPresetsTool{Client: c})
		r.Register(&SearchDiagnosisKBTool{Client: c})
	}
	return true
}
