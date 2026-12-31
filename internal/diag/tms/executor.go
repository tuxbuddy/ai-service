package tms

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/executor"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// wrapperScript 是上传到 TMS 的通用 run.sh 制品（架构无关的 bash runner）。
//
// agent 端以 `sh run.sh "$1"` 执行，$1 为 args_b64 的原值（仍是 base64 字符串）。
// 本脚本将其 base64 -d 还原为 bash 载荷后经 bash 执行，退出码透传。
// 这样 preset/自定义命令脚本无需逐任务重新上传制品，仅经 args_b64 动态传入。
const wrapperScript = `#!/bin/sh
# diaglite TMS runner: $1 = base64-encoded bash payload. Decode and execute via bash.
set +e
if [ -z "$1" ]; then
  echo "diaglite: empty payload (args_b64)" >&2
  exit 2
fi
payload=$(printf '%s' "$1" | base64 -d 2>/dev/null)
if [ -z "$payload" ]; then
  echo "diaglite: invalid base64 payload" >&2
  exit 2
fi
tmp=$(mktemp /tmp/diaglite.XXXXXX) || { echo "diaglite: mktemp failed" >&2; exit 2; }
cleanup() { rm -f "$tmp"; }
trap cleanup EXIT
# 后台执行载荷并显式转发信号：前台命令运行期间 POSIX sh 会延迟处理 trap，
# 用 wait 等待后台子进程才能立即响应 TERM/INT/HUP、杀掉子进程并清理临时文件。
child=""
stop_child() { code=$1; if [ -n "$child" ]; then kill -TERM "$child" 2>/dev/null; wait "$child" 2>/dev/null; fi; exit "$code"; }
trap 'stop_child 143' TERM
trap 'stop_child 130' INT
trap 'stop_child 129' HUP
printf '%s\n' "$payload" > "$tmp"
bash "$tmp" <&0 &
child=$!
wait "$child"
rc=$?
exit $rc
`

// runShArtifactEntry 是 tar.gz 归档内 run.sh 的文件名。TMS run_artifact 协议
// 要求 agent 解压制品后以 `sh run.sh $1` 执行，故归档内文件名必须为 run.sh。
const runShArtifactEntry = "run.sh"

// wrapperArtifactName 上传制品时 multipart 字段使用的文件名（仅展示用，
// 内容寻址以 md5 为准；TMS 实际要求上传的是含 run.sh 的 tar.gz）。
const wrapperArtifactName = "diaglite_runner.tar.gz"

// buildRunShArtifact 将 script 内容打包为内存中的 tar.gz，归档内仅含一个名为
// run.sh 的文件（TMS run_artifact 要求上传的是含 run.sh 的 tar.gz，agent 解压
// 后以 `sh run.sh $1` 执行）。
//
// gzip 头与 tar 头的 mtime/OS 均使用零值/未知值（gzip 默认 OS=255、MTIME=0），
// 使输出字节确定——同一 script 始终产生相同 md5，便于跨实例/重启复用与预配置。
func buildRunShArtifact(script string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     runShArtifactEntry,
		Typeflag: tar.TypeReg,
		Mode:     0755, // 可执行，与 e2e `chmod +x run.sh` 对齐
		Size:     int64(len(script)),
		ModTime:  time.Time{},
	}
	if err := tw.WriteHeader(hdr); err != nil {
		tw.Close()
		gz.Close()
		return nil, fmt.Errorf("写 tar 头失败: %w", err)
	}
	if _, err := tw.Write([]byte(script)); err != nil {
		tw.Close()
		gz.Close()
		return nil, fmt.Errorf("写 tar 内容失败: %w", err)
	}
	if err := tw.Close(); err != nil {
		gz.Close()
		return nil, fmt.Errorf("关闭 tar 失败: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("关闭 gzip 失败: %w", err)
	}
	return buf.Bytes(), nil
}

// Executor 实现 executor.Executor 的 TMS 后端。
type Executor struct {
	client         *Client
	timeoutSeconds int
	pollInterval   time.Duration
	// runTimeout 在调用方 ctx 未携带截止时间时作为兜底超时。
	runTimeout time.Duration

	// cfgArtifactMD5 配置中预填的制品 md5（x86 优先，回退 arm）；留空则惰性上传通用 run.sh。
	cfgArtifactMD5 string

	artifactMu  sync.Mutex
	artifactMD5 string
}

// NewExecutor 创建 TMS Executor。
// runTimeout 用于在 ctx 未携带截止时间时兜底（一般由 task.Service 注入带截止的 ctx）。
func NewExecutor(cfg Config, runTimeout time.Duration) (*Executor, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("tms: base_url 未配置")
	}
	preMD5 := strings.TrimSpace(cfg.ArtifactMD5X86)
	if preMD5 == "" {
		preMD5 = strings.TrimSpace(cfg.ArtifactMD5Arm)
	}
	return &Executor{
		client:         NewClient(cfg.BaseURL, cfg.UserID, nil),
		timeoutSeconds: cfg.TimeoutSeconds,
		pollInterval:   2 * time.Second,
		cfgArtifactMD5: preMD5,
		runTimeout:     runTimeout,
	}, nil
}

// Execute 实现 executor.Executor。
func (e *Executor) Execute(ctx context.Context, targets []string, script string) (*executor.ExecuteResult, error) {
	ips := executor.NormalizeHosts(targets)
	if len(ips) == 0 {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: "tms: 目标 IP 为空"}, nil
	}

	if _, ok := ctx.Deadline(); !ok && e.runTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.runTimeout)
		defer cancel()
	}

	md5, err := e.ensureArtifact(ctx)
	if err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(err.Error())}, nil
	}

	argsB64 := base64.StdEncoding.EncodeToString([]byte(script))
	taskID, accepted, err := e.client.Publish(ctx, md5, argsB64, e.timeoutSeconds, ips)
	if err != nil {
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(err.Error())}, nil
	}
	log.Printf("[diaglite/tms] publish ok: task_id_int64=%d accepted=%d/%d", taskID, accepted, len(ips))

	agg, perr := e.waitTerminal(ctx, taskID)
	if perr != nil {
		// ctx 超时：尝试拉取已有的 partial 结果，整体置 timeout。
		if errors.Is(perr, context.DeadlineExceeded) {
			partial := e.tryPartialDetail(taskID)
			st := model.StatusTimeout
			if partial == nil {
				partial = &executor.ExecuteResult{}
			}
			partial.Status = st
			partial.Msg = fmt.Sprintf("tms: 等待任务终态超时 (task_id_int64=%d, last_status=%s)", taskID, agg.DeployStatus)
			return partial, nil
		}
		return &executor.ExecuteResult{Status: model.StatusDispError, Msg: executor.Redact(perr.Error())}, nil
	}

	log.Printf("[diaglite/tms] task terminal: task_id_int64=%d deploy_status=%s succ=%d fail=%d",
		taskID, agg.DeployStatus, agg.SuccNum, agg.FailNum)

	targets2, _, derr := e.client.Detail(ctx, taskID)
	if derr != nil {
		// 明细拉取失败：按 deploy_status 给出终态，附说明。
		return e.aggregateFromStatus(agg, nil, "逐机明细拉取失败: "+executor.Redact(derr.Error())), nil
	}
	return e.aggregateFromStatus(agg, targets2, ""), nil
}

// ensureArtifact 惰性确保通用 run.sh 制品已上传。
// 仅缓存成功结果：上传失败（网络抖动、TMS 5xx、ctx 取消）时不落缓存，后续任务可重试。
func (e *Executor) ensureArtifact(ctx context.Context) (string, error) {
	e.artifactMu.Lock()
	defer e.artifactMu.Unlock()

	if e.artifactMD5 != "" {
		return e.artifactMD5, nil
	}

	// 已预配置 md5 则直接复用。
	// 注：通用 run.sh 为 bash 脚本，架构无关，x86/arm 同一制品即可。
	if cfgMD5 := strings.TrimSpace(e.preconfiguredMD5()); cfgMD5 != "" {
		e.artifactMD5 = cfgMD5
		log.Printf("[diaglite/tms] 使用预配置 artifact_md5=%s", cfgMD5)
		return e.artifactMD5, nil
	}

	artifact, err := buildRunShArtifact(wrapperScript)
	if err != nil {
		return "", fmt.Errorf("上传通用 run.sh 制品失败: %w", err)
	}
	md5, err := e.client.UploadArtifact(ctx, artifact, wrapperArtifactName)
	if err != nil {
		return "", fmt.Errorf("上传通用 run.sh 制品失败: %w", err)
	}
	e.artifactMD5 = md5
	log.Printf("[diaglite/tms] 通用 run.sh 制品已上传 artifact_md5=%s", md5)
	return e.artifactMD5, nil
}

// preconfiguredMD5 返回配置中预填的制品 md5（x86 优先，回退 arm）。
func (e *Executor) preconfiguredMD5() string {
	// 由构造时从 config 注入；为保持与配置结构同步，这里读 client 上无字段，故经独立字段。
	return e.cfgArtifactMD5
}

// waitTerminal 轮询 query 直至终态或 ctx 超时（轮询体单源 executor.PollUntil）。
func (e *Executor) waitTerminal(ctx context.Context, taskID uint64) (taskAggregate, error) {
	return executor.PollUntil(ctx, e.pollInterval,
		func(ctx context.Context) (taskAggregate, error) { return e.client.Query(ctx, taskID) },
		func(agg taskAggregate) bool { return isTerminalDeployStatus(agg.DeployStatus) })
}

// tryPartialDetail 在 ctx 已超时时用短超时尝试拉取逐机明细，失败返回 nil。
func (e *Executor) tryPartialDetail(taskID uint64) *executor.ExecuteResult {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	targets, _, err := e.client.Detail(ctx, taskID)
	if err != nil || len(targets) == 0 {
		return nil
	}
	return e.aggregateFromStatus(taskAggregate{DeployStatus: "TIMEOUT"}, targets, "")
}

// aggregateFromStatus 将 TMS 终态聚合为 ExecuteResult。
func (e *Executor) aggregateFromStatus(agg taskAggregate, targets []detailTarget, msg string) *executor.ExecuteResult {
	res := &executor.ExecuteResult{Msg: msg}
	var b strings.Builder
	exit := 0
	for _, t := range targets {
		mr := executor.MachineResult{
			IP: t.IP, ExitCode: int(t.ExitCode), Output: t.Output, Error: t.ErrorMessage,
		}
		if t.OutputTruncated && t.OutputRef != "" {
			mr.Output = strings.TrimRight(t.Output, "\n") + "\n...[output 已截断, ref=" + t.OutputRef + "]"
		}
		res.Results = append(res.Results, mr)
		fmt.Fprintf(&b, "=== %s (exit=%d, status=%s) ===\n", t.IP, t.ExitCode, t.DeployStatus)
		if mr.Output != "" {
			b.WriteString(mr.Output)
			if !strings.HasSuffix(mr.Output, "\n") {
				b.WriteString("\n")
			}
		}
		if t.ErrorMessage != "" {
			fmt.Fprintf(&b, "[error] %s\n", t.ErrorMessage)
		}
		if t.ExitCode != 0 && exit == 0 {
			exit = int(t.ExitCode)
		}
	}
	res.Output = b.String()
	res.ExitCode = exit

	switch normalizeDeployStatus(agg.DeployStatus) {
	case "SUCCESS":
		res.Status = model.StatusSuccess
	case "TIMEOUT":
		res.Status = model.StatusTimeout
		if exit == 0 {
			res.ExitCode = 124 // 124 为常见「超时」退出码，便于区分
		}
	case "PARTIAL_SUCCESS", "FAILED", "CANCELED":
		res.Status = model.StatusFailed
		if exit == 0 {
			res.ExitCode = 1 // 终态非成功但未见非 0 退出码，置 1 以便上层判别
		}
	default:
		res.Status = model.StatusFailed
	}
	return res
}

// isTerminalDeployStatus 判断 deploy_status 是否为终态。
func isTerminalDeployStatus(s string) bool {
	switch normalizeDeployStatus(s) {
	case "SUCCESS", "PARTIAL_SUCCESS", "FAILED", "TIMEOUT", "CANCELED":
		return true
	}
	return false
}

// normalizeDeployStatus 统一 TASK_ 前缀。
func normalizeDeployStatus(s string) string {
	return strings.TrimPrefix(strings.TrimSpace(strings.ToUpper(s)), "TASK_")
}
