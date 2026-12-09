package diagagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/executor"
)

// isTerminalTaskStatus diaglite 任务终态判定（与 manage 执行器同词表）。
func isTerminalTaskStatus(s string) bool {
	switch s {
	case "success", "failed", "timeout", "dispatch_error":
		return true
	}
	return false
}

// TaskView 对齐 diaglite GET /v1/tasks/{id} 返回的 JSON（字段子集即可）。
type TaskView struct {
	ID         string   `json:"id"`
	IP         string   `json:"ip"`
	Targets    []string `json:"targets,omitempty"`
	Status     string   `json:"status"`
	ExitCode   int      `json:"exit_code,omitempty"`
	Output     string   `json:"output,omitempty"`
	Msg        string   `json:"msg,omitempty"`
	PresetID   string   `json:"preset_id,omitempty"`
	Title      string   `json:"title,omitempty"`
	ParamsJSON string   `json:"params_json,omitempty"`
}

type ragSearchResp struct {
	Hits []struct {
		SourceType string `json:"source_type"`
		SourceID   string `json:"source_id"`
		Title      string `json:"title"`
		Snippet    string `json:"snippet"`
	} `json:"hits"`
}

type catalogResp struct {
	PresetQuickRef []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Category string `json:"category"`
	} `json:"preset_quick_ref"`
}

// DiagliteClient 仅 HTTP，不依赖其它微服务。
type DiagliteClient struct {
	Base     string
	Client   *http.Client
	apiToken string
}

func NewDiagliteClient(baseURL string) *DiagliteClient {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return &DiagliteClient{
		Base: b,
		Client: &http.Client{
			Timeout: 120 * time.Second,
		},
		apiToken: strings.TrimSpace(os.Getenv("DIAGLITE_API_TOKEN")),
	}
}

func (c *DiagliteClient) authorize(req *http.Request) {
	if c.apiToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiToken)
	}
}

func (c *DiagliteClient) postJSON(ctx context.Context, path string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	return c.Client.Do(req)
}

func (c *DiagliteClient) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	return c.Client.Do(req)
}

// CreatePresetTask 在目标 ip 上执行 catalog preset。
func (c *DiagliteClient) CreatePresetTask(ctx context.Context, ip, preset string, params map[string]string) (taskID string, err error) {
	payload := map[string]interface{}{
		"ip":     strings.TrimSpace(ip),
		"preset": strings.TrimSpace(preset),
	}
	if len(params) > 0 {
		payload["params"] = params
	}
	resp, err := c.postJSON(ctx, "/v1/tasks", payload)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read create task response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("diaglite POST /v1/tasks: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode create task: %w body=%s", err, string(raw))
	}
	if out.ID == "" {
		return "", fmt.Errorf("empty task id in response: %s", string(raw))
	}
	return out.ID, nil
}

// GetTask 查询任务状态与输出。
func (c *DiagliteClient) GetTask(ctx context.Context, id string) (*TaskView, error) {
	resp, err := c.get(ctx, "/v1/tasks/"+url.PathEscape(id))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read task response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("task not found: %s", id)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("diaglite GET task: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var t TaskView
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// finalQueryTimeout 是 WaitTask 超时后补查最终状态的短超时。
const finalQueryTimeout = 3 * time.Second

// WaitTask 轮询直到终态或 ctx / 超时（轮询体单源 executor.PollUntil）。
// 超时判定沿用自有墙钟 deadline：timeout=0 时即便调用方 ctx 已取消，
// 超时补查分支仍要发出（不因 ctx 形态漏掉 last_status）。
func (c *DiagliteClient) WaitTask(ctx context.Context, id string, poll time.Duration, timeout time.Duration) (*TaskView, error) {
	deadline := time.Now().Add(timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	t, err := executor.PollUntil(ctx, poll,
		func(ctx context.Context) (*TaskView, error) { return c.GetTask(ctx, id) },
		func(v *TaskView) bool { return isTerminalTaskStatus(v.Status) })
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) &&
		time.Now().After(deadline) {
		// 超时后仅用短超时补查一次最终状态，避免脱离调用方超时语义而长时间阻塞。
		lastCtx, lastCancel := context.WithTimeout(context.WithoutCancel(ctx), finalQueryTimeout)
		fresh, _ := c.GetTask(lastCtx, id)
		lastCancel()
		if fresh != nil {
			return fresh, fmt.Errorf("等待任务超时: id=%s last_status=%s", id, fresh.Status)
		}
		return nil, fmt.Errorf("等待任务超时: id=%s", id)
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// RAGSearch 调用 diaglite /v1/rag/search。
func (c *DiagliteClient) RAGSearch(ctx context.Context, q string, limit int) (string, error) {
	if limit <= 0 {
		limit = 10
	}
	u := c.Base + "/v1/rag/search?q=" + url.QueryEscape(q) + fmt.Sprintf("&limit=%d", limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	c.authorize(req)
	resp, err := c.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read rag search response: %w", err)
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return "", fmt.Errorf("RAG 未启用或服务不可用: %s", strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("rag search: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var body ragSearchResp
	if err := json.Unmarshal(raw, &body); err != nil {
		return string(raw), nil
	}
	var b strings.Builder
	for i, h := range body.Hits {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		b.WriteString(fmt.Sprintf("[%s] %s / %s\n%s\n", h.SourceType, h.SourceID, h.Title, h.Snippet))
	}
	if b.Len() == 0 {
		return "(无命中)", nil
	}
	return b.String(), nil
}

// CatalogPresetSummary 拉取 preset 速查表（供 system prompt 或 list_presets 工具）。
func (c *DiagliteClient) CatalogPresetSummary(ctx context.Context) (string, error) {
	resp, err := c.get(ctx, "/v1/catalog?compact=1")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("read catalog response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("catalog: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var cr catalogResp
	if err := json.Unmarshal(raw, &cr); err != nil {
		return string(raw), nil
	}
	var b strings.Builder
	for _, p := range cr.PresetQuickRef {
		b.WriteString(fmt.Sprintf("- %s (%s) [%s]\n", p.ID, p.Name, p.Category))
	}
	if b.Len() == 0 {
		return "(catalog 无 preset_quick_ref，请检查 diaglite 版本)", nil
	}
	return b.String(), nil
}
