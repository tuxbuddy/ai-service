// Package manage 实现 diaglite 的 manage-service 执行后端。
//
// 与上游 ai 的 tms 后端（经 旧系统控制面 TMS 下发 run_artifact，最终由 旧系统
// 的 TCP 帧 + mTLS 通道推给旧版 agent）语义对齐，但直接对接 tuxbuddy 生态的
// manage-service 原生 REST：
//
//	POST /api/v1/artifacts                      上传通用 runner 制品（sha256/md5 CAS）
//	GET  /api/v1/instances/quick-search         按 IP 解析 agent_id / project_id
//	POST /api/v1/projects/:pid/ops-tasks        创建 run_artifact ops 任务
//	GET  /api/v1/ops-tasks/:id                  轮询任务与逐机状态
//
// 任务的末端投递由 manage-service 自己的 agent 通道完成：TCP 连接的 agent 走
// legacy TCP 网关（TCP 帧 + mTLS，bridge 把 run_artifact 翻译为 artifact_md5 +
// args_b64 帧），control_plane HTTP 模式 agent 走 HTTP 拉取执行——调用方无需区分。
package manage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/ai-service/internal/diag/executor"
)

// manage-service REST 路径常量。
const (
	endpointArtifacts    = "api/v1/artifacts"
	endpointArtifactByID = "api/v1/artifacts/%d"
	endpointQuickSearch  = "api/v1/instances/quick-search"
	endpointOpsTasks     = "api/v1/projects/%d/ops-tasks"
	endpointOpsTaskByID  = "api/v1/ops-tasks/%d"
)

// 超管/管理员角色外的调用会被 manage-service 拒绝；响应体上限 4MiB。
const respLimit = 4 << 20

// Client manage-service HTTP 客户端（轻量，仅依赖 net/http）。
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient 创建客户端。baseURL 为 manage-service 根地址；token 为 Bearer JWT。
// httpClient 为 nil 时使用默认客户端（30s 请求超时，任务轮询由 executor 层控 ctx）。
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

// ArtifactRef 制品引用（上传/查询返回）。
type ArtifactRef struct {
	ID     uint64
	MD5    string
	SHA256 string
	Size   int64
}

// AgentRef quick-search 解析出的实例引用。
type AgentRef struct {
	ID        uint64
	IP        string
	Hostname  string
	ProjectID uint64
}

// RunArtifactPayload run_artifact ops 任务载荷。字段同时兼容两类 agent：
// TCP 通道（bridge 取 artifact_id/md5/args/timeout_sec 翻译为 artifact_md5+args_b64 帧）
// 与 control_plane HTTP 模式（artifact_id/sha256/filename/args/interpreter/timeout_sec）。
type RunArtifactPayload struct {
	ArtifactID  uint64            `json:"artifact_id"`
	MD5         string            `json:"md5,omitempty"`
	SHA256      string            `json:"sha256,omitempty"`
	Filename    string            `json:"filename,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Interpreter string            `json:"interpreter,omitempty"`
	TimeoutSec  int               `json:"timeout_sec,omitempty"`
}

// TargetView 逐机执行目标视图。
type TargetView struct {
	AgentID  uint64          `json:"agent_id"`
	Hostname string          `json:"hostname"`
	IP       string          `json:"ip"`
	Status   string          `json:"status"`
	Message  string          `json:"message"`
	Result   json.RawMessage `json:"result,omitempty"`
}

// TaskView ops 任务视图（GetTask 返回含 targets）。
type TaskView struct {
	ID      uint64       `json:"id"`
	Status  string       `json:"status"`
	Summary string       `json:"summary"`
	Targets []TargetView `json:"targets,omitempty"`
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
	return fmt.Sprintf("manage code=%d msg=%s", e.Code, executor.Redact(e.Message))
}

// UploadArtifact 上传制品（通用 runner），返回制品引用（含 md5/sha256）。
func (c *Client) UploadArtifact(ctx context.Context, content []byte, filename string) (*ArtifactRef, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	fw, err := writer.CreateFormFile("file", path.Base(filename))
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(content); err != nil {
		return nil, err
	}
	// name 字段可选；写入便于管控面列表展示。
	_ = writer.WriteField("name", strings.TrimSuffix(path.Base(filename), path.Ext(filename)))
	if err := writer.Close(); err != nil {
		return nil, err
	}
	data, err := c.do(ctx, http.MethodPost, endpointArtifacts, &buf, writer.FormDataContentType())
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		Artifact struct {
			ID     uint64 `json:"id"`
			MD5    string `json:"md5"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"artifact"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("upload: 解析响应失败: %w", err)
	}
	if wrapped.Artifact.ID == 0 {
		return nil, errors.New("upload: 响应缺少 artifact.id")
	}
	return &ArtifactRef{
		ID:     wrapped.Artifact.ID,
		MD5:    wrapped.Artifact.MD5,
		SHA256: wrapped.Artifact.SHA256,
		Size:   wrapped.Artifact.Size,
	}, nil
}

// GetArtifact 查询制品引用（用于预配置 artifact_id 时补齐 md5/sha256）。
// 查询失败不致命，调用方可降级为不带完整性字段。
func (c *Client) GetArtifact(ctx context.Context, id uint64) (*ArtifactRef, error) {
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(endpointArtifactByID, id), nil, "")
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		Artifact struct {
			ID     uint64 `json:"id"`
			MD5    string `json:"md5"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"artifact"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("get artifact: 解析响应失败: %w", err)
	}
	if wrapped.Artifact.ID == 0 {
		return nil, errors.New("get artifact: 响应缺少 artifact.id")
	}
	return &ArtifactRef{
		ID:     wrapped.Artifact.ID,
		MD5:    wrapped.Artifact.MD5,
		SHA256: wrapped.Artifact.SHA256,
		Size:   wrapped.Artifact.Size,
	}, nil
}

// ResolveAgentID 按 IP 经 quick-search 解析实例。优先精确匹配 ip 字段，
// 未命中时取首行（quick-search 为 LIKE 检索，通常已按 IP 收敛）。
func (c *Client) ResolveAgentID(ctx context.Context, ip string) (*AgentRef, error) {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return nil, errors.New("manage: 目标 IP 为空")
	}
	data, err := c.do(ctx, http.MethodGet,
		endpointQuickSearch+"?keyword="+url.QueryEscape(ip), nil, "")
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		List []struct {
			ID        uint64 `json:"id"`
			IP        string `json:"ip"`
			Hostname  string `json:"hostname"`
			ProjectID uint64 `json:"project_id"`
		} `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("quick-search: 解析响应失败: %w", err)
	}
	if len(wrapped.List) == 0 {
		return nil, fmt.Errorf("manage: 未在管控面找到 IP %s 对应的实例", ip)
	}
	for i := range wrapped.List {
		if row := wrapped.List[i]; strings.TrimSpace(row.IP) == ip {
			return &AgentRef{ID: row.ID, IP: row.IP, Hostname: row.Hostname, ProjectID: row.ProjectID}, nil
		}
	}
	first := wrapped.List[0]
	return &AgentRef{ID: first.ID, IP: first.IP, Hostname: first.Hostname, ProjectID: first.ProjectID}, nil
}

// CreateRunArtifactTask 创建 run_artifact ops 任务，返回任务视图（含 targets）。
func (c *Client) CreateRunArtifactTask(ctx context.Context, projectID uint64,
	agentIDs []uint64, payload *RunArtifactPayload,
) (*TaskView, error) {
	if projectID == 0 {
		return nil, errors.New("manage: project_id 为空（配置 executor.manage.project_id 或由目标 agent 解析）")
	}
	if len(agentIDs) == 0 {
		return nil, errors.New("manage: agent_ids 为空")
	}
	body := map[string]any{
		"action":    "run_artifact",
		"agent_ids": agentIDs,
		"payload":   payload,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf(endpointOpsTasks, projectID),
		bytes.NewReader(raw), "application/json")
	if err != nil {
		return nil, err
	}
	return parseTask(data, "create")
}

// GetTask 查询任务状态与逐机目标。
func (c *Client) GetTask(ctx context.Context, taskID uint64) (*TaskView, error) {
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf(endpointOpsTaskByID, taskID), nil, "")
	if err != nil {
		return nil, err
	}
	return parseTask(data, "get")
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

// do 执行请求并解包信封 data 字段。非 2xx 或 code!=0 视为失败。
func (c *Client) do(ctx context.Context, method, subPath string, body io.Reader, contentType string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/"+subPath, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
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
		return nil, fmt.Errorf("manage HTTP %d: %s", resp.StatusCode, executor.Redact(truncate(string(raw), 512)))
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s: 解析响应失败: %s", path.Base(subPath), executor.Redact(truncate(string(raw), 512)))
	}
	if env.Code != 0 {
		return nil, &EnvelopeError{Code: env.Code, Message: env.Message}
	}
	return env.Data, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	out, _ := stringx.TruncBytes(s, n)
	return out + "...(truncated)"
}
