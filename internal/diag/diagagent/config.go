package diagagent

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Root diagagent 独立配置：仅依赖外部 LLM HTTP 与本机/远端 diaglite HTTP（含 RAG）。
type Root struct {
	// Listen HTTP 服务监听地址；非空时默认以服务模式启动（如 :8788）。CLI 单次诊断用 -ip/-q 覆盖。
	Listen string `yaml:"listen"`
	LLM    struct {
		BaseURL     string  `yaml:"base_url"`
		APIKey      string  `yaml:"api_key"`
		Model       string  `yaml:"model"`
		Temperature float64 `yaml:"temperature"`
		MaxTokens   int     `yaml:"max_tokens"`
		TimeoutSec  int     `yaml:"timeout_sec"`
		RetryTimes  int     `yaml:"retry_times"`
		RetryDelay  string  `yaml:"retry_delay"`
	} `yaml:"llm"`
	Diaglite struct {
		BaseURL string `yaml:"base_url"`
	} `yaml:"diaglite"`
	// Evidence 内核证据阶段配置（#5）：base_url 命中（配置或 env）时，
	// 会话开始前从 manage-service 拉取目标窗口内核证据注入 prompt。
	Evidence EvidenceConfig `yaml:"evidence"`
	Agent    struct {
		MaxRounds        int           `yaml:"max_rounds"`
		TaskPollInterval time.Duration `yaml:"task_poll_interval"`
		TaskTimeout      time.Duration `yaml:"task_timeout"`
		MaxOutputChars   int           `yaml:"max_output_chars"`
	} `yaml:"agent"`
	Server struct {
		DefaultSessionTimeout time.Duration `yaml:"default_session_timeout"`
	} `yaml:"server"`

	// EvidencePhase 证据阶段运行时对象（Load 时按 Evidence 配置接线；
	// nil = 阶段关闭）。非 yaml 字段，测试可直接注入。
	EvidencePhase *EvidencePhase `yaml:"-"`
}

func Load(path string) (*Root, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Root
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.LLM.Temperature == 0 {
		c.LLM.Temperature = 0.2
	}
	if c.LLM.MaxTokens == 0 {
		c.LLM.MaxTokens = 4096
	}
	if c.LLM.TimeoutSec == 0 {
		c.LLM.TimeoutSec = 180
	}
	if c.LLM.RetryTimes == 0 {
		c.LLM.RetryTimes = 2
	}
	if c.LLM.RetryDelay == "" {
		c.LLM.RetryDelay = "2s"
	}
	if c.Agent.MaxRounds == 0 {
		c.Agent.MaxRounds = 16
	}
	if c.Agent.TaskPollInterval == 0 {
		c.Agent.TaskPollInterval = 2 * time.Second
	}
	if c.Agent.TaskTimeout == 0 {
		c.Agent.TaskTimeout = 10 * time.Minute
	}
	if c.Agent.MaxOutputChars < 0 {
		return nil, fmt.Errorf("agent.max_output_chars 不能为负数: %d", c.Agent.MaxOutputChars)
	}
	if c.Agent.MaxOutputChars == 0 {
		c.Agent.MaxOutputChars = 16000
	}
	if c.Server.DefaultSessionTimeout == 0 {
		c.Server.DefaultSessionTimeout = 30 * time.Minute
	}
	if c.Diaglite.BaseURL == "" {
		c.Diaglite.BaseURL = "http://127.0.0.1:8787"
	}
	if env := strings.TrimSpace(os.Getenv("DIAGAGENT_LLM_API_KEY")); env != "" {
		c.LLM.APIKey = env
	}
	// 证据阶段 env 覆盖（与 chat 面工具同开关名）：DIAG_EVIDENCE_BASE_URL
	// 命中即启用；DIAG_EVIDENCE_TOKEN 可选。
	if env := strings.TrimSpace(os.Getenv("DIAG_EVIDENCE_BASE_URL")); env != "" {
		c.Evidence.BaseURL = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_EVIDENCE_TOKEN")); env != "" {
		c.Evidence.Token = env
	}
	// 证据阶段运行时接线：base_url 为空 = 阶段关闭（NewEvidencePhase 返回 nil）。
	c.EvidencePhase = NewEvidencePhase(c.Evidence, nil)
	return &c, nil
}
