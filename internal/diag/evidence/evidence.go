// Package evidence 实现「内核证据层」（ai-service #5）：
// 从 manage-service 的 bpf 遥测查询面（GET /api/v1/projects/:id/bpf/{kernel-events,histograms,kinds}）
// 拉取内核层观测，归一化为 tuxbuddy/system-monitor 的 Evidence Contract
// （crates/monitor-core/src/evidence.rs，只读参考）：
//
//	evidence_id / resource_id / source / kind / observed_at /
//	value / unit / window / quality / reason / artifact_ref
//
// 三条硬规则（与本仓「不伪造能力」不变量一致）：
//  1. 质量必须显式：quality=valid 必须带 value；stale/unsupported/error
//     必须带 reason。采集失败、能力不支持、采样过期不允许伪装成 0 或
//     「看起来正常」的读数。
//  2. 资源必须绑定：resource_id 必填，多主机证据按资源归因。
//  3. 时间必须可判：observed_at 为 RFC3339 UTC（秒精度）。
//
// 归一化与去重是纯逻辑（无 IO），便于单测与跨层复用（diagagent 注入与
// chat 工具共用本包）。
package evidence

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"
)

// 质量分级（Evidence Contract）：有效 / 采样过期 / 能力不支持 / 采集出错。
const (
	QualityValid       = "valid"
	QualityStale       = "stale"
	QualityUnsupported = "unsupported"
	QualityError       = "error"
)

// IsValidQuality 判断 quality 是否为契约四级之一。
func IsValidQuality(q string) bool {
	switch q {
	case QualityValid, QualityStale, QualityUnsupported, QualityError:
		return true
	}
	return false
}

// Record 是一条归一化后的结构化证据（Evidence Contract 视图）。
type Record struct {
	// EvidenceID 会话内证据编号（ev_001 形态），归一化时按序分配。
	EvidenceID string `json:"evidence_id"`
	// EventID 是 manage-service 的事件内容指纹（服务端幂等去重键），
	// 与 evidence_id 分离：前者跨快照稳定，后者会话内有序。
	EventID string `json:"event_id,omitempty"`
	// AgentID 上游节点 ID（快照作用域随行）。
	AgentID uint64 `json:"agent_id,omitempty"`
	// ResourceID 稳定资源标识（Evidence Contract 硬规则 2：必填）。
	ResourceID string `json:"resource_id"`
	// Source 采集来源（如 system-monitor / 节点插件名）。
	Source string `json:"source,omitempty"`
	// Kind 指标种类（如 sched.runqlat / memory.oom / net.tcp_retrans）。
	Kind string `json:"kind"`
	// Severity 事件严重级（info/warning/critical），仅事件类证据携带。
	Severity string `json:"severity,omitempty"`
	// ObservedAt 观测时刻，RFC3339 UTC 秒精度（硬规则 3）。
	ObservedAt string `json:"observed_at"`
	// Value 读数：数值或字符串；仅 quality=valid 时非空（硬规则 1）。
	Value any `json:"value,omitempty"`
	// Unit 单位（nanoseconds/microseconds/count/...）。
	Unit string `json:"unit,omitempty"`
	// Window 统计窗口（如 15m）。
	Window string `json:"window,omitempty"`
	// Quality 质量分级（四级之一）。
	Quality string `json:"quality"`
	// Reason 非 valid 时必填：为什么不是正常值。
	Reason string `json:"reason,omitempty"`
	// ArtifactRef 产物引用（火焰图/profile 等）。
	ArtifactRef string `json:"artifact_ref,omitempty"`
	// Labels 标签（事件维度，如 pid/comm/disk）。
	Labels map[string]any `json:"labels,omitempty"`
	// Payload 上游 payload_json 原文（截断后随行，供深挖）。
	Payload string `json:"payload,omitempty"`
}

// Validate 按契约三条硬规则校验；返回 nil 表示合规。
func (r *Record) Validate() error {
	if strings.TrimSpace(r.EvidenceID) == "" {
		return fmt.Errorf("evidence_id 不能为空")
	}
	if !strings.HasPrefix(r.EvidenceID, "ev_") {
		return fmt.Errorf("evidence_id 需形如 ev_001: %q", r.EvidenceID)
	}
	if strings.TrimSpace(r.ResourceID) == "" {
		return fmt.Errorf("resource_id 不能为空：证据必须绑定到具体资源")
	}
	if strings.TrimSpace(r.Kind) == "" {
		return fmt.Errorf("kind 不能为空")
	}
	if _, err := time.Parse(time.RFC3339, r.ObservedAt); err != nil {
		return fmt.Errorf("observed_at 需为 RFC3339 UTC: %q", r.ObservedAt)
	}
	if !IsValidQuality(r.Quality) {
		return fmt.Errorf("quality 需为 valid/stale/unsupported/error: %q", r.Quality)
	}
	if r.Quality == QualityValid {
		if r.Value == nil {
			return fmt.Errorf("quality=valid 必须带 value：没有读数就不能声称正常")
		}
	} else if strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("quality 非 valid 时必须带 reason: quality=%s", r.Quality)
	}
	return nil
}

// Distribution 是一个 kind 在时间窗内的直方图分位数 / 桶分布汇总
// （对齐 manage-service HistogramDistribution 的 JSON 形态）。
type Distribution struct {
	Kind          string         `json:"kind"`
	Unit          string         `json:"unit"`
	SampleCount   int            `json:"sample_count"`
	TotalCount    uint64         `json:"total_count"`
	Sum           float64        `json:"sum"`
	Min           float64        `json:"min"`
	Max           float64        `json:"max"`
	P50           float64        `json:"p50"`
	P95           float64        `json:"p95"`
	P99           float64        `json:"p99"`
	Buckets       []BucketPoint  `json:"buckets,omitempty"`
	QualityCounts map[string]int `json:"quality_counts,omitempty"`
}

// BucketPoint 归并后的桶分布点（LE 升序，Count 为窗口内累计和）。
type BucketPoint struct {
	LE    float64 `json:"le"`
	Count uint64  `json:"count"`
}

// KindInfo 是窗口内出现过的直方图 kind 清单条目（bpf/kinds 返回行）。
type KindInfo struct {
	Kind      string `json:"kind"`
	Unit      string `json:"unit"`
	AgentID   uint64 `json:"agent_id,omitempty"`
	SampleN   int    `json:"sample_count,omitempty"`
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// Snapshot 一次证据拉取的完整快照：目标作用域 + 事件 + 分布 + 降级说明。
type Snapshot struct {
	ProjectID     uint64          `json:"project_id"`
	AgentID       uint64          `json:"agent_id,omitempty"`
	ResourceID    string          `json:"resource_id,omitempty"`
	From          string          `json:"from"`
	To            string          `json:"to"`
	Records       []*Record       `json:"records"`
	Distributions []*Distribution `json:"distributions,omitempty"`
	Kinds         []string        `json:"kinds,omitempty"`
	// Warnings 降级说明：某路数据拉取失败/超时。不允许静默丢数据——
	// 少了哪一路必须在这里写明（验收：unsupported/stale 永不静默丢弃）。
	Warnings []string `json:"warnings,omitempty"`
}

// DedupByEventID 按 EventID 去重（首个胜出，保持原顺序）。
// manage-service 侧已有唯一索引幂等，这里是防御性二次去重：
// 分页边界 / 多路拉取合并时同一事件可能重复出现。
func DedupByEventID(records []*Record) []*Record {
	seen := make(map[string]bool, len(records))
	out := make([]*Record, 0, len(records))
	for _, r := range records {
		if r.EventID != "" {
			if seen[r.EventID] {
				continue
			}
			seen[r.EventID] = true
		}
		out = append(out, r)
	}
	return out
}

// AssignEvidenceIDs 按序分配会话内证据编号 ev_001..ev_NNN。
func AssignEvidenceIDs(records []*Record) {
	for i, r := range records {
		r.EvidenceID = fmt.Sprintf("ev_%03d", i+1)
	}
}

// ValidateRecords 逐条过 Evidence Contract 硬规则（生产路径校验入口，
// ai-service #8：Validate 不再只活在测试里）。返回违规说明列表
// （形如 "ev_003: resource_id 不能为空…"），空 = 全部合规。
//
// 调用方（Client.Snapshot）把违规写入 Warnings 而不是静默丢弃——
// 违规记录保留原文，但必须让下游（prompt 注入 / 工具回包）看到它不合格。
func (s *Snapshot) ValidateRecords() []string {
	if s == nil || len(s.Records) == 0 {
		return nil
	}
	var out []string
	for _, r := range s.Records {
		if err := r.Validate(); err != nil {
			id := ""
			if r != nil {
				id = r.EvidenceID
			}
			out = append(out, fmt.Sprintf("%s: %v", id, err))
		}
	}
	return out
}

// ResourceSummary 证据按资源聚合后的计数视图（多主机不串味）。
type ResourceSummary struct {
	ResourceID  string   `json:"resource_id"`
	Total       int      `json:"total"`
	Valid       int      `json:"valid"`
	Stale       int      `json:"stale"`
	Unsupported int      `json:"unsupported"`
	Error       int      `json:"error"`
	Kinds       []string `json:"kinds"`
}

// AggregateByResource 按资源聚合快照内事件证据。
func (s *Snapshot) AggregateByResource() []*ResourceSummary {
	order := make([]string, 0, 4)
	byResource := make(map[string]*ResourceSummary, 4)
	for _, r := range s.Records {
		sum, ok := byResource[r.ResourceID]
		if !ok {
			sum = &ResourceSummary{ResourceID: r.ResourceID}
			byResource[r.ResourceID] = sum
			order = append(order, r.ResourceID)
		}
		sum.Total++
		switch r.Quality {
		case QualityValid:
			sum.Valid++
		case QualityStale:
			sum.Stale++
		case QualityUnsupported:
			sum.Unsupported++
		case QualityError:
			sum.Error++
		}
		if !contains(sum.Kinds, r.Kind) {
			sum.Kinds = append(sum.Kinds, r.Kind)
		}
	}
	out := make([]*ResourceSummary, 0, len(order))
	for _, id := range order {
		sum := byResource[id]
		sort.Strings(sum.Kinds)
		out = append(out, sum)
	}
	return out
}

// QualityCounts 统计快照内各质量级的事件条数。
func (s *Snapshot) QualityCounts() map[string]int {
	counts := map[string]int{}
	for _, r := range s.Records {
		counts[r.Quality]++
	}
	return counts
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// qualityLegend 给模型的 quality 语义说明（防误判的核心）。
const qualityLegend = "quality 语义（硬规则）：valid=有正常读数；stale=采样过期（拿到的是旧值）；" +
	"unsupported=节点不具备该项观测能力；error=采集失败。stale/unsupported/error 表示「没有证据」，" +
	"不得推断为「该项正常」，也不得编造读数；结论必须引用具体 evidence_id。"

// RenderPrompt 把快照渲染成可注入 LLM 上下文的结构化证据块
// （quality 全程显式标注；unsupported/stale/error 保留原文与 reason，
// 绝不静默丢弃）。maxChars<=0 时不截断。
func (s *Snapshot) RenderPrompt(maxChars int) string {
	text, _ := s.RenderPromptWithRecords(maxChars)
	return text
}

// RenderPromptWithRecords returns only fully included observations. A label or
// an incomplete last line containing a plausible ID cannot authorize a citation.
// The full snapshot remains available to the caller.
func (s *Snapshot) RenderPromptWithRecords(maxChars int) (string, []*Record) {
	var b strings.Builder
	fmt.Fprintf(&b, "【内核证据（manage-service bpf 遥测，窗口 %s ~ %s）】\n", s.From, s.To)
	fmt.Fprintf(&b, "%s\n", qualityLegend)

	counts := s.QualityCounts()
	if len(counts) > 0 {
		parts := make([]string, 0, len(counts))
		for _, q := range []string{QualityValid, QualityStale, QualityUnsupported, QualityError} {
			if n := counts[q]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", q, n))
			}
		}
		fmt.Fprintf(&b, "事件证据共 %d 条（%s）\n", len(s.Records), strings.Join(parts, ", "))
	} else {
		fmt.Fprintf(&b, "事件证据：窗口内无记录（未观测到事件 ≠ 不存在，仅表示该窗口无上报）\n")
	}

	if len(s.Distributions) > 0 {
		b.WriteString("延迟分布（P50/P95/P99，按 kind）：\n")
		for _, d := range s.Distributions {
			qualityNote := ""
			if stale := d.QualityCounts[QualityStale] + d.QualityCounts[QualityUnsupported] + d.QualityCounts[QualityError]; stale > 0 && d.SampleCount > 0 {
				qualityNote = fmt.Sprintf("（非 valid 样本 %d/%d，分布可能失真）", stale, d.SampleCount)
			}
			fmt.Fprintf(&b, "- %s：P50=%.0f P95=%.0f P99=%.0f %s，样本 %d（total=%d）%s\n",
				d.Kind, d.P50, d.P95, d.P99, d.Unit, d.SampleCount, d.TotalCount, qualityNote)
		}
	}

	for _, w := range s.Warnings {
		fmt.Fprintf(&b, "警告：%s\n", w)
	}

	complete := 0
	lastBoundary := b.Len()
	for _, r := range s.Records {
		fmt.Fprintf(&b, "- [%s] %s %s", r.EvidenceID, r.Kind, r.Quality)
		if r.Severity != "" {
			fmt.Fprintf(&b, "/%s", r.Severity)
		}
		switch {
		case r.Quality == QualityValid:
			fmt.Fprintf(&b, " value=%v", r.Value)
			if r.Unit != "" {
				fmt.Fprintf(&b, "%s", unitSuffix(r.Unit))
			}
		default:
			fmt.Fprintf(&b, " reason=%s", r.Reason)
		}
		fmt.Fprintf(&b, " at=%s", r.ObservedAt)
		if r.ResourceID != "" {
			fmt.Fprintf(&b, " resource=%s", r.ResourceID)
		}
		if len(r.Labels) > 0 {
			fmt.Fprintf(&b, " labels=%s", renderLabels(r.Labels))
		}
		if r.ArtifactRef != "" {
			fmt.Fprintf(&b, " artifact=%s", r.ArtifactRef)
		}
		b.WriteString("\n")
		if maxChars <= 0 || b.Len() <= maxChars {
			complete++
			lastBoundary = b.Len()
		}
	}

	out := b.String()
	if maxChars > 0 {
		origLen := len(out)
		if truncated, cut := stringx.TruncBytes(out, maxChars); cut {
			if lastBoundary <= len(truncated) {
				truncated = out[:lastBoundary]
			}
			out = truncated + fmt.Sprintf("\n...（证据块截断，原始 %d 字节。可通过 manage_collect_kernel_evidence 工具按 kind/severity 过滤拉取完整记录）", origLen)
		}
	}
	return out, s.Records[:complete]
}

// renderLabels 稳定排序渲染标签对（k=v 逗号连接）。
func renderLabels(labels map[string]any) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, labels[k]))
	}
	return strings.Join(parts, ",")
}

// unitSuffix 单位括号后缀（count 不加括号噪声）。
func unitSuffix(unit string) string {
	if unit == "" || unit == "count" || unit == "none" {
		return ""
	}
	return " (" + unit + ")"
}
