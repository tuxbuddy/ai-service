package manage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"time"
)

// wrapperScript 是 raw 形态的通用 runner（单文件，manage-service artifact 直发，
// control_plane HTTP 模式 agent 以 bash 解释执行）。
//
// agent 端以 `bash runner.sh "$1"` 执行，$1 为 args[0] 的原值（base64 字符串）。
// 本脚本将其 base64 -d 还原为 bash 载荷后经 bash 执行，退出码透传。
// 这样 preset/自定义命令脚本无需逐任务重新上传制品，仅经 args 动态传入。
const wrapperScript = `#!/bin/sh
# diaglite manage runner: $1 = base64-encoded bash payload. Decode and execute via bash.
set +e
if [ -z "$1" ]; then
  echo "diaglite: empty payload (args)" >&2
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

// legacyWrapperScript 是 tar_gz 形态的 run.sh（归档内唯一文件）。
// legacy TCP 通道 agent 解包制品后以 `sh run.sh "$1"` 执行（旧版 agent 的 run_artifact
// 协议），脚本体与上游 ai diaglite TMS wrapper 保持逐字节一致。
const legacyWrapperScript = wrapperScript

// rawRunnerFilename 是 raw 形态制品在上传时的文件名（仅展示用，下载侧可被 payload.filename 覆盖）。
const rawRunnerFilename = "diaglite_runner.sh"

// runShArtifactEntry 是 tar.gz 归档内 run.sh 的文件名。legacy TCP run_artifact 协议
// 要求 agent 解压制品后以 `sh run.sh $1` 执行，故归档内文件名必须为 run.sh。
const runShArtifactEntry = "run.sh"

// tarGzRunnerArtifactName 上传 tar_gz 制品时 multipart 字段使用的文件名（仅展示用，
// 内容寻址以 sha256/md5 为准）。
const tarGzRunnerArtifactName = "diaglite_runner.tar.gz"

// buildRunnerArtifact 按形态构造 runner 制品字节：
//   - raw：脚本原文；
//   - tar_gz：tar.gz 归档，内仅含一个名为 run.sh 的文件。
//
// gzip 头与 tar 头的 mtime/OS 均使用零值/未知值（gzip 默认 OS=255、MTIME=0），
// 使输出字节确定——同一脚本始终产生相同 sha256，便于跨实例/重启复用与预配置。
func buildRunnerArtifact(format string) ([]byte, string, error) {
	switch format {
	case WrapperFormatRaw:
		return []byte(wrapperScript), rawRunnerFilename, nil
	case WrapperFormatTarGz:
		artifact, err := buildRunShTarGz(legacyWrapperScript)
		if err != nil {
			return nil, "", err
		}
		return artifact, tarGzRunnerArtifactName, nil
	default:
		return nil, "", fmt.Errorf("manage: 未知 wrapper_format %q", format)
	}
}

// buildRunShTarGz 将 script 打包为内存中的 tar.gz，归档内仅含一个名为 run.sh 的文件。
func buildRunShTarGz(script string) ([]byte, error) {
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
