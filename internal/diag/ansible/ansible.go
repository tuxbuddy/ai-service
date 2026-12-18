package ansible

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"github.com/oekit/pkg/procx"
)

// DispatchConfig 控制节点通过 ansible 在目标机执行命令（单台或多台共用 SSH 参数）。
type DispatchConfig struct {
	Binary          string
	User            string
	Port            int
	PrivateKeyFile  string
	Become          bool
	WorkDir         string
	HostKeyChecking bool
	SSHCommonArgs   string
	// Forks ansible 并发主机数（ansible -f）；0 表示不传（ansible 默认）。
	Forks int
}

const ansibleCfgTemplate = `[defaults]
inventory = hosts
host_key_checking = {{.HostKeyChecking}}
timeout = 60
interpreter_python = auto_silent
retry_files_enabled = False

[ssh_connection]
pipelining = True
`

const inventoryTemplate = `[diag_targets]
{{.HostLines}}
`

type ansibleCfgTmplData struct {
	HostKeyChecking string
}

type inventoryTmplData struct {
	HostLines string
}

// WriteTaskDir 单主机 inventory（兼容旧接口）。
func WriteTaskDir(dir string, host string, cfg *DispatchConfig) error {
	return WriteTaskDirForHosts(dir, []string{host}, cfg, nil)
}

// WriteTaskDirForHosts 生成 inventory；lookup 可为 nil。若提供 lookup，则对每个 host 调用 lookup(host) 取 *HostSSH 与全局配置合并。
func WriteTaskDirForHosts(dir string, hosts []string, cfg *DispatchConfig, lookup func(host string) *HostSSH) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	hosts = NormalizeHosts(hosts)
	if len(hosts) == 0 {
		return errors.New("hosts 为空")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return fmt.Errorf("invalid ansible default ssh port: %d", cfg.Port)
	}
	for _, h := range hosts {
		if err := validateHost(h); err != nil {
			return fmt.Errorf("host %q: %w", h, err)
		}
	}
	hkc := "False"
	if cfg.HostKeyChecking {
		hkc = "True"
	}
	var cfgBuf bytes.Buffer
	t1 := template.Must(template.New("ac").Parse(ansibleCfgTemplate))
	if err := t1.Execute(&cfgBuf, ansibleCfgTmplData{HostKeyChecking: hkc}); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ansible.cfg"), cfgBuf.Bytes(), 0o644); err != nil {
		return err
	}
	var lines []string
	for _, h := range hosts {
		var ov *HostSSH
		if lookup != nil {
			ov = lookup(h)
		}
		line, err := BuildInventoryHostLine(h, cfg, ov)
		if err != nil {
			return err
		}
		lines = append(lines, line)
	}
	var invBuf bytes.Buffer
	t2 := template.Must(template.New("inv").Parse(inventoryTemplate))
	if err := t2.Execute(&invBuf, inventoryTmplData{HostLines: strings.Join(lines, "\n")}); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "hosts"), invBuf.Bytes(), 0o644)
}

// NormalizeHosts 去重、去空白。
func NormalizeHosts(hosts []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

func validateHost(host string) error {
	if host == "" {
		return errors.New("host empty")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if len(host) > 253 || strings.Contains(host, ":") {
		return errors.New("host must be a valid IP address or DNS hostname")
	}

	labels := strings.Split(host, ".")
	numericLabels := 0
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("host must be a valid IP address or DNS hostname")
		}
		numeric := true
		for _, c := range label {
			if c >= '0' && c <= '9' {
				continue
			}
			numeric = false
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
				return errors.New("host must be a valid IP address or DNS hostname")
			}
		}
		if numeric {
			numericLabels++
		}
	}
	if len(labels) == 4 && numericLabels == 4 {
		return errors.New("host must be a valid IP address or DNS hostname")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return errors.New("host must be a valid IP address or DNS name")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("host must be a valid IP address or DNS name")
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return errors.New("host must be a valid IP address or DNS name")
			}
		}
	}
	return nil
}

func quoteIniValue(s string) string {
	if strings.ContainsAny(s, ` "'\`) {
		s = strings.ReplaceAll(s, `"`, `\"`)
		return fmt.Sprintf(`"%s"`, s)
	}
	return s
}

func invoke(bin string) (name string, prefix []string) {
	b := strings.Trim(strings.TrimSpace(bin), `"`)
	if b == "" {
		return "ansible", nil
	}
	base := filepath.Base(strings.ToLower(b))
	if strings.EqualFold(strings.TrimSpace(bin), "wsl") || base == "wsl.exe" {
		return b, []string{"ansible"}
	}
	return b, nil
}

func appendFork(args []string, cfg *DispatchConfig) []string {
	if cfg == nil || cfg.Forks <= 0 || len(args) < 2 {
		return args
	}
	out := []string{args[0], "-f", strconv.Itoa(cfg.Forks)}
	out = append(out, args[1:]...)
	return out
}

// RunAdHoc 在 taskDir（已含 ansible.cfg、hosts）下执行 shell 模块。
func RunAdHoc(ctx context.Context, cfg *DispatchConfig, taskDir, command string) (combinedOutput string, exitCode int, err error) {
	bin := cfg.Binary
	if bin == "" {
		bin = "ansible"
	}
	if command == "" {
		return "", 0, errors.New("command empty")
	}
	name, wslPrefix := invoke(bin)
	args := []string{"diag_targets", "-i", "hosts", "-m", "shell", "-a", command}
	args = appendFork(args, cfg)
	if len(wslPrefix) > 0 {
		args = append(wslPrefix, args...)
	}
	cmd := procx.Command(ctx, name, args...)
	cmd.Dir = taskDir
	cmd.Env = append(os.Environ(), "ANSIBLE_CONFIG=ansible.cfg")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	out := stdout.String() + stderr.String()
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return out, ee.ExitCode(), nil
		}
		return out, -1, runErr
	}
	return out, 0, nil
}

// RunScript 使用 ansible script 模块在目标机执行**控制节点**上的本地脚本。
// localScriptPath 须为绝对路径。会对 inventory 中所有主机执行。
func RunScript(ctx context.Context, cfg *DispatchConfig, taskDir, localScriptPath string) (combinedOutput string, exitCode int, err error) {
	abs, err := filepath.Abs(localScriptPath)
	if err != nil {
		return "", 0, err
	}
	bin := cfg.Binary
	if bin == "" {
		bin = "ansible"
	}
	name, wslPrefix := invoke(bin)
	args := []string{"diag_targets", "-i", "hosts", "-m", "script", "-a", abs}
	args = appendFork(args, cfg)
	if len(wslPrefix) > 0 {
		args = append(wslPrefix, args...)
	}
	cmd := procx.Command(ctx, name, args...)
	cmd.Dir = taskDir
	cmd.Env = append(os.Environ(), "ANSIBLE_CONFIG=ansible.cfg")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	out := stdout.String() + stderr.String()
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return out, ee.ExitCode(), nil
		}
		return out, -1, runErr
	}
	return out, 0, nil
}
