package evidence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/pkg/httpjson"
	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/ai-service/internal/diag/target"
)

// manage-service REST 路径（internal/transport/http/parity/bpf_telemetry.go 同源）。
const (
	endpointKernelEvents = "api/v1/projects/%d/bpf/kernel-events"
	endpointHistograms   = "api/v1/projects/%d/bpf/histograms"
	endpointKinds        = "api/v1/projects/%d/bpf/kinds"
)

// 响应体上限与缺省参数。
const (
	respLimit          = 8 << 20
	defaultWindow      = 15 * time.Minute
	defaultRecordLimit = 50
	maxRecordLimit     = 500
	// maxPayloadChars payload_json 随行截断宽度（避免撑爆 prompt/工具回包）。
	maxPayloadChars = 512
)

// Client manage-service bpf 遥测查询客户端（轻量，仅依赖 net/http）。
// token 为服务级令牌（DIAG_EVIDENCE_TOKEN）；chat 面工具经 WithToken 按
// 请求转发用户 JWT（对齐 internal/app/tools/manager.go 的转发语义）。
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient 创建客户端。baseURL 为 manage-service 根地址；httpClient 为 nil
// 时使用默认客户端（20s 超时——证据查询是只读聚合，允许比命令执行稍长）。
func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   token,
		http:    httpClient,
	}
}

// WithToken 返回携带请求级令牌的客户端副本（用户 JWT 转发；空 token 沿用原值）。
func (c *Client) WithToken(token string) *Client {
	if strings.TrimSpace(token) == "" {
		return c
	}
	cp := *c
	cp.token = strings.TrimSpace(token)
	return &cp
}

// AgentRef quick-search 解析出的实例引用（IP → agent/project 桥接）。
type AgentRef struct {
	ID        uint64 `json:"id"`
	IP        string `json:"ip"`
	Hostname  string `json:"hostname"`
	ProjectID uint64 `json:"project_id"`
}

// Scope 证据快照的作用域与窗口。
type Scope struct {
	ProjectID  uint64
	AgentID    uint64
	ResourceID string
	Kind       string
	Severity   string
	// Quality 为空 = 全量拉取（含 unsupported/stale/error——降级也是证据）。
	Quality string
	// Window 回看窗口（<=0 取缺省 15m）。
	Window time.Duration
	// Limit 事件条数上限（<=0 取缺省 50，封顶 500）。
	Limit int
}

// envelope manage-service 统一响应信封 {code, message, data}。
type envelope struct {
	Code    *int            `json:"code"`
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
func (c *Client) do(ctx context.Context, method, subPath string) (json.RawMessage, error) {
	resp, err := httpjson.DoRaw(ctx, c.http, httpjson.Request{
		Method: method,
		URL:    c.baseURL + "/" + subPath,
		Header: func(h http.Header) {
			if c.token != "" {
				h.Set("Authorization", "Bearer "+c.token)
			}
		},
	}, respLimit)
	if err != nil {
		return nil, fmt.Errorf("manage 请求失败: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("manage HTTP %d: %s", resp.StatusCode, truncateStr(string(resp.Body), 512))
	}
	var env envelope
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, fmt.Errorf("%s: 解析响应失败: %s", subPath, truncateStr(string(resp.Body), 512))
	}
	if env.Code == nil {
		return nil, errors.New("manage 响应缺少状态码")
	}
	if *env.Code != 0 {
		return nil, &EnvelopeError{Code: *env.Code, Message: env.Message}
	}
	return env.Data, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	out, _ := stringx.TruncBytes(s, n)
	return out + "...(truncated)"
}

// ---- 上游行结构（对齐 manage-service repo/db/model/bpf_telemetry.go 的 JSON 形态）----

// upstreamEvent 是 GET bpf/kernel-events 返回行。注意 labels/payload_json
// 在上游是「JSON 字符串」字段（text 列原文），不是嵌套对象。
type upstreamEvent struct {
	ID          uint64    `json:"id"`
	EventID     string    `json:"event_id"`
	AgentID     uint64    `json:"agent_id"`
	ResourceID  string    `json:"resource_id"`
	Kind        string    `json:"kind"`
	Severity    string    `json:"severity"`
	Value       *float64  `json:"value"`
	Unit        string    `json:"unit"`
	Labels      string    `json:"labels"`
	PayloadJSON string    `json:"payload_json"`
	ArtifactRef string    `json:"artifact_ref"`
	Source      string    `json:"source"`
	Quality     string    `json:"quality"`
	Reason      string    `json:"reason"`
	ObservedAt  time.Time `json:"observed_at"`
	IngestedAt  time.Time `json:"ingested_at"`
}

// upstreamKinds 是 GET bpf/kinds 返回行（窗口内出现过的直方图 kind）。
type upstreamKind struct {
	Kind      string    `json:"kind"`
	Unit      string    `json:"unit"`
	AgentID   uint64    `json:"agent_id"`
	SampleN   int       `json:"sample_count"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// ResolveAgent 只接受可见范围内唯一且与所请求 IP 一致的项目实例。
func (c *Client) ResolveAgent(ctx context.Context, ip string) (*AgentRef, error) {
	hit, err := target.Lookup(ip, func(endpoint string) (json.RawMessage, error) { return c.do(ctx, http.MethodGet, endpoint) })
	if err != nil {
		return nil, err
	}
	return &AgentRef{ID: hit.ID, IP: hit.IP, Hostname: hit.Hostname, ProjectID: hit.ProjectID}, nil
}

// FetchKernelEvents 拉取窗口内内核事件并归一化为契约记录
// （去重 + ev_### 编号在此完成）。projectID 必填；agentID/resource_id/kind/
// severity/quality 可选过滤（quality 建议留空——降级记录也是证据）。
func (c *Client) FetchKernelEvents(ctx context.Context, sc Scope, from, to time.Time,
) ([]*Record, error) {
	if sc.ProjectID == 0 {
		return nil, errors.New("evidence: project_id 为空（证据按项目隔离）")
	}
	q := url.Values{}
	if sc.AgentID > 0 {
		q.Set("agent_id", strconv.FormatUint(sc.AgentID, 10))
	}
	if sc.ResourceID != "" {
		q.Set("resource_id", sc.ResourceID)
	}
	if sc.Kind != "" {
		q.Set("kind", sc.Kind)
	}
	if sc.Severity != "" {
		q.Set("severity", sc.Severity)
	}
	if sc.Quality != "" {
		q.Set("quality", sc.Quality)
	}
	q.Set("from", strconv.FormatInt(from.Unix(), 10))
	q.Set("to", strconv.FormatInt(to.Unix(), 10))
	limit := sc.Limit
	if limit <= 0 {
		limit = defaultRecordLimit
	}
	if limit > maxRecordLimit {
		limit = maxRecordLimit
	}
	q.Set("limit", strconv.Itoa(limit))

	data, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf(endpointKernelEvents, sc.ProjectID)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		List []upstreamEvent `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("kernel-events: 解析响应失败: %w", err)
	}
	if wrapped.List == nil {
		return nil, errors.New("kernel-events: 缺少事件列表")
	}
	if sc.AgentID != 0 {
		for _, event := range wrapped.List {
			if event.AgentID != sc.AgentID {
				return nil, errors.New("kernel-events: 事件来源与目标实例不一致")
			}
		}
	}
	return NormalizeEvents(wrapped.List, windowLabel(from, to)), nil
}

// FetchHistograms 拉取窗口内按 kind 归并的直方图分位数 / 桶分布
// （manage-service 侧已完成 P50/P95/P99 计算与跨批次桶归并）。
func (c *Client) FetchHistograms(ctx context.Context, sc Scope, from, to time.Time,
) ([]*Distribution, error) {
	if sc.ProjectID == 0 {
		return nil, errors.New("evidence: project_id 为空（证据按项目隔离）")
	}
	q := url.Values{}
	if sc.AgentID > 0 {
		q.Set("agent_id", strconv.FormatUint(sc.AgentID, 10))
	}
	if sc.ResourceID != "" {
		q.Set("resource_id", sc.ResourceID)
	}
	if sc.Kind != "" {
		q.Set("kind", sc.Kind)
	}
	q.Set("from", strconv.FormatInt(from.Unix(), 10))
	q.Set("to", strconv.FormatInt(to.Unix(), 10))
	limit := sc.Limit
	if limit <= 0 {
		limit = defaultRecordLimit
	}
	if limit > maxRecordLimit {
		limit = maxRecordLimit
	}
	q.Set("limit", strconv.Itoa(limit))

	data, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf(endpointHistograms, sc.ProjectID)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		List []*Distribution `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("histograms: 解析响应失败: %w", err)
	}
	return wrapped.List, nil
}

// FetchKinds 拉取窗口内出现过的直方图 kind 清单（节点 bpf 观测面能力/活跃度的窗口视图）。
func (c *Client) FetchKinds(ctx context.Context, projectID uint64, from, to time.Time,
) ([]KindInfo, error) {
	if projectID == 0 {
		return nil, errors.New("evidence: project_id 为空")
	}
	q := url.Values{}
	q.Set("from", strconv.FormatInt(from.Unix(), 10))
	q.Set("to", strconv.FormatInt(to.Unix(), 10))
	data, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf(endpointKinds, projectID)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var wrapped struct {
		List []upstreamKind `json:"list"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return nil, fmt.Errorf("kinds: 解析响应失败: %w", err)
	}
	out := make([]KindInfo, 0, len(wrapped.List))
	for _, row := range wrapped.List {
		out = append(out, KindInfo{
			Kind: row.Kind, Unit: row.Unit, AgentID: row.AgentID,
			SampleN:   row.SampleN,
			FirstSeen: rfc3339UTC(row.FirstSeen),
			LastSeen:  rfc3339UTC(row.LastSeen),
		})
	}
	return out, nil
}

// Snapshot 按作用域拉取完整证据快照：内核事件 + 直方图分布。
// 单路失败不致命——记入 Warnings（绝不静默丢数据）；两路全空时才返回错误。
func (c *Client) Snapshot(ctx context.Context, sc Scope) (*Snapshot, error) {
	if sc.ProjectID == 0 {
		return nil, errors.New("evidence: project_id 为空（证据按项目隔离）")
	}
	window := sc.Window
	if window <= 0 {
		window = defaultWindow
	}
	to := time.Now().UTC()
	from := to.Add(-window)

	snap := &Snapshot{
		ProjectID: sc.ProjectID, AgentID: sc.AgentID, ResourceID: sc.ResourceID,
		From: rfc3339UTC(from), To: rfc3339UTC(to),
		Records: []*Record{},
	}
	var eventErr, histErr error
	snap.Records, eventErr = c.FetchKernelEvents(ctx, sc, from, to)
	if eventErr != nil {
		snap.Warnings = append(snap.Warnings,
			"内核事件查询失败（本路无证据，不代表无事件）："+eventErr.Error())
	}
	// 契约校验接入生产路径（#8）：归一化记录逐条过硬规则，违规写入
	// Warnings（不静默、不丢弃——渲染进 prompt / 工具回包让下游可见）。
	for _, v := range snap.ValidateRecords() {
		snap.Warnings = append(snap.Warnings, "证据契约校验失败（"+v+"）")
	}
	snap.Distributions, histErr = c.FetchHistograms(ctx, sc, from, to)
	if histErr != nil {
		snap.Warnings = append(snap.Warnings,
			"延迟分布查询失败（本路无证据，不代表无数据）："+histErr.Error())
	}
	if eventErr != nil && histErr != nil {
		return snap, errors.New("evidence: 事件与分布两路查询均失败：" + eventErr.Error())
	}
	return snap, nil
}

// SnapshotForIP 按 IP 拉取证据快照：先 quick-search 解析 agent/project，
// 再按解析出的作用域走 Snapshot。窗口/上限语义同 Snapshot。
func (c *Client) SnapshotForIP(ctx context.Context, ip string, sc Scope) (*Snapshot, error) {
	agent, err := c.ResolveAgent(ctx, ip)
	if err != nil {
		return nil, err
	}
	if (sc.AgentID != 0 && sc.AgentID != agent.ID) || (sc.ProjectID != 0 && sc.ProjectID != agent.ProjectID) {
		return nil, errors.New("evidence: 实例或项目与目标 IP 不符")
	}
	sc.AgentID, sc.ProjectID = agent.ID, agent.ProjectID
	return c.Snapshot(ctx, sc)
}

// NormalizeEvents 上游事件行 → 契约记录：
//   - 去重（event_id 指纹，首个胜出）后按序分配 ev_###；
//   - quality 显式化：valid 保留 value 并清空 reason；stale/unsupported/error
//     丢弃 value、保留（或补齐说明性）reason——失败/过期/不支持绝不伪装成 0；
//   - resource_id 缺失时回退 agent:<id>（硬规则 2：证据必须绑定资源）；
//   - observed_at 归一化为 RFC3339 UTC 秒精度；不可解析时降级 error 并说明。
func NormalizeEvents(rows []upstreamEvent, window string) []*Record {
	deduped := DedupByEventIDRaw(rows)
	out := make([]*Record, 0, len(deduped))
	for _, row := range deduped {
		out = append(out, normalizeEvent(row, window))
	}
	// 编号分配走契约单源函数（#8：AssignEvidenceIDs 上线到生产路径）。
	AssignEvidenceIDs(out)
	return out
}

// DedupByEventIDRaw 按 event_id 指纹去重（保持原顺序，首个胜出）。
func DedupByEventIDRaw(rows []upstreamEvent) []upstreamEvent {
	seen := make(map[string]bool, len(rows))
	out := make([]upstreamEvent, 0, len(rows))
	for _, row := range rows {
		if row.EventID != "" {
			if seen[row.EventID] {
				continue
			}
			seen[row.EventID] = true
		}
		out = append(out, row)
	}
	return out
}

// normalizeEvent 单行归一化（evidence_id 由 NormalizeEvents 统一按序分配）。
func normalizeEvent(row upstreamEvent, window string) *Record {
	rec := &Record{
		EventID:     row.EventID,
		AgentID:     row.AgentID,
		ResourceID:  strings.TrimSpace(row.ResourceID),
		Source:      row.Source,
		Kind:        row.Kind,
		Severity:    row.Severity,
		ObservedAt:  rfc3339UTC(row.ObservedAt),
		Unit:        row.Unit,
		Window:      window,
		ArtifactRef: row.ArtifactRef,
	}
	if rec.ResourceID == "" && row.AgentID > 0 {
		rec.ResourceID = fmt.Sprintf("agent:%d", row.AgentID)
	}
	rec.Labels = parseLabelsJSON(row.Labels)
	rec.Payload = truncateStr(strings.TrimSpace(row.PayloadJSON), maxPayloadChars)

	// 质量归一化（硬规则 1）。
	quality := strings.ToLower(strings.TrimSpace(row.Quality))
	if !IsValidQuality(quality) {
		quality = QualityError
		row.Reason = fmt.Sprintf("上游 quality 非法（%q），按 error 处理", row.Quality)
	}
	// An omitted/null JSON number is not a measured zero. Keep the row
	// visible for review but do not let it support an attribution.
	if quality == QualityValid && row.Value == nil {
		quality = QualityError
		row.Reason = "上游未提供观测值"
	}
	rec.Quality = quality
	if quality == QualityValid {
		rec.Value = *row.Value
	} else {
		rec.Reason = strings.TrimSpace(row.Reason)
		if rec.Reason == "" {
			rec.Reason = "上游未说明原因（quality=" + quality + "）"
		}
	}
	// 时间硬规则 3：observed_at 必须可判。
	if row.ObservedAt.IsZero() {
		if !row.IngestedAt.IsZero() {
			rec.ObservedAt = rfc3339UTC(row.IngestedAt)
			if quality == QualityValid {
				rec.Quality = QualityError
				rec.Value = nil
			}
			rec.Reason = joinReason(rec.Reason,
				"观测时间缺失，时间字段以服务端入库时间代替")
		}
	}
	return rec
}

// joinReason 拼接原因说明（分号连接，去空段）。
func joinReason(a, b string) string {
	a = strings.TrimSpace(a)
	if a == "" {
		return b
	}
	return a + "；" + b
}

// parseLabelsJSON 上游 labels 为 JSON 字符串字段：解析为对象；解析失败
// 或非对象时返回 nil（原文已可从 payload 兜底，不阻塞证据主链路）。
func parseLabelsJSON(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return nil
	}
	return m
}

// rfc3339UTC → RFC3339 UTC 秒精度（契约硬规则 3）；零值返回空串。
func rfc3339UTC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

func windowLabel(from, to time.Time) string {
	d := to.Sub(from)
	if d <= 0 {
		return "instant"
	}
	return d.Truncate(time.Second).String()
}
