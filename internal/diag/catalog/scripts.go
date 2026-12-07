package catalog

import (
	"fmt"
	"strings"
)

func scriptShowInstanceProcesses() string {
	return `echo "=== ps auxf (head) ==="
ps auxf --width 220 2>/dev/null | head -n 80 || ps aux | head -n 80
echo "=== top snapshot ==="
command -v top >/dev/null && top -bn1 2>/dev/null | head -n 40 || true
`
}

func scriptCPUQuick() string {
	return `echo "=== uptime / load ==="
uptime 2>/dev/null || true
echo "=== vmstat 1 5 ==="
command -v vmstat >/dev/null && vmstat 1 5 2>/dev/null || echo "vmstat not installed"
echo "=== mpstat (if any) ==="
command -v mpstat >/dev/null && mpstat -P ALL 1 3 2>/dev/null || echo "mpstat not installed"
`
}

func scriptSystemQuick() string {
	return `set +e
echo "=== uname / os-release ==="
uname -a 2>/dev/null
test -f /etc/os-release && cat /etc/os-release
echo "=== systemd failed ==="
command -v systemctl >/dev/null && systemctl --failed --no-pager 2>/dev/null | head -n 40
echo "=== memory summary ==="
free -m 2>/dev/null
echo "=== disk ==="
df -hT 2>/dev/null | head -n 30
echo "=== cgroup v1 memory tms (if any) ==="
ls -la /sys/fs/cgroup/memory/tms 2>/dev/null | head -n 30 || true
echo "=== last boot ==="
who -b 2>/dev/null || true
`
}

func scriptMemQuick() string {
	return `echo "=== /proc/meminfo (head) ==="
head -n 40 /proc/meminfo 2>/dev/null
echo "=== free ==="
free -h 2>/dev/null
command -v slabtop >/dev/null && echo "=== slabtop (once) ===" && slabtop -o 2>/dev/null | head -n 25 || true
`
}

func scriptIOQuick() string {
	return `echo "=== df ==="
df -hT 2>/dev/null
echo "=== lsblk ==="
command -v lsblk >/dev/null && lsblk -f 2>/dev/null || true
echo "=== iostat (if any) ==="
command -v iostat >/dev/null && iostat -xz 1 3 2>/dev/null || echo "iostat not installed"
`
}

func scriptDmesg() string {
	return `echo "=== dmesg tail ==="
(dmesg -T 2>/dev/null || dmesg 2>/dev/null) | tail -n 200
`
}

func scriptJournal() string {
	return `echo "=== journalctl err..alert (recent) ==="
command -v journalctl >/dev/null && journalctl -p err..alert -n 120 --no-pager 2>/dev/null || echo "journalctl not available"
`
}

func scriptNetwork() string {
	return `echo "=== ip -br a ==="
command -v ip >/dev/null && ip -br a 2>/dev/null || ifconfig 2>/dev/null | head -n 40
echo "=== routes ==="
command -v ip >/dev/null && ip r 2>/dev/null || route -n 2>/dev/null || true
echo "=== listening tcp (head) ==="
command -v ss >/dev/null && ss -lntp 2>/dev/null | head -n 60 || netstat -lntp 2>/dev/null | head -n 60 || true
echo "=== resolv.conf ==="
test -f /etc/resolv.conf && cat /etc/resolv.conf || true
`
}

func scriptTopsHealth() string {
	return `if command -v tos >/dev/null 2>&1; then
  echo "=== tos -ch ==="
  tos -ch 2>&1 | head -n 400
else
  echo "tos 未安装（本检查依赖 tos 客户端）"
fi
`
}

func scriptTopsVersion() string {
	return `if command -v tos >/dev/null 2>&1; then
  tos --version 2>&1 || tos version 2>&1 || tos -h 2>&1 | head
else
  echo "tos not installed"
fi
`
}

func scriptScoreHost() string {
	return `set +e
score=100
cpus=$(nproc 2>/dev/null || echo 1)
load=$(cut -d" " -f1 /proc/loadavg 2>/dev/null || echo 0)
li=${load%%.*}
th=$((cpus*2))
if [ "${li:-0}" -gt "$th" ] 2>/dev/null; then
  score=$((score-25))
  echo "NOTE: loadavg 粗略偏高 load=$load cpus=$cpus"
fi
while read -r dev size used usep mp path; do
  case "$usep" in *%) u=${usep%%%};; *) continue;; esac
  if [ "${u:-0}" -gt 90 ] 2>/dev/null; then
    echo "NOTE: 分区使用率>90% $path"
    score=$((score-25))
    break
  fi
done < <(df -P 2>/dev/null | tail -n +2)
memk=$(awk "/MemAvailable:/{print \$2}" /proc/meminfo 2>/dev/null)
if [ -n "$memk" ] && [ "$memk" -lt 204800 ] 2>/dev/null; then
  score=$((score-20))
  echo "NOTE: MemAvailable KiB 偏低: $memk"
fi
if [ "$score" -lt 0 ]; then score=0; fi
echo "SCORE: $score"
`
}

func scriptAuditEtc() string {
	return `echo "=== /etc top entries (max 80) ==="
find /etc -maxdepth 1 -type f 2>/dev/null | head -n 80 | while read -r f; do ls -l "$f"; done
`
}

func scriptMTR(targetIP, targetPort, timeoutSec string) string {
	if timeoutSec == "" || !isDigits(timeoutSec) {
		timeoutSec = "5"
	}
	if targetPort != "" && isDigits(targetPort) {
		return fmt.Sprintf(`if command -v mtr >/dev/null 2>&1; then
  mtr --report --report-cycles 3 --tcp --port %s --timeout %s %q
else
  echo "mtr 未安装（原 action.Mtr）"
fi
`, targetPort, timeoutSec, targetIP)
	}
	return fmt.Sprintf(`if command -v mtr >/dev/null 2>&1; then
  mtr --report --report-cycles 3 --tcp --timeout %s %q
else
  echo "mtr 未安装"
fi
`, timeoutSec, targetIP)
}

// scriptFindProcess 按进程名关键字采集进程上下文（核心：pgrep + /proc 信息）。
func scriptFindProcess(procName string) string {
	// procName 已校验
	return fmt.Sprintf(`PROC_NAME=%q
set +e
PIDS=$(pgrep -f "$PROC_NAME" 2>/dev/null | head -n 20)
if [ -z "$PIDS" ]; then
  echo "no matching pid"
  exit 0
fi
for PID in $PIDS; do
  [ ! -d "/proc/$PID" ] && continue
  echo "===== PID $PID ====="
  echo "cmdline:"; tr '\0' ' ' </proc/$PID/cmdline 2>/dev/null; echo
  echo "cwd:"; readlink -f /proc/$PID/cwd 2>/dev/null
  echo "exe:"; readlink -f /proc/$PID/exe 2>/dev/null
  echo "limits (head):"; cat /proc/$PID/limits 2>/dev/null | head -n 15
done
`, procName)
}

// JoinPresets 将多个 preset 顺序拼接为一段脚本（用于「全量巡检」类工作流）。
func JoinPresets(ids []string, params map[string]string) (string, error) {
	var b strings.Builder
	for _, id := range ids {
		chunk, err := Resolve(id, params)
		if err != nil {
			return "", err
		}
		b.WriteString(fmt.Sprintf("\necho '### BEGIN %s ###'\n", id))
		b.WriteString(chunk)
		b.WriteString(fmt.Sprintf("\necho '### END %s ###'\n", id))
	}
	return b.String(), nil
}
