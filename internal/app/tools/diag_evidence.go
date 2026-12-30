package tools

// diag_evidence.go 内核证据与按需探针工具（ai-service #5）：
//   - collect_kernel_evidence：manage-service bpf 遥测（kernel-events /
//     histograms）→ Evidence Contract 结构化证据（quality 全程显式）；
//   - manage_list_diagnosis_templates / manage_start_kernel_diagnostic /
//     manage_get_kernel_diagnostic / manage_cancel_kernel_diagnostic：
//     远程诊断任务控制面（白名单模板 + 限时探针 + 取消卸载闭环）。
//
// 注册门禁（双开关，缺一不注册）：
//   - cfg.DiagagentBaseURL 已配置（诊断面可用，与现有 diag 工具组同门禁）；
//   - 环境变量 DIAG_EVIDENCE_BASE_URL 指向 manage-service（env 解析放在
//     本文件，不动 internal/conf/config.go；DIAG_EVIDENCE_TOKEN 可选）。
//
// 风险分级（RiskLevel 显式声明见各工具方法，全覆盖矩阵在 risk_matrix_test）：
//   - 查询类只读（证据拉取/模板/详情）RiskLevel=low——零值配置下放行；
//   - manage_start_kernel_diagnostic 是写操作，RiskLevel=high 且自报
//     NeedsConfirm=true → permgate AlwaysAsk（逐次确认，不可被模式/白名单
//     绕过）。用户批准落库后才会执行——确认流是执行链的唯一入口，不存在
//     AI 自动下发无确认探针的路径。执行体内的控制面审批载体按模板风险级
//     分叉（manage-service#48）：medium/low 带 approved=true；high 先
//     GrantApproval 签发一次性凭证（绑定执行参数哈希）再携带 approval_token
//     创建——两步上游调用，拒绝 reason（params_mismatch/consumed/expired/…）
//     作为工具错误如实回给模型。
//   - cancel 是保护性写操作（超时/异常时必须能停探针），RiskLevel=low，
//     不要求逐次确认。
//
// 所有调用都经 Registry 的 guardx/invoke 不可绕过链（结构保证），
// 每次调用恰好产出一条 Record 审计（bootstrap SetRecorder 落库）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// 证据/探针工具的 env 开关。
const (
	// EnvDiagEvidenceBaseURL manage-service 根地址；未设置 = 工具组不注册。
	EnvDiagEvidenceBaseURL = "DIAG_EVIDENCE_BASE_URL"
	// EnvDiagEvidenceToken 可选服务级令牌；未设置时转发用户 JWT（RawJWT）。
	EnvDiagEvidenceToken = "DIAG_EVIDENCE_TOKEN"
)

// RegisterDiagEvidenceTools 组装内核证据/按需探针工具；门禁不满足时跳过。
func RegisterDiagEvidenceTools(r *Registry, cfg *conf.DiagConfig) bool {
	if r == nil || cfg == nil || strings.TrimSpace(cfg.DiagagentBaseURL) == "" {
		return false
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvDiagEvidenceBaseURL)), "/")
	if base == "" {
		return false
	}
	token := strings.TrimSpace(os.Getenv(EnvDiagEvidenceToken))
	ev := evidence.NewClient(base, token, nil)
	pb := probes.NewClient(base, token, nil)

	r.Register(&CollectKernelEvidenceTool{Evidence: ev})
	r.Register(&ListDiagnosisTemplatesTool{Probes: pb})
	r.Register(&StartKernelDiagnosticTool{Probes: pb})
	r.Register(&GetKernelDiagnosticTool{Probes: pb})
	r.Register(&CancelKernelDiagnosticTool{Probes: pb})
	return true
}

// diagnosticTarget validates both selectors before issuing any request. An
// explicit project may fill a missing selection, never override an active one.
func diagnosticTarget(tctx *ToolContext, explicit, agentID, ip string) (agent, project uint64, err error) {
	agentID, ip = strings.TrimSpace(agentID), strings.TrimSpace(ip)
	if (agentID == "") == (ip == "") {
		return 0, 0, fmt.Errorf("agent_id 与 ip 必须且只能指定一个")
	}
	if agentID != "" {
		agent, err = strconv.ParseUint(agentID, 10, 64)
		if err != nil || agent == 0 {
			return 0, 0, fmt.Errorf("agent_id 需为正整数")
		}
	}
	selected := ""
	if tctx != nil {
		selected = tctx.ProjectID
	}
	for _, id := range []string{selected, explicit} {
		if id == "" {
			continue
		}
		n, perr := strconv.ParseUint(strings.TrimSpace(id), 10, 64)
		if perr != nil || n == 0 {
			return 0, 0, fmt.Errorf("project_id 需为正整数")
		}
		if project != 0 && project != n {
			return 0, 0, fmt.Errorf("目标项目与当前项目不一致")
		}
		project = n
	}
	return agent, project, nil
}

// ---------- collect_kernel_evidence ----------

// CollectKernelEvidenceTool 拉取窗口内内核证据（事件 + 延迟分布）。
type CollectKernelEvidenceTool struct{ Evidence *evidence.Client }

func (t *CollectKernelEvidenceTool) Name() string { return "manage_collect_kernel_evidence" }

// RiskLevel 只读证据拉取（bpf 遥测查询，无下发）→ 低危（issue #10 矩阵）。
func (t *CollectKernelEvidenceTool) RiskLevel() RiskLevel { return RiskLow }

func (t *CollectKernelEvidenceTool) Description() string {
	return "查询目标节点时间窗内的内核层证据：调度/IO/网络延迟分布（P50/P95/P99）、OOM、进程异常退出、TCP 重传/丢包等 eBPF 观测。" +
		"每条证据带 quality 标记：valid=有读数；stale/unsupported/error=没有证据（不得当成「正常」），并附 reason。"
}

func (t *CollectKernelEvidenceTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{
		"ip":             map[string]any{"type": "string", "description": "目标机 IP（未给 agent_id 时按 IP 解析节点）"},
		"agent_id":       map[string]any{"type": "string", "description": "实例（agent）ID；与 ip 二选一"},
		"project_id":     map[string]any{"type": "string", "description": "项目 ID；默认使用控制台当前项目，指定时须与当前项目一致"},
		"resource_id":    map[string]any{"type": "string", "description": "可选：按稳定资源标识过滤"},
		"kind":           map[string]any{"type": "string", "description": "可选：按指标种类过滤（如 sched.runqlat / blockio.latency / memory.oom / net.tcp_retrans）"},
		"severity":       map[string]any{"type": "string", "description": "可选：按严重级过滤（info/warning/critical）"},
		"quality":        map[string]any{"type": "string", "description": "可选：按质量过滤（valid/stale/unsupported/error）；建议留空——降级记录也是证据"},
		"window_minutes": map[string]any{"type": "integer", "description": "回看窗口分钟数，默认 15"},
		"limit":          map[string]any{"type": "integer", "description": "事件条数上限，默认 50、最大 500"},
	})
}

func (t *CollectKernelEvidenceTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		IP            string `json:"ip"`
		AgentID       string `json:"agent_id"`
		ProjectID     string `json:"project_id"`
		ResourceID    string `json:"resource_id"`
		Kind          string `json:"kind"`
		Severity      string `json:"severity"`
		Quality       string `json:"quality"`
		WindowMinutes int    `json:"window_minutes"`
		Limit         int    `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	agentID, projectID, err := diagnosticTarget(tctx, in.ProjectID, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	client := t.Evidence.WithToken(jwtOf(tctx))
	scope := evidence.Scope{
		AgentID: agentID, ProjectID: projectID,
		ResourceID: strings.TrimSpace(in.ResourceID),
		Kind:       strings.TrimSpace(in.Kind),
		Severity:   strings.TrimSpace(in.Severity),
		Quality:    strings.TrimSpace(in.Quality),
		Window:     timeMinutes(in.WindowMinutes),
		Limit:      in.Limit,
	}
	var snap *evidence.Snapshot
	if agentID > 0 {
		snap, err = client.Snapshot(ctx, scope)
	} else {
		snap, err = client.SnapshotForIP(ctx, in.IP, scope)
	}
	if err != nil && snap == nil {
		return nil, err
	}
	return evidenceResult(snap, err), nil
}

func timeMinutes(m int) time.Duration {
	if m <= 0 {
		return 0 // 0 = evidence 包缺省窗口（15m）
	}
	return time.Duration(m) * time.Minute
}

// ---------- manage_list_diagnosis_templates ----------

// ListDiagnosisTemplatesTool 白名单模板目录。
type ListDiagnosisTemplatesTool struct{ Probes *probes.Client }

func (t *ListDiagnosisTemplatesTool) Name() string { return "manage_list_diagnosis_templates" }

// RiskLevel 只读模板目录 → 低危（issue #10 矩阵）。
func (t *ListDiagnosisTemplatesTool) RiskLevel() RiskLevel { return RiskLow }

func (t *ListDiagnosisTemplatesTool) Description() string {
	return "列出管控面远程诊断模板白名单（cpu_profile/sched_offcpu/blockio_slow/net_path）：风险级别、所需节点能力、时长约束与产物说明。发起按需诊断前先查此目录。"
}

func (t *ListDiagnosisTemplatesTool) Parameters() json.RawMessage {
	return SchemaObject(nil, map[string]any{})
}

func (t *ListDiagnosisTemplatesTool) Execute(ctx context.Context, _ json.RawMessage, tctx *ToolContext) (any, error) {
	list, err := t.Probes.WithToken(jwtOf(tctx)).ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"list": list,
		"note": fmt.Sprintf("探针限时运行：时长缺省 %ds、客户端上限 %ds；发起需要用户确认（确认卡片批准后才会下发控制面）。",
			probes.DefaultDurationSec, probes.MaxDurationSec),
	}, nil
}

// ---------- manage_start_kernel_diagnostic ----------

// StartKernelDiagnosticTool 发起一次限时内核探针（写操作，NeedsConfirm）。
type StartKernelDiagnosticTool struct{ Probes *probes.Client }

func (t *StartKernelDiagnosticTool) Name() string { return "manage_start_kernel_diagnostic" }

// RiskLevel 探针下发（写操作，节点加载 eBPF 探针）→ 高危（issue #10 矩阵；
// 另自报 NeedsConfirm 恒问，两道闸互不替代）。
func (t *StartKernelDiagnosticTool) RiskLevel() RiskLevel { return RiskHigh }

func (t *StartKernelDiagnosticTool) Description() string {
	return "对目标节点发起限时内核诊断探针（写操作，需用户确认）：cpu_profile（On-CPU 火焰图）/ sched_offcpu（Off-CPU 阻塞栈）/ blockio_slow（慢 IO）/ net_path（网络路径，高危）。" +
		"探针限时运行（缺省 60s，上限 600s），到点自动卸载；火焰图等制品经 artifact 通道返回引用。"
}

func (t *StartKernelDiagnosticTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"template"}, map[string]any{
		"template": map[string]any{
			"type":        "string",
			"enum":        probes.WhitelistNames(),
			"description": "诊断模板（白名单）：" + strings.Join(probes.WhitelistNames(), "/"),
		},
		"ip":           map[string]any{"type": "string", "description": "目标机 IP（未给 agent_id 时按 IP 解析节点）"},
		"agent_id":     map[string]any{"type": "string", "description": "实例（agent）ID；与 ip 二选一"},
		"project_id":   map[string]any{"type": "string", "description": "项目 ID；默认使用控制台当前项目，指定时须与当前项目一致"},
		"duration_sec": map[string]any{"type": "integer", "description": "采样时长秒数，缺省 60，上限 600（探针必须限时）"},
		"params":       map[string]any{"type": "object", "description": "可选目标过滤：pid/cgroup/container/iface/sample_rate_hz 等（JSON 对象）"},
	})
}

// NeedsConfirm 恒为真：发起探针必须经用户确认（permgate AlwaysAsk，
// 确认落库后执行链才会跑到这里——控制面 approved=true 的唯一来源）。
func (t *StartKernelDiagnosticTool) NeedsConfirm(json.RawMessage) bool { return true }

func (t *StartKernelDiagnosticTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		Template    string          `json:"template"`
		IP          string          `json:"ip"`
		AgentID     string          `json:"agent_id"`
		ProjectID   string          `json:"project_id"`
		DurationSec int             `json:"duration_sec"`
		Params      json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	client := t.Probes.WithToken(jwtOf(tctx))
	agentID, projectID, err := diagnosticTarget(tctx, in.ProjectID, in.AgentID, in.IP)
	if err != nil {
		return nil, err
	}
	if projectID == 0 {
		return nil, fmt.Errorf("发起探针需要指定项目")
	}
	if agentID == 0 {
		var resolvedProject uint64
		agentID, resolvedProject, err = client.ResolveAgent(ctx, in.IP)
		if err != nil {
			return nil, err
		}
		if projectID != resolvedProject {
			return nil, fmt.Errorf("目标实例不属于指定项目")
		}
	}
	if len(in.Params) == 0 || string(in.Params) == "null" {
		in.Params = nil
	}
	// approved=true / 凭证的共同依据：本工具 NeedsConfirm=true，用户在控制台
	// 批准且确认记录持久化成功后，执行链才会到达这里（验收第 2 条的落点）。
	create := probes.CreateInput{
		ProjectID:   projectID,
		AgentID:     agentID,
		Template:    in.Template,
		DurationSec: in.DurationSec,
		Params:      in.Params,
		Approved:    true,
	}
	// 归一时长缺省/params 空对象：grant 与 create 必须发出同一组参数
	//（凭证绑定 params 哈希，换参数在消费处被拒）。
	if err := probes.ValidateTarget(&create); err != nil {
		return nil, err
	}
	if probes.RequiresCredential(create.Template) {
		// 高危两步流（manage-service#48）：先签发绑定执行参数哈希的一次性
		// 凭证，再携带 approval_token 创建。签发/消费的拒绝（超管/角色/
		// params_mismatch/consumed/expired/…）都以工具错误如实回给模型。
		grant, gerr := client.GrantApproval(ctx, create)
		if gerr != nil {
			return nil, fmt.Errorf("签发高危诊断审批凭证失败: %w", gerr)
		}
		create.ApprovalToken = grant.Token
	}
	task, err := client.CreateTask(ctx, create)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"task": task,
		"note": "探针限时运行，到点自动卸载；用 manage_get_kernel_diagnostic 轮询状态与证据，" +
			"manage_cancel_kernel_diagnostic 取消（取消后节点卸载探针并回传确认）。" +
			"火焰图制品经 artifact 下载路径获取，注意 TTL 窗口。",
	}, nil
}

// ---------- manage_get_kernel_diagnostic ----------

// GetKernelDiagnosticTool 查询诊断任务状态/证据/制品。
type GetKernelDiagnosticTool struct{ Probes *probes.Client }

func (t *GetKernelDiagnosticTool) Name() string { return "manage_get_kernel_diagnostic" }

// RiskLevel 只读任务查询 → 低危（issue #10 矩阵）。
func (t *GetKernelDiagnosticTool) RiskLevel() RiskLevel { return RiskLow }

func (t *GetKernelDiagnosticTool) Description() string {
	return "按 ID 查询远程诊断任务：实时状态、内联结构化证据（quality 标注）、火焰图等制品引用（下载路径 + TTL）与探针卸载确认。"
}

func (t *GetKernelDiagnosticTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"task_id"}, map[string]any{
		"task_id": map[string]any{"type": "integer", "description": "诊断任务 ID"},
	})
}

func (t *GetKernelDiagnosticTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		TaskID uint64 `json:"task_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.TaskID == 0 {
		return nil, fmt.Errorf("task_id 必填（正整数）")
	}
	task, err := t.Probes.WithToken(jwtOf(tctx)).GetTask(ctx, in.TaskID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"task": task, "hint": taskHint(task)}, nil
}

// ---------- manage_cancel_kernel_diagnostic ----------

// CancelKernelDiagnosticTool 取消诊断任务（保护性写操作，触发探针卸载闭环）。
type CancelKernelDiagnosticTool struct{ Probes *probes.Client }

func (t *CancelKernelDiagnosticTool) Name() string { return "manage_cancel_kernel_diagnostic" }

// RiskLevel 保护性写操作（停探针/触发卸载，副作用方向是收敛而非变更）→
// 低危——沿用本文件头「cancel 不要求逐次确认」的既有分级约定（issue #10 矩阵）。
func (t *CancelKernelDiagnosticTool) RiskLevel() RiskLevel { return RiskLow }

func (t *CancelKernelDiagnosticTool) Description() string {
	return "取消一次远程诊断任务（保护性操作）：控制面下发取消后，节点在下一次拉取时停止采样并卸载探针，probe_unload 回传后 unload_confirmed 落定。诊断超时或用户要求中止时调用。"
}

func (t *CancelKernelDiagnosticTool) Parameters() json.RawMessage {
	return SchemaObject([]string{"task_id"}, map[string]any{
		"task_id": map[string]any{"type": "integer", "description": "诊断任务 ID"},
	})
}

func (t *CancelKernelDiagnosticTool) Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error) {
	var in struct {
		TaskID uint64 `json:"task_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.TaskID == 0 {
		return nil, fmt.Errorf("task_id 必填（正整数）")
	}
	task, err := t.Probes.WithToken(jwtOf(tctx)).CancelTask(ctx, in.TaskID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"task": task,
		"hint": "canceled 只表示「不再等待证据」；探针卸载以 unload_confirmed=true 为准，" +
			"可稍后用 manage_get_kernel_diagnostic 复查卸载确认。",
	}, nil
}

// ---------- 小工具函数 ----------

// jwtOf 请求级用户令牌（ManagerClient 同语义：未配静态令牌时转发 RawJWT）。
func jwtOf(tctx *ToolContext) string {
	if tctx == nil {
		return ""
	}
	return tctx.RawJWT
}

// evidenceResult 组装证据查询的工具回包：契约记录 + 聚合视图 + 质量图例。
// 拉取部分失败时 snap.Warnings 携带降级说明（err 已并入），不整体报错——
// 「某一路没证据」本身也是必须呈现的信息。
func evidenceResult(snap *evidence.Snapshot, partialErr error) map[string]any {
	out := map[string]any{
		"window":          map[string]string{"from": snap.From, "to": snap.To},
		"scope":           map[string]any{"project_id": snap.ProjectID, "agent_id": snap.AgentID, "resource_id": snap.ResourceID},
		"quality_summary": snap.QualityCounts(),
		"resources":       snap.AggregateByResource(),
		"records":         snap.Records,
		"distributions":   snap.Distributions,
		"kinds":           snap.Kinds,
		"warnings":        snap.Warnings,
		"quality_legend":  "valid=有读数；stale/unsupported/error=没有证据（不得当成「正常」），必须向用户说明并给替代排查建议",
	}
	if partialErr != nil {
		out["error"] = partialErr.Error()
	}
	return out
}

// taskHint 按任务状态给下一步建议（含 unknown 对账与制品 TTL 提示）。
func taskHint(task *probes.TaskView) string {
	switch task.Status {
	case "pending", "leased", "running":
		return "任务仍在执行（限时 " + strconv.Itoa(task.DurationSec) + "s）；稍后再次查询，" +
			"必要时用 manage_cancel_kernel_diagnostic 中止。"
	case "unknown":
		return "结果未知（租约超时/回执缺失）：用 manage_get_kernel_diagnostic 无法收敛时，" +
			"可对任务做对账复查；探针卸载以 unload_confirmed 为准。"
	case "succeeded":
		if task.Artifact != nil {
			return "已完成；制品下载路径 " + task.Artifact.DownloadPath +
				"（TTL " + strconv.Itoa(task.Artifact.TTLHours) + "h，过期不可下载）。"
		}
		return "已完成；结论请引用任务返回的内联证据。"
	case "failed":
		return "失败：" + task.Message + "；可先 collect_kernel_evidence 看被动观测，再决定是否换模板重试。"
	case "canceled":
		return "已取消；探针卸载以 unload_confirmed 为准。"
	default:
		return ""
	}
}
