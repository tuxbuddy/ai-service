package diagagent

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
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
	// Cases 故障案例沉淀配置（#7）：db_path 命中（配置或 env）时，会话开始
	// 检索相似历史案例注入分析上下文，会话结束自动归档草稿。
	Cases CasesConfig `yaml:"cases"`
	Agent struct {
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
	// caseStore 案例库运行时对象（Load 时按 Cases 配置接线；nil = 案例能力
	// 关闭——不检索不归档，会话行为与 #7 之前完全一致）。非 yaml 字段。
	caseStore *incident.Store `yaml:"-"`
	// casesStatus/casesDriver/casesReason 案例库接线状态（#16 D2 可观测面：
	// 启动日志 WARN + 健康面/会话标注，杜绝静默关闭）。非 yaml 字段。
	casesStatus string `yaml:"-"`
	casesDriver string `yaml:"-"`
	casesReason string `yaml:"-"`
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

	// 案例库（#7）：DIAG_CASE_* 覆盖配置；空 = 案例能力关闭（#16 起显式
	// 告警 + cases_status=disabled，不静默）。DIAG_CASE_AUTO_ARCHIVE 覆盖归档开关（缺省开）。
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_DB_PATH")); env != "" {
		c.Cases.DBPath = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_DRIVER")); env != "" {
		c.Cases.Driver = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_DSN")); env != "" {
		c.Cases.DSN = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_HOST")); env != "" {
		c.Cases.Host = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_PORT")); env != "" {
		n, err := strconv.Atoi(env)
		if err != nil {
			return nil, fmt.Errorf("DIAG_CASE_PORT 非法: %q", env)
		}
		c.Cases.Port = n
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_USER")); env != "" {
		c.Cases.User = env
	}
	if env := os.Getenv("DIAG_CASE_PASSWORD"); env != "" {
		c.Cases.Password = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_DB_NAME")); env != "" {
		c.Cases.DBName = env
	}
	if env := strings.TrimSpace(os.Getenv("DIAG_CASE_AUTO_ARCHIVE")); env != "" {
		if v, err := strconv.ParseBool(env); err == nil {
			c.Cases.AutoArchive = &v
		}
	}
	if c.Cases.TopK != nil && *c.Cases.TopK < 0 {
		return nil, fmt.Errorf("cases.top_k 不能为负数: %d", *c.Cases.TopK)
	}
	if c.Cases.MaxChars <= 0 {
		c.Cases.MaxChars = 3000
	}
	c.initCases()
	return &c, nil
}

// initCases 按 Cases 配置接线案例库并记录运行时状态（#16）：
//   - 显式配置或主服务 DB_* 同源配置 → incident.Open（sqlite/mysql/postgres）；
//   - 未配置 → cases_status=disabled，启动 WARN 明确告知（不再静默关闭）；
//   - 解析/打开/迁移失败 → cases_status=error + WARN 原因，诊断会话本身不拖垮。
func (c *Root) initCases() {
	dbc, err := c.Cases.resolveDB()
	if err != nil {
		c.casesStatus = CasesStatusError
		c.casesReason = err.Error()
		log.Printf("WARNING: 案例库配置无效（相似案例检索与自动归档关闭）: cases_status=error: %v", err)
		return
	}
	if dbc == nil {
		c.casesStatus = CasesStatusDisabled
		c.casesReason = "未配置案例库（cases.db_path 或 cases.driver+dsn / 主服务 DB_* 环境变量均未设置）"
		log.Printf("WARNING: 案例库未启用（相似案例检索与自动归档关闭）: cases_status=disabled（%s）", c.casesReason)
		return
	}
	c.casesDriver = dbc.Driver
	st, err := incident.Open(dbc)
	if err != nil {
		c.casesStatus = CasesStatusError
		c.casesReason = err.Error()
		log.Printf("WARNING: 案例库打开失败（相似案例检索与自动归档关闭）: cases_status=error driver=%s: %v", dbc.Driver, err)
		return
	}
	c.caseStore = st
	c.casesStatus = CasesStatusEnabled
	c.casesReason = ""
	log.Printf("INFO: 案例库已启用: cases_status=enabled driver=%s", dbc.Driver)
}
