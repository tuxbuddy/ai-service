package manage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/executor"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/diag/target"
)

// wrapper 形态常量（与 Config.WrapperFormat 对应；导出供 config 包做归一化）。
const (
	WrapperFormatTarGz = "tar_gz"
	WrapperFormatRaw   = "raw"
)

// Executor 实现 executor.Executor 的 manage-service 后端。
//
// 流程：解析目标 IP → agent_id（quick-search）→ 惰性上传通用 runner 制品 →
// 创建 run_artifact ops 任务 → 轮询任务终态 → 聚合逐机结果。
// 末端投递由 manage-service 的 agent 通道完成（legacy TCP 帧 + mTLS 推送或
// HTTP 模式拉取），本后端不区分通道形态。
type Executor struct {
	client       *Client
	cfg          Config
	timeoutSec   int
	pollInterval time.Duration
	// runTimeout 在调用方 ctx 未携带截止时间时作为兜底超时。
	runTimeout time.Duration

	// artifact 缓存惰性上传结果；仅缓存成功结果，失败可重试。
	artifactMu sync.Mutex
	artifact   *ArtifactRef
}

// NewExecutor 创建 manage Executor。
// runTimeout 用于在 ctx 未携带截止时间时兜底（一般由 task.Service 注入带截止的 ctx）。
func NewExecutor(cfg Config, runTimeout time.Duration) (*Executor, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("manage: base_url 未配置")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("manage: token 未配置（manage-service 签发的 Bearer JWT）")
	}
	format := wrapperFormat(cfg.WrapperFormat)
	if format == "" {
		return nil, fmt.Errorf("manage: 未知 wrapper_format %q", cfg.WrapperFormat)
	}
	return &Executor{
		client:       NewClient(cfg.BaseURL, cfg.Token, nil),
		cfg:          cfg,
		timeoutSec:   cfg.TimeoutSeconds,
		pollInterval: 2 * time.Second,
		runTimeout:   runTimeout,
	}, nil
}

func wrapperFormat(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", WrapperFormatTarGz:
		return WrapperFormatTarGz // 默认：legacy TCP 通道 agent（与上游 ai TMS 语义一致）
	case WrapperFormatRaw:
		return WrapperFormatRaw
	default:
		return ""
	}
}

// unresolved 记录未能解析到 agent 的目标 IP，聚合成失败 MachineResult。
type unresolved struct {
	ip  string
	err error
}

// Execute 实现 executor.Executor。
func (e *Executor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	ips := executor.NormalizeHosts(targets)
	if len(ips) == 0 {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: "manage: 目标 IP 为空"}, nil
	}

	if _, ok := ctx.Deadline(); !ok && e.runTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.runTimeout)
		defer cancel()
	}

	// 1. 解析 IP → agent（单个失败不阻断其余目标）。
	refs := make([]*AgentRef, 0, len(ips))
	var dead []unresolved
	projectID := e.cfg.ProjectID
	hosts := make(map[uint64]string, len(ips))
	for _, ip := range ips {
		ref, err := e.client.ResolveAgentID(ctx, ip)
		if err != nil {
			dead = append(dead, unresolved{ip: ip, err: err})
			continue
		}
		if projectID != 0 && projectID != ref.ProjectID {
			dead = append(dead, unresolved{ip: ip, err: fmt.Errorf("目标实例不属于任务项目")})
			continue
		}
		projectID = ref.ProjectID
		if before, ok := hosts[ref.ID]; ok {
			if !target.SameAddress(before, ref.IP) {
				return &executor.ExecuteResult{Status: model.StatusDispError, Msg: "manage: 同一实例的地址不一致，已停止派发"}, nil
			}
			continue
		}
		hosts[ref.ID] = ref.IP
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		msg := "manage: 全部目标解析失败: " + firstErr(dead)
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: msg}, nil
	}

	// 2. 惰性确保通用 runner 制品已上传。
	ref, err := e.ensureArtifact(ctx)
	if err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(err.Error())}, nil
	}

	// 3. 创建 run_artifact ops 任务（与上游 TMS publish 语义对齐：脚本经 base64 经 args 传入）。
	agentIDs := make([]uint64, 0, len(refs))
	scope := taskScope{project: projectID, hosts: hosts}
	for _, r := range refs {
		agentIDs = append(agentIDs, r.ID)
	}
	task, err := e.client.CreateRunArtifactTask(ctx, projectID, agentIDs, &RunArtifactPayload{
		ArtifactID:  ref.ID,
		MD5:         ref.MD5,
		SHA256:      ref.SHA256,
		Filename:    runnerFilename(e.cfg.WrapperFormat),
		Args:        []string{base64.StdEncoding.EncodeToString([]byte(script))},
		Interpreter: interpreterFor(e.cfg.WrapperFormat),
		TimeoutSec:  e.timeoutSec,
	})
	if err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(err.Error())}, nil
	}
	if task.ProjectID != projectID || task.Action != "run_artifact" || task.AttemptID != 1 || (len(task.Targets) > 0 && !scope.matches(task)) {
		return &executor.ExecuteResult{Status: model.StatusDispError, ExitCode: 1, Msg: "manage: 任务已提交，但回执与所选项目、动作或目标不一致，请先核对任务，勿重复提交"}, nil
	}
	log.Printf("[diaglite/manage] publish ok: task_id=%d project=%d agents=%d/%d",
		task.ID, projectID, len(agentIDs), len(ips))

	// 4. 轮询任务终态。
	agg, perr := e.waitTerminal(ctx, task.ID)
	if perr != nil {
		// ctx 超时：尝试拉取已有的 partial 结果，整体置 timeout。
		if errors.Is(perr, context.DeadlineExceeded) {
			partial := e.tryPartial(task.ID, scope)
			if partial == nil {
				partial = &executor.ExecuteResult{}
			}
			partial.Status = model.StatusTimeout
			if partial.ExitCode == 0 {
				partial.ExitCode = 124
			}
			partial.Msg = fmt.Sprintf("manage: 等待任务终态超时 (task_id=%d, last_status=%s)",
				task.ID, agg.Status)
			return partial, nil
		}
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(perr.Error())}, nil
	}
	log.Printf("[diaglite/manage] task terminal: task_id=%d status=%s targets=%d",
		agg.ID, agg.Status, len(agg.Targets))

	if !scope.matches(agg) {
		return &executor.ExecuteResult{Status: model.StatusDispError, ExitCode: 1, Msg: "manage: 任务回执缺失、重复或与已选目标不一致，请核对原任务"}, nil
	}
	return e.aggregate(agg, dead), nil
}

// ensureArtifact 惰性确保通用 runner 制品可用（预配置 artifact_id 则查询补齐引用）。
// 仅缓存成功结果：上传/查询失败（网络抖动、5xx、ctx 取消）时不落缓存，后续任务可重试。
func (e *Executor) ensureArtifact(ctx context.Context) (*ArtifactRef, error) {
	e.artifactMu.Lock()
	defer e.artifactMu.Unlock()

	if e.artifact != nil {
		return e.artifact, nil
	}

	if pre := e.cfg.ArtifactID; pre > 0 {
		// 预配置制品：查询补齐 md5/sha256；失败降级为仅 artifact_id（两侧 agent 均可按 ID 下载）。
		ref, err := e.client.GetArtifact(ctx, pre)
		if err != nil {
			log.Printf("[diaglite/manage] 查询预配置制品 %d 失败，降级为仅 artifact_id: %v", pre, err)
			e.artifact = &ArtifactRef{ID: pre}
			return e.artifact, nil
		}
		e.artifact = ref
		log.Printf("[diaglite/manage] 使用预配置 artifact_id=%d sha256=%s", pre, shortHash(ref.SHA256))
		return e.artifact, nil
	}

	content, filename, err := buildRunnerArtifact(wrapperFormat(e.cfg.WrapperFormat))
	if err != nil {
		return nil, err
	}
	ref, err := e.client.UploadArtifact(ctx, content, filename)
	if err != nil {
		return nil, fmt.Errorf("上传通用 runner 制品失败: %w", err)
	}
	e.artifact = ref
	log.Printf("[diaglite/manage] 通用 runner 制品已上传 artifact_id=%d sha256=%s", ref.ID, shortHash(ref.SHA256))
	return e.artifact, nil
}

// waitTerminal 轮询 get 直至任务终态或 ctx 超时（轮询体单源 executor.PollUntil）。
func (e *Executor) waitTerminal(ctx context.Context, taskID uint64) (*TaskView, error) {
	agg, err := executor.PollUntil(ctx, e.pollInterval,
		func(ctx context.Context) (*TaskView, error) { return e.client.GetTask(ctx, taskID) },
		func(v *TaskView) bool { return isTerminalTaskStatus(v.Status) })
	if agg == nil {
		agg = &TaskView{ID: taskID}
	}
	return agg, err
}

// tryPartial 在 ctx 已超时时用短超时尝试拉取逐机结果，失败返回 nil。
func (e *Executor) tryPartial(taskID uint64, scope taskScope) *executor.ExecuteResult {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	agg, err := e.client.GetTask(ctx, taskID)
	if err != nil || !scope.matches(agg) {
		return nil
	}
	res := e.aggregate(agg, nil)
	res.Status = model.StatusTimeout
	return res
}

// aggregate 将 manage 任务终态 + 未解析目标聚合为 ExecuteResult。
func (e *Executor) aggregate(agg *TaskView, dead []unresolved) *executor.ExecuteResult {
	res := &executor.ExecuteResult{}
	var b strings.Builder
	exit := 0
	for _, t := range agg.Targets {
		code, output := parseTargetResult(t.Result)
		mr := executor.MachineResult{IP: t.IP, ExitCode: code, Output: output}
		switch t.Status {
		case "success":
			if mr.ExitCode == 0 && !confirmsSuccess(t.Result) {
				mr.Error = "target result does not confirm success"
				mr.ExitCode = 1
			}
		case "timeout":
			mr.Error = firstNonEmpty(t.Message, "target timeout")
			if mr.ExitCode == 0 {
				mr.ExitCode = 124
			}
		default: // failed / canceled / sent(中断) 等
			mr.Error = firstNonEmpty(t.Message, "target status: "+t.Status)
			if mr.ExitCode == 0 {
				mr.ExitCode = 1
			}
		}
		if mr.ExitCode != 0 && exit == 0 {
			exit = mr.ExitCode
		}
		res.Results = append(res.Results, mr)
		fmt.Fprintf(&b, "=== %s (exit=%d, status=%s) ===\n", displayHost(t), mr.ExitCode, t.Status)
		if mr.Output != "" {
			b.WriteString(mr.Output)
			if !strings.HasSuffix(mr.Output, "\n") {
				b.WriteString("\n")
			}
		}
		if mr.Error != "" {
			fmt.Fprintf(&b, "[error] %s\n", mr.Error)
		}
	}
	// 未解析到 agent 的目标 IP：按失败逐机补录。
	for _, d := range dead {
		res.Results = append(res.Results, executor.MachineResult{
			IP: d.ip, ExitCode: 1, Error: executor.Redact(d.err.Error()),
		})
		fmt.Fprintf(&b, "=== %s (exit=1, status=unresolved) ===\n[error] %s\n",
			d.ip, executor.Redact(d.err.Error()))
		if exit == 0 {
			exit = 1
		}
	}
	res.Output = b.String()
	res.ExitCode = exit

	switch normalizeTaskStatus(agg.Status) {
	case "success":
		if len(dead) > 0 || exit != 0 || len(agg.Targets) == 0 {
			res.Status = model.StatusFailed
			if exit == 0 {
				res.ExitCode = 1
			}
		} else {
			res.Status = model.StatusSuccess
		}
	case "partial_success":
		res.Status = model.StatusFailed
		if exit == 0 {
			res.ExitCode = 1
		}
	case "timeout":
		res.Status = model.StatusTimeout
		if exit == 0 {
			res.ExitCode = 124
		}
	default: // failed / canceled / 未知
		res.Status = model.StatusFailed
		if exit == 0 {
			res.ExitCode = 1
		}
	}
	return res
}

// parseTargetResult 解析逐机 result JSON。两类 agent 的 result 形状不同：
//   - control_plane HTTP 模式 programResult：{exit_code, stdout, stderr, truncated}
//   - legacy TCP taskrunner Report：{exit_code, output_preview, error_message, ...}
//     （bridge 对非 JSON 上报还可能包成 {content}）
func parseTargetResult(raw json.RawMessage) (int, string) {
	if len(raw) == 0 {
		return 0, ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return 0, ""
	}
	code := 0
	if v, ok := fields["exit_code"]; ok {
		_ = json.Unmarshal(v, &code)
	}
	var b strings.Builder
	if v, ok := fields["stdout"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err == nil && s != "" {
			b.WriteString(s)
		}
	}
	if v, ok := fields["stderr"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err == nil && s != "" {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			b.WriteString(s)
		}
	}
	if b.Len() == 0 {
		for _, key := range []string{"output_preview", "content"} {
			if v, ok := fields[key]; ok {
				var s string
				if err := json.Unmarshal(v, &s); err == nil && s != "" {
					b.WriteString(s)
					break
				}
			}
		}
	}
	return code, b.String()
}

// displayHost 逐机标题：IP 优先，缺失时回退 agent_id/hostname。
func displayHost(t TargetView) string {
	if strings.TrimSpace(t.IP) != "" {
		return t.IP
	}
	if t.AgentID != 0 {
		return fmt.Sprintf("agent-%d", t.AgentID)
	}
	return t.Hostname
}

// runnerFilename 返回 payload.filename（HTTP 模式 agent 落盘文件名）。
func runnerFilename(format string) string {
	if wrapperFormat(format) == WrapperFormatTarGz {
		return tarGzRunnerArtifactName
	}
	return rawRunnerFilename
}

// interpreterFor raw 形态用 bash 解释执行（不依赖目标机对制品的执行位/shebang 处理）；
// tar_gz 形态由 legacy agent 固定以 `sh run.sh $1` 执行，interpreter 留空。
func interpreterFor(format string) string {
	if wrapperFormat(format) == WrapperFormatRaw {
		return "bash"
	}
	return ""
}

func isTerminalTaskStatus(s string) bool {
	switch normalizeTaskStatus(s) {
	case "success", "partial_success", "failed", "canceled", "timeout":
		return true
	}
	return false
}

func normalizeTaskStatus(s string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "task_")
}

func firstErr(dead []unresolved) string {
	if len(dead) == 0 {
		return ""
	}
	return executor.Redact(dead[0].err.Error())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
