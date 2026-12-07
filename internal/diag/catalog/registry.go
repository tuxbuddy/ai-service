package catalog

import (
	"errors"
	"fmt"
	"strings"
)

// AllTools 列出内置诊断工具（覆盖常见主机诊断面，不含需独立元数据库的纯查询类接口）。
func AllTools() []Tool {
	return []Tool{
		{ID: "show_instance_processes", Name: "实例进程快照", Category: "process", Source: "ps / top（只读）", Description: "ps/top 风格进程列表（只读）", Tags: []string{"process", "ps"}},
		{ID: "cpu_quick", Name: "CPU 快速采集", Category: "cpu", Source: "uptime / loadavg / vmstat / mpstat", Description: "uptime、loadavg、vmstat/mpstat（若存在）", Tags: []string{"cpu", "load"}},
		{ID: "system_quick", Name: "主机系统快速采集", Category: "system", Source: "OS / 资源 / cgroup / systemd 只读汇总", Description: "OS、资源、cgroup、systemd 失败单元等只读汇总", Tags: []string{"system", "inventory"}},
		{ID: "mem_quick", Name: "内存概览", Category: "memory", Source: "/proc/meminfo / free / slabtop", Description: "/proc/meminfo、free、slabtop 简要", Tags: []string{"memory"}},
		{ID: "io_quick", Name: "磁盘与 IO 概览", Category: "io", Source: "df / lsblk / iostat", Description: "df、lsblk、iostat(若存在)", Tags: []string{"disk", "io"}},
		{ID: "dmesg_tail", Name: "内核环缓冲尾部", Category: "kernel", Source: "dmesg", Description: "dmesg 尾部（只读）", Tags: []string{"dmesg", "kernel"}},
		{ID: "journal_errors", Name: "systemd 近期错误日志", Category: "events", Source: "journalctl", Description: "journalctl 高优先级最近条目", Tags: []string{"journal", "events"}},
		{ID: "network_quick", Name: "网络栈快照", Category: "network", Source: "ss / ip / route / DNS", Description: "ss、ip、路由、DNS 解析配置只读", Tags: []string{"network"}},
		{ID: "tops_healthcheck", Name: "TOS 健康检查", Category: "tops", Source: "tos -ch", Description: "若存在 tos 则执行 tos -ch，否则提示未安装", Params: []Param{}},
		{ID: "tops_version", Name: "TOS 版本", Category: "tops", Source: "tos --version", Description: "tos --version 或 which tos"},
		{ID: "find_process", Name: "按关键字查找进程上下文", Category: "process", Source: "pgrep + /proc 扫描", Description: "pgrep + /proc 扫描（只读）", Params: []Param{{Name: "proc_name", Required: true, Description: "进程名关键字", Example: "nginx"}}},
		{ID: "mtr_probe", Name: "MTR 路径探测", Category: "network", Source: "mtr --report", Description: "mtr --report（若未安装则提示）", Params: []Param{{Name: "target_ip", Required: true, Description: "目标 IP"}, {Name: "target_port", Required: false, Description: "TCP 端口"}, {Name: "timeout_sec", Required: false, Description: "超时秒数", Example: "5"}}},
		{ID: "ping_host", Name: "Ping 探测", Category: "network", Source: "ping -c 4", Description: "ping -c 4", Params: []Param{{Name: "target_ip", Required: true, Description: "目标 IP"}}},
		{ID: "cat_file_safe", Name: "安全读取文件", Category: "file", Source: "受限路径 cat（/var/log /tmp /etc）", Description: "仅允许 /var/log /tmp /etc 前缀", Params: []Param{{Name: "path", Required: true, Description: "绝对路径", Example: "/var/log/messages"}}},
		{ID: "score_host_heuristic", Name: "主机健康粗评分", Category: "health", Source: "loadavg / 磁盘 / 内存阈值启发式", Description: "基于 loadavg、磁盘、内存阈值的简易评分输出", Tags: []string{"score"}},
		{ID: "audit_etc_readonly", Name: "审计视角只读枚举", Category: "audit", Source: "/etc 只读枚举", Description: "枚举 /etc 顶层部分文件与权限（只读）", Tags: []string{"audit"}},
		{ID: "full_stack_readonly", Name: "全栈只读巡检（组合）", Category: "bundle", Source: "组合预设（system/cpu/network/dmesg/journal）", Description: "顺序执行 system/cpu/network/dmesg/journal 等子项", Tags: []string{"bundle"}},
	}
}

// ToolByID 查找工具元数据。
func ToolByID(id string) (Tool, bool) {
	for _, t := range AllTools() {
		if t.ID == id {
			return t, true
		}
	}
	return Tool{}, false
}

// Resolve 生成在目标机执行的 bash 脚本正文（不含 shebang 外的包装，调用方会加 shebang）。
func Resolve(presetID string, params map[string]string) (string, error) {
	p := func(key string) string {
		if params == nil {
			return ""
		}
		return strings.TrimSpace(params[key])
	}
	switch presetID {
	case "show_instance_processes":
		return scriptShowInstanceProcesses(), nil
	case "cpu_quick":
		return scriptCPUQuick(), nil
	case "system_quick":
		return scriptSystemQuick(), nil
	case "mem_quick":
		return scriptMemQuick(), nil
	case "io_quick":
		return scriptIOQuick(), nil
	case "dmesg_tail":
		return scriptDmesg(), nil
	case "journal_errors":
		return scriptJournal(), nil
	case "network_quick":
		return scriptNetwork(), nil
	case "tops_healthcheck":
		return scriptTopsHealth(), nil
	case "tops_version":
		return scriptTopsVersion(), nil
	case "find_process":
		name := p("proc_name")
		if name == "" {
			return "", errors.New("缺少参数 proc_name")
		}
		if strings.ContainsAny(name, "\n;&|$\"`") {
			return "", errors.New("proc_name 含有非法字符")
		}
		return scriptFindProcess(name), nil
	case "mtr_probe":
		ip := p("target_ip")
		if ip == "" || strings.ContainsAny(ip, " \n;&|$`") {
			return "", errors.New("缺少或非法 target_ip")
		}
		return scriptMTR(ip, p("target_port"), p("timeout_sec")), nil
	case "ping_host":
		ip := p("target_ip")
		if ip == "" || strings.ContainsAny(ip, " \n;&|$`") {
			return "", errors.New("缺少或非法 target_ip")
		}
		return fmt.Sprintf("ping -c 4 %q\n", ip), nil
	case "cat_file_safe":
		path := p("path")
		if err := validateSafePath(path); err != nil {
			return "", err
		}
		return scriptCatFileSafe(path), nil
	case "score_host_heuristic":
		return scriptScoreHost(), nil
	case "audit_etc_readonly":
		return scriptAuditEtc(), nil
	case "full_stack_readonly":
		return JoinPresets([]string{"system_quick", "cpu_quick", "mem_quick", "io_quick", "network_quick", "dmesg_tail", "journal_errors"}, params)
	default:
		return "", fmt.Errorf("未知 preset: %s", presetID)
	}
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0 && len(s) < 12
}

func validateSafePath(path string) error {
	if path == "" || !strings.HasPrefix(path, "/") {
		return errors.New("path 须为绝对路径")
	}
	if strings.Contains(path, "..") {
		return errors.New("path 不允许包含 ..")
	}
	if strings.Contains(path, "`") {
		return errors.New("path 不允许包含反引号")
	}
	ok := strings.HasPrefix(path, "/var/log/") || strings.HasPrefix(path, "/tmp/") || strings.HasPrefix(path, "/etc/")
	if !ok {
		return errors.New("path 仅允许 /var/log /tmp /etc 前缀")
	}
	return nil
}

func scriptCatFileSafe(path string) string {
	quotedPath := shellSingleQuote(path)
	return fmt.Sprintf(`requested=%s
resolved="$(readlink -f -- "$requested" 2>/dev/null || true)"
case "$resolved" in
  /var/log/*|/tmp/*|/etc/*) ;;
  *) echo "path is outside allowed prefixes after symlink resolution"; exit 1 ;;
esac
echo "### file: $requested"
ls -l -- "$resolved" 2>/dev/null
echo '---'
(cat -- "$resolved" 2>/dev/null || true) | head -c 200000
`, quotedPath)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
