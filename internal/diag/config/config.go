package config

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/ansible"
	"github.com/tuxbuddy/ai-service/internal/diag/manage"
	"github.com/tuxbuddy/ai-service/internal/diag/tms"
	"gopkg.in/yaml.v3"
)

type Root struct {
	Listen     string         `yaml:"listen"`
	SQLitePath string         `yaml:"sqlite_path"`
	Ansible    Ansible        `yaml:"ansible"`
	Executor   ExecutorConfig `yaml:"executor"`
	RAG        RAG            `yaml:"rag"`
}

// ExecutorConfig 执行后端选择。backend 为 "tms" 时走 旧系统控制面 TMS agent 通道；
// 为 "manage" 时走 manage-service 原生 REST（run_artifact ops 任务，末端由其
// agent 通道投递：legacy TCP 帧 + mTLS 或 HTTP 拉取）；为 "ansible"（默认）时
// 走原有 SSH+Ansible，便于平滑过渡与回退。
type ExecutorConfig struct {
	Backend string        `yaml:"backend"` // "tms" | "manage" | "ansible"（默认 "ansible"）
	TMS     tms.Config    `yaml:"tms"`
	Manage  manage.Config `yaml:"manage"`
}

type Ansible struct {
	Binary          string        `yaml:"binary"`
	User            string        `yaml:"user"`
	Port            int           `yaml:"port"`
	PrivateKey      string        `yaml:"private_key"`
	Become          bool          `yaml:"become"`
	WorkDir         string        `yaml:"work_dir"`
	HostKeyChecking bool          `yaml:"host_key_checking"`
	SSHExtraArgs    string        `yaml:"ssh_extra_args"`
	RunTimeout      time.Duration `yaml:"run_timeout"`
	// Forks 对应 ansible -f；0 表示不传，使用 Ansible 默认并发。
	Forks int `yaml:"forks"`
	// BatchMaxHosts 单次任务最多目标机数量（含 inventory_groups 展开后）。
	BatchMaxHosts int `yaml:"batch_max_hosts"`
	// InventoryGroups 命名主机列表（与 targets/ips 二选一）。
	InventoryGroups map[string][]string `yaml:"inventory_groups"`
	// PerHost 按 IP/主机名 覆盖 SSH 参数；请求里只写 ip 时按此表查找，未命中则用上面全局 user/port/private_key。
	PerHost map[string]HostEntry `yaml:"per_host"`
}

// HostEntry 单台主机 SSH 覆盖（空字段表示使用全局 ansible 默认值）。
type HostEntry struct {
	User         string `yaml:"user"`
	Port         int    `yaml:"port"`
	PrivateKey   string `yaml:"private_key"`
	Password     string `yaml:"password"`
	Become       *bool  `yaml:"become"`
	SSHExtraArgs string `yaml:"ssh_extra_args"`
}

type RAG struct {
	IndexPaths   []string `yaml:"index_paths"`
	MaxFileBytes int64    `yaml:"max_file_bytes"`
}

func Load(path string) (*Root, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	configDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var c Root
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = ":8787"
	}
	if c.SQLitePath == "" {
		c.SQLitePath = "./diaglite.sqlite"
	}
	if c.Ansible.Binary == "" {
		c.Ansible.Binary = "ansible"
	}
	if c.Ansible.Port == 0 {
		// 未配置 ansible.port 时使用 SSH 惯例端口；可按 per_host.<ip>.port 或任务 JSON ssh_port 覆盖。
		c.Ansible.Port = 22
	}
	if c.Ansible.WorkDir == "" {
		c.Ansible.WorkDir = "./ansible_work"
	}
	if c.Ansible.RunTimeout == 0 {
		c.Ansible.RunTimeout = 120 * time.Second
	}
	if c.Ansible.BatchMaxHosts == 0 {
		c.Ansible.BatchMaxHosts = 500
	}
	if c.Ansible.InventoryGroups == nil {
		c.Ansible.InventoryGroups = map[string][]string{}
	}
	if c.Ansible.PerHost == nil {
		c.Ansible.PerHost = map[string]HostEntry{}
	}
	c.applyExecutorDefaults()
	if c.RAG.MaxFileBytes == 0 {
		c.RAG.MaxFileBytes = 1 << 20
	}
	// 默认索引本地 corpus + OpenCloudOS 文档语料（MkDocs 源 Markdown）；相对路径相对配置文件所在目录。
	if len(c.RAG.IndexPaths) == 0 {
		c.RAG.IndexPaths = []string{
			"./corpus",
			filepath.Join("..", "rag", "Document", "docs"),
		}
	}
	c.RAG.IndexPaths = resolveRAGIndexPaths(configDir, c.RAG.IndexPaths)
	return &c, nil
}

func resolveRAGIndexPaths(configDir string, paths []string) []string {
	var out []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if filepath.IsAbs(p) {
			out = append(out, filepath.Clean(p))
			continue
		}
		out = append(out, filepath.Clean(filepath.Join(configDir, p)))
	}
	return out
}

// HostSSHLookup 返回按请求 IP 查找 per_host 覆盖项的函数（供 task/ansible 使用）。
func (c *Root) HostSSHLookup() func(string) *ansible.HostSSH {
	return func(ip string) *ansible.HostSSH {
		if c.Ansible.PerHost == nil {
			return nil
		}
		e, ok := c.Ansible.PerHost[strings.TrimSpace(ip)]
		if !ok {
			return nil
		}
		return hostEntryToAnsible(e)
	}
}

// PerHostIPKeys 返回已配置 per_host 的 IP 列表（排序，不含密码）。
func (c *Root) PerHostIPKeys() []string {
	if c.Ansible.PerHost == nil {
		return nil
	}
	var keys []string
	for k := range c.Ansible.PerHost {
		if strings.TrimSpace(k) == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func hostEntryToAnsible(e HostEntry) *ansible.HostSSH {
	if e.User == "" && e.Port == 0 && e.PrivateKey == "" && e.Password == "" && e.SSHExtraArgs == "" && e.Become == nil {
		return nil
	}
	return &ansible.HostSSH{
		User: e.User, Port: e.Port, PrivateKey: e.PrivateKey, Password: e.Password,
		SSHExtraArgs: e.SSHExtraArgs, Become: e.Become,
	}
}

// applyExecutorDefaults 填充 executor 段默认值并对 TMS 字段做 ${VAR} 环境变量展开。
func (c *Root) applyExecutorDefaults() {
	bk := strings.ToLower(strings.TrimSpace(c.Executor.Backend))
	if bk == "" {
		bk = "ansible" // 平滑过渡：未配置时沿用原有 SSH+Ansible 后端
	}
	c.Executor.Backend = bk

	t := &c.Executor.TMS
	t.BaseURL = expandEnv(strings.TrimSpace(t.BaseURL))
	if t.BaseURL == "" {
		t.BaseURL = "http://127.0.0.1:8080"
	}
	t.UserID = expandEnv(strings.TrimSpace(t.UserID))
	if t.UserID == "" {
		t.UserID = "diaglite"
	}
	if t.TimeoutSeconds <= 0 {
		t.TimeoutSeconds = 300
	}
	if t.TimeoutSeconds > 1800 {
		t.TimeoutSeconds = 1800 // TMS 上限 1800s
	}
	t.ArtifactMD5X86 = strings.TrimSpace(expandEnv(t.ArtifactMD5X86))
	t.ArtifactMD5Arm = strings.TrimSpace(expandEnv(t.ArtifactMD5Arm))

	m := &c.Executor.Manage
	m.BaseURL = expandEnv(strings.TrimSpace(m.BaseURL))
	if m.BaseURL == "" {
		m.BaseURL = "http://127.0.0.1:18080"
	}
	m.Token = strings.TrimSpace(expandEnv(m.Token))
	if m.TimeoutSeconds <= 0 {
		m.TimeoutSeconds = 300
	}
	if m.TimeoutSeconds > 1800 {
		m.TimeoutSeconds = 1800 // 与 tms 后端一致的上限
	}
	switch strings.ToLower(strings.TrimSpace(m.WrapperFormat)) {
	case "", manage.WrapperFormatTarGz:
		m.WrapperFormat = manage.WrapperFormatTarGz // 默认：legacy TCP 通道 agent
	case manage.WrapperFormatRaw:
		m.WrapperFormat = manage.WrapperFormatRaw
	default:
		m.WrapperFormat = manage.WrapperFormatTarGz
	}
}

// ExecutorBackend 返回归一化后的执行后端名（"tms"、"manage" 或 "ansible"）。
func (c *Root) ExecutorBackend() string { return c.Executor.Backend }

// expandEnv 展开 ${VAR} 与 $VAR。未设置的环境变量展开为空串。
func expandEnv(s string) string {
	return os.Expand(s, os.Getenv)
}
