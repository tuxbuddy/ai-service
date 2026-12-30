package diagagent

// evidence.go 诊断编排的「证据阶段」（ai-service #5）：
// 会话开始前从 manage-service bpf 遥测拉取目标窗口的内核证据
//（调度/IO/网络延迟分布、OOM、TCP 重传/丢包等），归一化为 Evidence
// Contract（internal/diag/evidence）后注入 prompt 上下文，供最终诊断
// 汇总引用。只做注入，不改多轮循环本体（#5 的最小编排改动）。
//
// 三条防误判硬规则写进 system prompt（与证据块自带图例双重强调）：
//   1. quality=stale/unsupported/error 表示「没有证据」，不得推断为
//      「该项正常」，不得编造读数；
//   2. 诊断结论必须引用具体 evidence_id / artifact_ref，区分「观测事实」
//      与「推断假设」；
//   3. 按需探针是限时写操作，须由用户经控制台确认后发起。

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// EvidenceConfig diagagent 证据阶段配置（yaml evidence 段 + env 覆盖）。
type EvidenceConfig struct {
	// BaseURL manage-service 根地址；空 = 关闭证据阶段（不拉取不注入）。
	BaseURL string `yaml:"base_url"`
	// Token 服务级令牌；空 = 匿名调用（仅本地联调可用）。
	Token string `yaml:"token"`
	// WindowMin 证据回看窗口分钟数；缺省 15。
	WindowMin int `yaml:"window_min"`
	// MaxRecords 事件条数上限；缺省 50、封顶 500。
	MaxRecords int `yaml:"max_records"`
	// MaxChars 注入 prompt 的证据块字符上限；缺省 4000。
	MaxChars int `yaml:"max_chars"`
}

// EvidencePhase 证据阶段：拉取 + 渲染注入块。
type EvidencePhase struct {
	Client     *evidence.Client
	Window     time.Duration
	MaxRecords int
	MaxChars   int
}

// NewEvidencePhase 构造证据阶段。baseURL 为空返回 nil（阶段关闭）。
func NewEvidencePhase(cfg EvidenceConfig, httpClient *http.Client) *EvidencePhase {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil
	}
	window := time.Duration(cfg.WindowMin) * time.Minute
	if window <= 0 {
		window = 15 * time.Minute
	}
	maxRecords := cfg.MaxRecords
	if maxRecords <= 0 {
		maxRecords = 50
	}
	if maxRecords > 500 {
		maxRecords = 500
	}
	maxChars := cfg.MaxChars
	if maxChars <= 0 {
		maxChars = 4000
	}
	return &EvidencePhase{
		Client:     evidence.NewClient(base, strings.TrimSpace(cfg.Token), httpClient),
		Window:     window,
		MaxRecords: maxRecords,
		MaxChars:   maxChars,
	}
}

// fetchBlock 拉取快照并渲染注入块（返回完整展示的记录，供归档与引用校验）。
// 无完整记录时没有可引用的编号。块为空表示证据阶段关闭。
//
// 失败语义与 ContextBlock 一致：任何一路拉取失败都不拖垮诊断会话，也不允许
// 静默消失——返回带「证据不可用」说明的块（模型据此明确告知用户「该窗口
// 无内核证据」，而不是当作「无异常」）。快照内 single-路失败由
// Snapshot.Warnings 承载。
func (p *EvidencePhase) fetchBlock(ctx context.Context, ip string) ([]*evidence.Record, string, evidence.CitationSource) {
	if p == nil || p.Client == nil {
		return nil, "", evidence.CitationSource{}
	}
	snap, err := p.Client.SnapshotForIP(ctx, ip, evidence.Scope{
		Window: p.Window,
		Limit:  p.MaxRecords,
	})
	if snap == nil {
		// 解析目标都失败（quick-search 不可达/无此 IP）：证据阶段整体不可用。
		return nil, fmt.Sprintf(
			"【内核证据】本窗口内核证据不可用：%v。这不是「无异常」——请在报告中说明内核证据暂不可得，结论只基于主机侧检查项。",
			err), evidence.CitationSource{}
	}
	if err != nil {
		// 事件与分布两路均失败：快照为空壳，附加整体说明。
		snap.Warnings = append(snap.Warnings, "证据拉取整体失败："+err.Error())
	}
	text, records := snap.RenderPromptWithRecords(p.MaxChars)
	return records, text, evidence.CitationSource{ProjectID: snap.ProjectID, AgentID: snap.AgentID}
}

// ContextBlock 拉取目标 IP 最近窗口的内核证据并渲染为注入块（仅字符串面；
// 需要完整展示记录的调用方走 fetchBlock）。
func (p *EvidencePhase) ContextBlock(ctx context.Context, ip string) string {
	_, block, _ := p.fetchBlock(ctx, ip)
	return block
}

// evidenceIDList 只登记当前会话实际展示的编号。
func evidenceIDList(records []*evidence.Record) []string {
	if records == nil {
		return nil
	}
	out := make([]string, 0, len(records))
	for _, r := range records {
		if id := strings.TrimSpace(r.EvidenceID); id != "" {
			out = append(out, id)
		}
	}
	return out
}
