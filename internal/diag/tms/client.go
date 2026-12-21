package tms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/ai-service/internal/diag/executor"
)

// 旧系统 HTTP 接口路径常量。
const (
	endpointUpload  = "api/v1/artifacts/upload"
	endpointPublish = "api/v1/ops_tasks/publish"
	endpointQuery   = "api/v1/ops_tasks/query"
	endpointDetail  = "api/v1/ops_tasks/detail"

	// HeaderXUserName 用于向 旧系统 传递调用方身份（审计 creator）。
	// 统一为 X-User-Name（issue 要求），不再使用参考客户端的 X-旧系统。
	HeaderXUserName = "X-User-Name"
)

// Client TMS HTTP 客户端（轻量，仅依赖 net/http，不引入外部库）。
type Client struct {
	baseURL string
	userID  string
	http    *http.Client
}

// NewClient 创建 TMS 客户端。baseURL 为 旧系统 tms/api 根地址；userID 用于 X-User-Name。
// httpClient 为 nil 时使用默认客户端（30s 超时）。
func NewClient(baseURL, userID string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		userID:  userID,
		http:    httpClient,
	}
}

// UploadArtifact 上传制品（通用 run.sh），返回制品 md5。
func (c *Client) UploadArtifact(ctx context.Context, content []byte, filename string) (string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	fw, err := writer.CreateFormFile("file", path.Base(filename))
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(content); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(endpointUpload), &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c.attachIdentity(req)

	respBody, err := c.do(req)
	if err != nil {
		return "", err
	}
	var env envelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		return "", fmt.Errorf("upload: 解析响应失败: %s", executor.Redact(truncate(string(respBody), 512)))
	}
	if !env.isSuccess() {
		return "", fmt.Errorf("upload 失败: code=%s msg=%s", string(env.Code), executor.Redact(env.Message))
	}
	var data uploadResultData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return "", fmt.Errorf("upload: 解析 data 失败: %w", err)
	}
	if data.MD5 == "" {
		return "", errors.New("upload: 响应缺少 md5")
	}
	return data.MD5, nil
}

// Publish 下发任务，返回 task_id_int64 与接受的目标机器数。
func (c *Client) Publish(ctx context.Context, artifactMD5, argsB64 string, timeoutSeconds int, ips []string) (uint64, int32, error) {
	if artifactMD5 == "" {
		return 0, 0, errors.New("publish: artifact_md5 为空")
	}
	if len(ips) == 0 {
		return 0, 0, errors.New("publish: targets.ips 为空")
	}
	body := publishBody{
		Action:         "run_artifact",
		ArtifactMD5:    artifactMD5,
		ArgsB64:        argsB64,
		Targets:        targetsBody{Ips: ips},
		TimeoutSeconds: timeoutSeconds,
	}
	raw, err := c.doJSON(ctx, endpointPublish, body)
	if err != nil {
		return 0, 0, err
	}
	var data publishResultData
	if err := json.Unmarshal(raw, &data); err != nil {
		return 0, 0, fmt.Errorf("publish: 解析响应失败: %w", err)
	}
	if data.TaskIDInt64 == 0 {
		return 0, 0, errors.New("publish: 响应缺少 task_id_int64")
	}
	return data.TaskIDInt64, data.AcceptedTargetCount, nil
}

// Query 查询任务进度聚合。
func (c *Client) Query(ctx context.Context, taskIDInt64 uint64) (taskAggregate, error) {
	raw, err := c.doJSON(ctx, endpointQuery, queryBody{TaskIDInt64: taskIDInt64})
	if err != nil {
		return taskAggregate{}, err
	}
	var data queryResultData
	if err := json.Unmarshal(raw, &data); err != nil {
		return taskAggregate{}, fmt.Errorf("query: 解析响应失败: %w", err)
	}
	return data.Task, nil
}

// Detail 查询逐机明细，分页聚合全部目标。
func (c *Client) Detail(ctx context.Context, taskIDInt64 uint64) ([]detailTarget, int64, error) {
	const pageSize = 100
	page := 1
	var all []detailTarget
	var total int64
	for {
		raw, err := c.doJSON(ctx, endpointDetail, detailBody{TaskIDInt64: taskIDInt64, Page: page, PageSize: pageSize})
		if err != nil {
			return nil, 0, err
		}
		var data detailResultData
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, 0, fmt.Errorf("detail: 解析响应失败: %w", err)
		}
		total = data.Total
		all = append(all, data.Targets...)
		if int64(len(all)) >= total || len(data.Targets) == 0 || page > 200 {
			break
		}
		page++
	}
	return all, total, nil
}

// doJSON 发送 JSON 请求，返回响应信封中的 data 字段。
func (c *Client) doJSON(ctx context.Context, subPath string, body interface{}) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(subPath), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.attachIdentity(req)

	respBody, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var env envelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		return nil, fmt.Errorf("%s: 解析响应失败: %s", path.Base(subPath), executor.Redact(truncate(string(respBody), 512)))
	}
	if !env.isSuccess() {
		return nil, &EnvelopeError{Code: string(env.Code), Message: env.Message, TraceID: env.TraceID}
	}
	return env.Data, nil
}

// EnvelopeError 业务非 OK 响应（envelope code 非 0/OK）。
type EnvelopeError struct {
	Code    string
	Message string
	TraceID string
}

func (e *EnvelopeError) Error() string {
	return fmt.Sprintf("tms code=%s msg=%s", e.Code, executor.Redact(e.Message))
}

// do 执行 HTTP 请求，返回响应体。非 2xx 视为失败。
func (c *Client) do(req *http.Request) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tms 请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("tms 读取响应失败: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("tms HTTP %d: %s", resp.StatusCode, executor.Redact(truncate(string(body), 512)))
	}
	return body, nil
}

func (c *Client) attachIdentity(req *http.Request) {
	if c.userID != "" {
		req.Header.Set(HeaderXUserName, c.userID)
	}
}

func (c *Client) url(subPath string) string {
	return c.baseURL + "/" + subPath
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	out, _ := stringx.TruncBytes(s, n)
	return out + "...(truncated)"
}
