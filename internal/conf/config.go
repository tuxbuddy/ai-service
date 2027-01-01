// Package conf 加载服务配置：YAML（oekit/core/config，etc/config.yaml 或 CONFIG_PATH）
// 提供默认底，env 覆盖 YAML，内置默认兜底。
package conf

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/core/config"
)

type Config struct {
	App      AppConfig
	Server   ServerConfig
	Database DatabaseConfig
	Redis    *RedisConfig
	Auth     AuthConfig
	LLM      LLMConfig
	// Embedding 向量化端点（知识库语义检索）；Model 空 = 关闭（纯 BM25）。
	Embedding       EmbeddingConfig
	Integration     IntegrationConfig
	Diag            DiagConfig
	Agent           AgentBehaviorConfig
	Permgate        PermgateConfig
	ShutdownTimeout time.Duration
	// CORSAllowOrigins 生产建议显式白名单；空 = ["*"]（仅开发）。
	CORSAllowOrigins []string
	// Tracing OTLP 导出；Endpoint 空 = 只装本地 provider。
	Tracing TracingConfig
	// Nacos Nacos 配置面接入（NACOS_CONFIG_*，缺省关闭 = 零行为变化）。
	// 连接参数只走环境变量（不接受 YAML/远程来源：远程不能改「从哪读配置」）。
	Nacos NacosConfig
}

// EmbeddingConfig OpenAI 兼容 /embeddings 端点配置。
// 默认复用 LLM 的 BaseURL/APIKey（同一网关），只需指定模型名即可启用。
type EmbeddingConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	TimeoutSec int
}

// Enabled 是否配置了可用的向量化模型。
func (c EmbeddingConfig) Enabled() bool {
	return strings.TrimSpace(c.Model) != "" && strings.TrimSpace(c.BaseURL) != ""
}

// AppConfig 应用标识（服务名 / 版本元数据）。
type AppConfig struct {
	Name    string
	Version string
}

type ServerConfig struct {
	Host         string
	Port         int
	Mode         string
	ReadTimeout  int
	WriteTimeout int
}

type DatabaseConfig struct {
	// Driver sqlite（缺省，单机零依赖）/ mysql / postgres。
	Driver   string
	Host     string
	Port     int
	User     string
	Password string
	// DBName sqlite 时为文件路径；mysql/postgres 为库名。
	DBName string
	DSN    string
}

// DSNPostgres 组装 postgres DSN。
func (c *DatabaseConfig) DSNPostgres() string {
	if c.DSN != "" {
		return c.DSN
	}
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		c.Host, c.Port, c.User, c.Password, c.DBName)
}

type RedisConfig struct {
	Addr     string
	Password string
	DB       int
}

type AuthConfig struct {
	// JWTSecret 本地 HS256 校验密钥；空 = 仅当 Provider 未提供上游密钥时告警。
	JWTSecret string
	// JWTAlgorithm HS256（缺省）| RS256（JWTSecret 为 PEM 公钥）。
	JWTAlgorithm string
	Issuer       string
	// Audience 可选 aud 校验；空 = 不校验。
	Audience string
	// LeewaySeconds 时钟偏移容忍；缺省 30。
	LeewaySeconds int
	// PassPaths 免鉴权路径（精确匹配）；健康检查默认在内。
	PassPaths []string
	// JWTHeadKey 把验证过的用户 JWT 转发上游时使用的头名；缺省 Authorization。
	JWTHeadKey string
	// AuthMethods 鉴权方式（CSV）：jwt（默认）、pass（信任网关 HMAC 头）。
	AuthMethods []string
	// PassSignSecret pass 方式的 HMAC-SHA256 签名密钥（对 "{User}:{UserID}"）；
	// pass 启用但密钥为空时拒绝 pass 请求（fail-closed）。
	PassSignSecret string
}

// LLMConfig OpenAI 兼容推理服务；BaseURL 为空时对话接口返回未配置错误。
type LLMConfig struct {
	// Name 注册名（models 列表 id）；缺省 default。
	Name string
	// Provider 仅作展示（openai/glm/deepseek/…）。
	Provider     string
	DisplayName  string
	Description  string
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string
	// DeepThink models 列表的 deep_think 标记。
	DeepThink bool
	// TimeoutSec 单次上游请求超时；缺省 300（SSE 长流）。
	TimeoutSec int
	// MaxToolHops 单轮对话最多工具调用往返数（roundguard MaxRounds）；缺省 16。
	MaxToolHops int
	// MaxToolCalls 工具调用总数上限（roundguard MaxToolCalls）；0 = 不限。
	MaxToolCalls int
	// ForceFinalPrompt 额度耗尽的强制收尾提示词；空 = 引擎缺省文案。
	ForceFinalPrompt string
	// Temperature 缺省 0.7。
	Temperature float64
	// MaxTokens 每次补全上限；0 = 上游默认。
	MaxTokens int
	// ExtraYAML 额外 LLM 段（YAML 数组，与默认 provider 合并注册）。
	ExtraYAML string
}

// IntegrationConfig 可选外部集成；Host/BaseURL 为空 = 该集成关闭，运行时不拨号。
type IntegrationConfig struct {
	// Manager 管控面（manage-service / 旧系统控制面 语义 REST）。启用 manage_* 工具。
	ManagerBaseURL string
	ManagerToken   string
	// MsgETL 时序指标旁路（legacy /trpc.manage.msg_etl.Metrics/*）。启用 manage_metrics_* 工具。
	MsgETLBaseURL string
	// PermissionProvider 上游密钥解析（query_jwt_secret）；空 = 使用本地 JWTSecret。
	PermissionProviderURL string
}

// DiagConfig 监控诊断（diaglite 任务网关 + diagagent 多轮诊断）。
// DiagagentBaseURL 为空时 diag 工具组不注册。
type DiagConfig struct {
	DiagliteBaseURL  string
	DiagagentBaseURL string
	// AuthHeader 可选，如 "Authorization: Bearer xxx"。
	AuthHeader string
	// DefaultSessionTimeoutSec diagagent 会话默认等待上限；缺省 1800。
	DefaultSessionTimeoutSec int
	// PollIntervalSec 轮询间隔；缺省 5。
	PollIntervalSec float64
	// RequestTimeoutSec HTTP 请求超时；缺省 15。
	RequestTimeoutSec int
}

// AgentBehaviorConfig 服务侧行为参数。
// PermgateConfig 工具调用许可判定（guardx/permgate 判据单源）：
// 谁在什么模式下对什么输入得到 allow/ask/deny——15 段优先级状态机
// （顺序踩坑固化，勿调换）。
//
// 零值语义（issue #10 收敛，fail closed）：未配置任何键（Mode 缺省
// default 且名单/规则/subject_keys 全空）时**不再默认放行**——按工具风险级
// 收敛（tools.EffectiveRisk 单源）：RiskLow 放行、高危/未声明走审批、
// NeedsConfirm 恒问。想要"默认放行"必须显式配置：PERMGATE_MODE=yolo
// （直通，压不过 NeedsConfirm 与黑名单）或 PERMGATE_ALLOWED_TOOLS 逐个
// 加白。显式配置了名单/规则/非 default 模式的行为与收敛前一致。
type PermgateConfig struct {
	// Mode 会话模式：default / readonly / yolo（词表见 permgate.Mode）。
	Mode string
	// AllowedTools 配置级白名单（break-glass：压过只读档与 project ask，
	// 压不过 disallowed）。
	AllowedTools []string
	// DisallowedTools 配置级黑名单（压过 yolo、确认段与白名单）。
	DisallowedTools []string
	// SubjectKeys 内容匹配字段清单（工具输入 schema 的字段名）。
	// 清单外字段是匹配盲区——内容级规则对它们静默失配（fail-loud 出口）。
	SubjectKeys []string
	// Rules 三档规则集（tool + content 两字段；content 支持
	// 精确 / "prefix:*" 前缀 / "*" 通配，三形态不可混用）。
	Rules PermgateRulesConfig
}

// PermgateRulesConfig 三档规则集。
type PermgateRulesConfig struct {
	Allow []PermgateRuleConfig
	Ask   []PermgateRuleConfig
	Deny  []PermgateRuleConfig
}

// PermgateRuleConfig 单条规则：ToolName + Content（空 content = 该工具全部调用）。
type PermgateRuleConfig struct {
	Tool    string `yaml:"tool"`
	Content string `yaml:"content,omitempty"`
}

type AgentBehaviorConfig struct {
	// SuggestedQuestions 建议问题列表（YAML/env CSV）。
	SuggestedQuestions []string
	// SkillDirectories 额外技能目录。
	SkillDirectories []string
	// MCPConfigFile Claude Desktop 兼容 mcp.json 路径；空 = 配置目录旁 mcp.json。
	MCPConfigFile string
	// ReloadIntervalSec 配置热加载轮询间隔；0 = 关闭；缺省 60。
	ReloadIntervalSec int
	// SessionSummary 启用后台会话摘要生成；缺省 true。
	SessionSummary bool
	// KeepAliveIntervalSec SSE 保活注释间隔；缺省 15。
	KeepAliveIntervalSec int
	// ContextWindowTurns 历史滚动窗口（问答轮数；textx/conversation.Split）。
	// 0 = 不限（兼容旧行为）；正数时更早轮次压缩为前缀摘要注入。
	ContextWindowTurns int
	// ContextBudgetTokens 会话段 token 预算（textx/budget 分段计量）；
	// 0 = 关闭预算裁剪（回退轮数窗口/不限）。
	ContextBudgetTokens int
	// SessionDeadlineSec 会话级墙钟（goagent-kernel/deadline 锚点语义：
	// 首轮认领写锚点，续跑沿用余量，到点 timed_out 收敛 deny-by-default）。
	// 0 = 无会话级时限。
	SessionDeadlineSec int
	// DrainBudgetSec 停机排水预算（oekit/concurrency/drain；默认 10s）。
	DrainBudgetSec int
	// CorpusDir 本地知识库语料目录（.md/.txt/.yaml）；缺省 corpus，不存在则关闭检索。
	CorpusDir string
	// AttachmentDir 聊天附件落盘目录；缺省 data/attachments。
	AttachmentDir string
	// SpillDir 超预算工具结果的溢出存档目录（textx/spill：清除时落档、
	// manage_read_spill 分页取回）；缺省 data/spill（env 空值会回落缺省）。
	SpillDir string
	// CaseRetentionDays 故障案例保留天数（诊断结论留存，TuxBuddy#12 ≥180 天）；
	// 缺省 180，低于 180 的配置在 incident.RetentionDays 按下限夹紧。
	// CASE_RETENTION_DAYS 覆盖。
	CaseRetentionDays int
	// Engine 回合编排引擎：runtime（缺省，goagent-runtime/agentloop 驱动）|
	// legacy（自维护 runLoop，一个发布周期内的回退面）。
	// CHAT_ENGINE 覆盖；词表外取值 Load 即 fail-fast——静默回落会让
	// 「排障时切了引擎」变成查无此据的猜测。
	Engine string
}

// chatEngines 回合编排引擎词表（Load 校验单源）。
var chatEngines = map[string]bool{"runtime": true, "legacy": true}

// ChatEngineValid 判引擎词形是否在词表内（空串 = 缺省 runtime）。
func ChatEngineValid(engine string) bool {
	return engine == "" || chatEngines[engine]
}

type TracingConfig struct {
	Endpoint   string
	Protocol   string
	Insecure   bool
	SampleRate float64
}

// Load 读取并校验配置；env 覆盖 YAML（12-factor）。
// CONFIG_PATH 指向的 YAML 作为本地开发底，环境变量始终优先（core/config ApplyEnvOverlay 口径）。
// GlobalConfig 供 CLI/测试/框架读取（Init 后有效）。
var GlobalConfig *Config

// Init 兼容入口：可选 config 路径，成功后写入 GlobalConfig。
func Init(configPaths ...string) error {
	if len(configPaths) > 0 && configPaths[0] != "" {
		_ = os.Setenv("CONFIG_PATH", configPaths[0])
	}
	cfg, err := Load()
	if err != nil {
		return err
	}
	GlobalConfig = cfg
	return nil
}

// anyConfigFileExists 报告 oekit LoadBootstrap 的候选文件是否存在：
// etc/config.yaml 优先，其次 etc/config-{env}.yaml。用于区分「候选全部缺失
// （可选，纯 env 启动）」与「存在但内容非法（启动即失败）」。
func anyConfigFileExists(env string) bool {
	for _, p := range []string{"etc/config.yaml", "etc/config-" + env + ".yaml"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// loadFileConfig 读取 YAML 配置：CONFIG_PATH 显式路径走 oekit config.LoadFile；
// 未设置时按 CONFIG_ENV（缺省 local）走 oekit config.LoadBootstrap（etc/config.yaml
// 或 etc/config-{env}.yaml，自带 ${VAR}/${VAR:default} 展开）。
// 显式 CONFIG_PATH 指向的文件缺失/不可读直接报错（fail-fast，issue #23）：
// 挂载错误、路径拼写错误静默降级成纯 env 启动，配置问题会延迟成大故障。
// 未设置 CONFIG_PATH 时的约定路径（etc/）仍允许缺省（纯 env 部署）。
// 两条路径均开严格解码（WithStrict，issue #29）：未知键直接拒载并给出该层
// 合法键清单与近似拼写建议——拼写错误（如 max_tool_hop）不再静默忽略。
// 历史遗留死键（auth.token_ttl_hours / integration.im_gateway_base_url /
// integration.permission_token）已随本变更删除：它们从未有运行时语义，
// 配置里残留会导致严格模式拒载，删掉即可（见 etc/config.yaml.example）。
func loadFileConfig() (fileConfig, error) {
	var fileCfg fileConfig
	if path := config.Get("CONFIG_PATH"); path != "" {
		// 直接交给 LoadFile：读不到（不存在/无权限/是目录）原样报错带路径。
		if err := config.LoadFile(path, &fileCfg, config.WithStrict()); err != nil {
			return fileConfig{}, fmt.Errorf("load config file %s: %w", path, err)
		}
		return fileCfg, nil
	}
	env := strings.TrimSpace(config.Get("CONFIG_ENV"))
	if env == "" {
		env = "local"
	}
	loaded, err := config.LoadBootstrap[fileConfig](env, config.WithStrict())
	if err != nil {
		if !anyConfigFileExists(env) {
			return fileCfg, nil
		}
		return fileConfig{}, fmt.Errorf("load config file etc/config.yaml or etc/config-%s.yaml: %w", env, err)
	}
	return *loaded, nil
}

func Load() (*Config, error) {
	fileCfg, err := loadFileConfig()
	if err != nil {
		return nil, err
	}
	fileDefaults := defaultFileDefaults()
	applyFileDefaults(&fileDefaults, &fileCfg)

	cfg := &Config{
		App: AppConfig{
			Name:    config.GetStringWithDefault("APP_NAME", fileDefaults.appName),
			Version: config.GetStringWithDefault("APP_VERSION", fileDefaults.appVersion),
		},
		Server: ServerConfig{
			Host: config.GetStringWithDefault("SERVER_HOST", fileDefaults.serverHost),
			Port: config.GetIntWithDefault("SERVER_PORT", fileDefaults.serverPort),
			Mode: config.GetStringWithDefault("SERVER_MODE", fileDefaults.serverMode),
			// 写超时 0 = 不限制：SSE 对话流可能长时间静默。
			ReadTimeout:  config.GetIntWithDefault("SERVER_READ_TIMEOUT", fileDefaults.serverReadTimeout),
			WriteTimeout: config.GetIntWithDefault("SERVER_WRITE_TIMEOUT", fileDefaults.serverWriteTimeout),
		},
		Database: DatabaseConfig{
			Driver:   config.GetStringWithDefault("DB_DRIVER", fileDefaults.dbDriver),
			Host:     config.GetStringWithDefault("DB_HOST", fileDefaults.dbHost),
			Port:     config.GetIntWithDefault("DB_PORT", fileDefaults.dbPort),
			User:     config.GetStringWithDefault("DB_USER", fileDefaults.dbUser),
			Password: config.GetStringWithDefault("DB_PASSWORD", fileDefaults.dbPassword),
			DBName:   config.GetStringWithDefault("DB_NAME", fileDefaults.dbName),
			DSN:      config.GetStringWithDefault("DB_DSN", fileDefaults.dbDSN),
		},
		Auth: AuthConfig{
			JWTSecret:      config.GetStringWithDefault("AUTH_JWT_SECRET", fileDefaults.authJWTSecret),
			JWTAlgorithm:   config.GetStringWithDefault("AUTH_JWT_ALGORITHM", fileDefaults.authJWTAlgorithm),
			Issuer:         config.GetStringWithDefault("AUTH_ISSUER", fileDefaults.authIssuer),
			Audience:       config.GetStringWithDefault("AUTH_JWT_AUDIENCE", fileDefaults.authAudience),
			LeewaySeconds:  config.GetIntWithDefault("AUTH_LEEWAY_SECONDS", fileDefaults.authLeewaySeconds),
			JWTHeadKey:     config.GetStringWithDefault("AUTH_JWT_HEAD_KEY", fileDefaults.authJWTHeadKey),
			AuthMethods:    envCSVOrFile("AUTH_METHODS", fileDefaults.authMethods),
			PassSignSecret: config.GetStringWithDefault("PASS_SIGN_SECRET", fileDefaults.authPassSignSecret),
		},
		Embedding: EmbeddingConfig{
			// BaseURL/APIKey 缺省复用 LLM（同一网关）；Model 必须显式配置才启用。
			BaseURL:    "",
			Model:      "",
			TimeoutSec: fileDefaults.embeddingTimeoutSec,
		},
		LLM: LLMConfig{
			Name:             config.GetStringWithDefault("LLM_NAME", fileDefaults.llmName),
			Provider:         config.GetStringWithDefault("LLM_PROVIDER", fileDefaults.llmProvider),
			DisplayName:      config.GetStringWithDefault("LLM_DISPLAY_NAME", fileDefaults.llmDisplayName),
			Description:      config.GetStringWithDefault("LLM_DESCRIPTION", fileDefaults.llmDescription),
			BaseURL:          strings.TrimRight(config.GetStringWithDefault("LLM_BASE_URL", fileDefaults.llmBaseURL), "/"),
			APIKey:           config.GetStringWithDefault("LLM_API_KEY", fileDefaults.llmAPIKey),
			Model:            config.GetStringWithDefault("LLM_MODEL", fileDefaults.llmModel),
			SystemPrompt:     config.GetStringWithDefault("LLM_SYSTEM_PROMPT", fileDefaults.llmSystemPrompt),
			DeepThink:        boolWithDefault("LLM_DEEP_THINK", fileDefaults.llmDeepThink),
			TimeoutSec:       config.GetIntWithDefault("LLM_TIMEOUT_SEC", fileDefaults.llmTimeoutSec),
			MaxToolHops:      config.GetIntWithDefault("LLM_MAX_TOOL_HOPS", fileDefaults.llmMaxToolHops),
			MaxToolCalls:     config.GetIntWithDefault("LLM_MAX_TOOL_CALLS", fileDefaults.llmMaxToolCalls),
			ForceFinalPrompt: config.GetStringWithDefault("LLM_FORCE_FINAL_PROMPT", fileDefaults.llmForceFinalPrompt),
			Temperature:      floatWithDefault("LLM_TEMPERATURE", fileDefaults.llmTemperature),
			MaxTokens:        config.GetIntWithDefault("LLM_MAX_TOKENS", fileDefaults.llmMaxTokens),
			ExtraYAML:        config.GetStringWithDefault("LLM_EXTRA_YAML", fileDefaults.llmExtraYAML),
		},
		Integration: IntegrationConfig{
			ManagerBaseURL:        strings.TrimRight(config.GetStringWithDefault("MANAGER_BASE_URL", fileDefaults.integrationManagerBaseURL), "/"),
			ManagerToken:          config.GetStringWithDefault("MANAGER_TOKEN", fileDefaults.integrationManagerToken),
			MsgETLBaseURL:         strings.TrimRight(config.GetStringWithDefault("MSG_ETL_BASE_URL", fileDefaults.integrationMsgETLBaseURL), "/"),
			PermissionProviderURL: strings.TrimRight(config.GetStringWithDefault("PERMISSION_PROVIDER_URL", fileDefaults.integrationPermissionProviderURL), "/"),
		},
		Diag: DiagConfig{
			DiagliteBaseURL:          strings.TrimRight(config.GetStringWithDefault("DIAGLITE_BASE_URL", fileDefaults.diagDiagliteBaseURL), "/"),
			DiagagentBaseURL:         strings.TrimRight(config.GetStringWithDefault("DIAGAGENT_BASE_URL", fileDefaults.diagDiagagentBaseURL), "/"),
			AuthHeader:               config.GetStringWithDefault("DIAG_AUTH_HEADER", fileDefaults.diagAuthHeader),
			DefaultSessionTimeoutSec: config.GetIntWithDefault("DIAG_DEFAULT_SESSION_TIMEOUT", fileDefaults.diagDefaultSessionTimeoutSec),
			PollIntervalSec:          floatWithDefault("DIAG_POLL_INTERVAL_SECONDS", fileDefaults.diagPollIntervalSec),
			RequestTimeoutSec:        config.GetIntWithDefault("DIAG_REQUEST_TIMEOUT_SECONDS", fileDefaults.diagRequestTimeoutSec),
		},
		Agent: AgentBehaviorConfig{
			SuggestedQuestions:   envCSVOrFile("AGENT_SUGGESTED_QUESTIONS", fileDefaults.agentSuggestedQuestions),
			SkillDirectories:     envCSVOrFile("AGENT_SKILL_DIRECTORIES", fileDefaults.agentSkillDirectories),
			MCPConfigFile:        config.GetStringWithDefault("AGENT_MCP_CONFIG_FILE", fileDefaults.agentMCPConfigFile),
			ReloadIntervalSec:    config.GetIntWithDefault("AGENT_RELOAD_INTERVAL_SEC", fileDefaults.agentReloadIntervalSec),
			SessionSummary:       boolWithDefault("AGENT_SESSION_SUMMARY", fileDefaults.agentSessionSummary),
			KeepAliveIntervalSec: config.GetIntWithDefault("AGENT_KEEPALIVE_INTERVAL_SEC", fileDefaults.agentKeepAliveIntervalSec),
			ContextWindowTurns:   config.GetIntWithDefault("CONTEXT_WINDOW_TURNS", fileDefaults.agentContextWindowTurns),
			ContextBudgetTokens:  config.GetIntWithDefault("CONTEXT_BUDGET_TOKENS", fileDefaults.agentContextBudgetTokens),
			SessionDeadlineSec:   config.GetIntWithDefault("SESSION_DEADLINE_SEC", fileDefaults.agentSessionDeadlineSec),
			DrainBudgetSec:       config.GetIntWithDefault("DRAIN_BUDGET_SEC", fileDefaults.agentDrainBudgetSec),
			CorpusDir:            config.GetStringWithDefault("AGENT_CORPUS_DIR", fileDefaults.agentCorpusDir),
			AttachmentDir:        config.GetStringWithDefault("AGENT_ATTACHMENT_DIR", fileDefaults.agentAttachmentDir),
			SpillDir:             config.GetStringWithDefault("AGENT_SPILL_DIR", fileDefaults.agentSpillDir),
			// 案例保留期（#7 判据 3）：诊断结论 ≥180 天；下限夹紧在 incident 包单源。
			CaseRetentionDays: config.GetIntWithDefault("CASE_RETENTION_DAYS", fileDefaults.caseRetentionDays),
			// 回合编排引擎（#3）：缺省 runtime（agentloop 收敛形态）；legacy 为回退面。
			Engine: config.GetStringWithDefault("CHAT_ENGINE", fileDefaults.agentEngine),
		},
		ShutdownTimeout:  time.Duration(config.GetIntWithDefault("SHUTDOWN_TIMEOUT_SEC", fileDefaults.shutdownTimeoutSec)) * time.Second,
		CORSAllowOrigins: envCSVOrFile("CORS_ALLOW_ORIGINS", fileDefaults.corsAllowOrigins),
		Tracing: TracingConfig{
			Endpoint:   config.GetStringWithDefault("TRACING_ENDPOINT", fileDefaults.tracingEndpoint),
			Protocol:   config.GetStringWithDefault("TRACING_PROTOCOL", fileDefaults.tracingProtocol),
			Insecure:   fileDefaults.tracingInsecure,
			SampleRate: fileDefaults.tracingSampleRate,
		},
	}

	// Tracing 可覆盖项：core/config 无 bool/float 带默认值变体，显式读。
	if v, ok := config.GetBool("TRACING_INSECURE"); ok {
		cfg.Tracing.Insecure = v
	}
	if v, ok := config.GetInt("TRACING_SAMPLE_RATE_PCT"); ok && v > 0 {
		cfg.Tracing.SampleRate = float64(v) / 100.0
	}
	if v := config.Get("TRACING_SAMPLE_RATE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			cfg.Tracing.SampleRate = f
		}
	}

	// permgate 许可判定配置（env CSV + PERMGATE_MODE；规则集走 YAML CONFIG_PATH）。
	// 零值 = fail closed（按工具风险级放行/审批，不默认放行——issue #10）；
	// 显式值（yolo / 白名单 / 黑名单 / 规则）按值判定，见 PermgateConfig 注释。
	cfg.Permgate = PermgateConfig{
		Mode:            config.GetStringWithDefault("PERMGATE_MODE", fileDefaults.permgateMode),
		AllowedTools:    envCSVOrFile("PERMGATE_ALLOWED_TOOLS", fileDefaults.permgateAllowedTools),
		DisallowedTools: envCSVOrFile("PERMGATE_DISALLOWED_TOOLS", fileDefaults.permgateDisallowedTools),
		SubjectKeys:     envCSVOrFile("PERMGATE_SUBJECT_KEYS", fileDefaults.permgateSubjectKeys),
		Rules:           fileDefaults.permgateRules,
	}

	// Redis 可选：ENABLE_REDIS=true 且 REDIS_ADDR 非空才启用；YAML redis 段
	// 可提供地址/密码/DB 默认值并隐含开启（显式 ENABLE_REDIS=false 仍可关闭）。
	redisAddr := config.GetStringWithDefault("REDIS_ADDR", fileDefaults.redisAddr)
	enabledRedis := fileDefaults.redisEnabled
	if v, ok := config.GetBool("ENABLE_REDIS"); ok {
		enabledRedis = v
	}
	if enabledRedis && redisAddr != "" {
		cfg.Redis = &RedisConfig{
			Addr:     redisAddr,
			Password: config.GetStringWithDefault("REDIS_PASSWORD", fileDefaults.redisPassword),
			DB:       config.GetIntWithDefault("REDIS_DB", fileDefaults.redisDB),
		}
	}

	// 免鉴权路径：默认健康检查，可 CSV/YAML 追加。
	cfg.Auth.PassPaths = []string{"/healthz", "/readyz", "/version", "/status", "/metrics"}
	for _, p := range envCSVOrFile("AUTH_PASS_PATHS", fileDefaults.authPassPaths) {
		cfg.Auth.PassPaths = append(cfg.Auth.PassPaths, p)
	}

	if cfg.Agent.Engine == "" {
		cfg.Agent.Engine = "runtime"
	}
	if err := Validate(cfg); err != nil {
		return nil, err
	}

	// 向量化端点：默认复用 LLM 的 BaseURL/APIKey（同一网关），只要求显式给模型名。
	cfg.Embedding.BaseURL = strings.TrimRight(
		config.GetStringWithDefault("EMBEDDING_BASE_URL", firstNonEmpty(fileDefaults.embeddingBaseURL, cfg.LLM.BaseURL)), "/")
	cfg.Embedding.APIKey = config.GetStringWithDefault("EMBEDDING_API_KEY", firstNonEmpty(fileDefaults.embeddingAPIKey, cfg.LLM.APIKey))
	cfg.Embedding.Model = strings.TrimSpace(config.GetStringWithDefault("EMBEDDING_MODEL", fileDefaults.embeddingModel))
	cfg.Embedding.TimeoutSec = config.GetIntWithDefault("EMBEDDING_TIMEOUT_SEC", fileDefaults.embeddingTimeoutSec)

	// Nacos 配置面接入参数（只走环境变量）与接入面校验。
	cfg.Nacos = loadNacosConfig(cfg.App.Name, cfg.Server.Mode)
	if err := cfg.Nacos.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Validate 对配置做完整性校验：Load 末尾与 Nacos 首读合并后的快照同口径
// （远程把 release 模式必需项改坏时，调用方据此整份拒绝、回落本地配置）。
func Validate(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.Server.Mode == "release" && cfg.Auth.JWTSecret == "" && cfg.Integration.PermissionProviderURL == "" {
		return fmt.Errorf("AUTH_JWT_SECRET or PERMISSION_PROVIDER_URL is required in release mode")
	}
	// 回合编排引擎词表校验（#3）：词表外取值 fail-fast，不静默回落。
	if !ChatEngineValid(cfg.Agent.Engine) {
		return fmt.Errorf("CHAT_ENGINE must be runtime or legacy, got %q", cfg.Agent.Engine)
	}
	return nil
}

// fileConfig 是 etc/config*.yaml 的结构（仅作 env 缺省底）。
type fileConfig struct {
	App struct {
		Name    string `yaml:"name"`
		Version string `yaml:"version"`
	} `yaml:"app"`
	Server struct {
		Host         string `yaml:"host"`
		Port         int    `yaml:"port"`
		Mode         string `yaml:"mode"`
		ReadTimeout  int    `yaml:"read_timeout"`
		WriteTimeout int    `yaml:"write_timeout"`
	} `yaml:"server"`
	Database struct {
		Driver   string `yaml:"driver"`
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
		DBName   string `yaml:"db_name"`
		DSN      string `yaml:"dsn"`
	} `yaml:"database"`
	Redis *struct {
		Addr     string `yaml:"addr"`
		Password string `yaml:"password"`
		DB       *int   `yaml:"db"`
	} `yaml:"redis"`
	Auth struct {
		JWTSecret      string   `yaml:"jwt_secret"`
		JWTAlgorithm   string   `yaml:"jwt_algorithm"`
		Issuer         string   `yaml:"issuer"`
		Audience       string   `yaml:"audience"`
		LeewaySeconds  int      `yaml:"leeway_seconds"`
		PassPaths      []string `yaml:"pass_paths"`
		JWTHeadKey     string   `yaml:"jwt_head_key"`
		AuthMethods    []string `yaml:"auth_methods"`
		PassSignSecret string   `yaml:"pass_sign_secret"`
	} `yaml:"auth"`
	Embedding struct {
		BaseURL    string `yaml:"base_url"`
		APIKey     string `yaml:"api_key"`
		Model      string `yaml:"model"`
		TimeoutSec int    `yaml:"timeout_sec"`
	} `yaml:"embedding"`
	LLM struct {
		Name             string   `yaml:"name"`
		Provider         string   `yaml:"provider"`
		DisplayName      string   `yaml:"display_name"`
		Description      string   `yaml:"description"`
		BaseURL          string   `yaml:"base_url"`
		APIKey           string   `yaml:"api_key"`
		Model            string   `yaml:"model"`
		SystemPrompt     string   `yaml:"system_prompt"`
		DeepThink        *bool    `yaml:"deep_think"`
		TimeoutSec       int      `yaml:"timeout_sec"`
		MaxToolHops      int      `yaml:"max_tool_hops"`
		MaxToolCalls     int      `yaml:"max_tool_calls"`
		ForceFinalPrompt string   `yaml:"force_final_prompt"`
		Temperature      *float64 `yaml:"temperature"`
		MaxTokens        int      `yaml:"max_tokens"`
		ExtraYAML        string   `yaml:"extra_yaml"`
	} `yaml:"llm"`
	Integration struct {
		ManagerBaseURL        string `yaml:"manager_base_url"`
		ManagerToken          string `yaml:"manager_token"`
		DiagliteBaseURL       string `yaml:"diaglite_base_url"`
		DiagagentBaseURL      string `yaml:"diagagent_base_url"`
		DiagAuthToken         string `yaml:"diag_auth_token"`
		DiagAuthHeader        string `yaml:"diag_auth_header"`
		MsgETLBaseURL         string `yaml:"msg_etl_base_url"`
		PermissionProviderURL string `yaml:"permission_provider_url"`
	} `yaml:"integration"`
	Diag struct {
		DiagliteBaseURL          string  `yaml:"diaglite_base_url"`
		DiagagentBaseURL         string  `yaml:"diagagent_base_url"`
		AuthHeader               string  `yaml:"auth_header"`
		DefaultSessionTimeoutSec int     `yaml:"default_session_timeout_sec"`
		PollIntervalSec          float64 `yaml:"poll_interval_sec"`
		RequestTimeoutSec        int     `yaml:"request_timeout_sec"`
	} `yaml:"diag"`
	Agent struct {
		SuggestedQuestions   []string `yaml:"suggested_questions"`
		SkillDirectories     []string `yaml:"skill_directories"`
		MCPConfigFile        string   `yaml:"mcp_config_file"`
		ReloadIntervalSec    int      `yaml:"reload_interval_sec"`
		SessionSummary       *bool    `yaml:"session_summary"`
		KeepAliveIntervalSec int      `yaml:"keepalive_interval_sec"`
		ContextWindowTurns   int      `yaml:"context_window_turns"`
		ContextBudgetTokens  int      `yaml:"context_budget_tokens"`
		SessionDeadlineSec   int      `yaml:"session_deadline_sec"`
		DrainBudgetSec       int      `yaml:"drain_budget_sec"`
		CorpusDir            string   `yaml:"corpus_dir"`
		AttachmentDir        string   `yaml:"attachment_dir"`
		SpillDir             string   `yaml:"spill_dir"`
		CaseRetentionDays    int      `yaml:"case_retention_days"`
		Engine               string   `yaml:"engine"`
	} `yaml:"agent"`
	Permgate struct {
		Mode            string   `yaml:"mode"`
		AllowedTools    []string `yaml:"allowed_tools"`
		DisallowedTools []string `yaml:"disallowed_tools"`
		SubjectKeys     []string `yaml:"subject_keys"`
		Rules           struct {
			Allow []PermgateRuleConfig `yaml:"allow"`
			Ask   []PermgateRuleConfig `yaml:"ask"`
			Deny  []PermgateRuleConfig `yaml:"deny"`
		} `yaml:"rules"`
	} `yaml:"permgate"`
	ShutdownTimeoutSec *int     `yaml:"shutdown_timeout_sec"`
	CORSAllowOrigins   []string `yaml:"cors_allow_origins"`
	Tracing            struct {
		Endpoint   string   `yaml:"endpoint"`
		Protocol   string   `yaml:"protocol"`
		Insecure   *bool    `yaml:"insecure"`
		SampleRate *float64 `yaml:"sample_rate"`
	} `yaml:"tracing"`
}

// fileConfigDefaults 承载 YAML 解析出的默认底（env 命中仍优先）。
type fileConfigDefaults struct {
	appName    string
	appVersion string

	serverHost         string
	serverPort         int
	serverMode         string
	serverReadTimeout  int
	serverWriteTimeout int

	dbDriver   string
	dbHost     string
	dbPort     int
	dbUser     string
	dbPassword string
	dbName     string
	dbDSN      string

	redisEnabled  bool
	redisAddr     string
	redisPassword string
	redisDB       int

	authJWTSecret      string
	authJWTAlgorithm   string
	authIssuer         string
	authAudience       string
	authLeewaySeconds  int
	authPassPaths      []string
	authJWTHeadKey     string
	authMethods        []string
	authPassSignSecret string

	embeddingBaseURL    string
	embeddingAPIKey     string
	embeddingModel      string
	embeddingTimeoutSec int

	llmName             string
	llmProvider         string
	llmDisplayName      string
	llmDescription      string
	llmBaseURL          string
	llmAPIKey           string
	llmModel            string
	llmSystemPrompt     string
	llmDeepThink        bool
	llmTimeoutSec       int
	llmMaxToolHops      int
	llmMaxToolCalls     int
	llmForceFinalPrompt string
	llmTemperature      float64
	llmMaxTokens        int
	llmExtraYAML        string

	integrationManagerBaseURL        string
	integrationManagerToken          string
	integrationMsgETLBaseURL         string
	integrationPermissionProviderURL string

	diagDiagliteBaseURL          string
	diagDiagagentBaseURL         string
	diagAuthHeader               string
	diagDefaultSessionTimeoutSec int
	diagPollIntervalSec          float64
	diagRequestTimeoutSec        int

	agentSuggestedQuestions   []string
	agentSkillDirectories     []string
	agentMCPConfigFile        string
	agentReloadIntervalSec    int
	agentSessionSummary       bool
	agentKeepAliveIntervalSec int
	agentContextWindowTurns   int
	agentContextBudgetTokens  int
	agentSessionDeadlineSec   int
	agentDrainBudgetSec       int
	agentCorpusDir            string
	agentAttachmentDir        string
	agentSpillDir             string
	caseRetentionDays         int
	agentEngine               string

	permgateMode            string
	permgateAllowedTools    []string
	permgateDisallowedTools []string
	permgateSubjectKeys     []string
	permgateRules           PermgateRulesConfig

	shutdownTimeoutSec int
	corsAllowOrigins   []string

	tracingEndpoint   string
	tracingProtocol   string
	tracingInsecure   bool
	tracingSampleRate float64
}

// defaultFileDefaults 无 YAML（或 YAML 未覆盖）时的内置默认值。
func defaultFileDefaults() fileConfigDefaults {
	return fileConfigDefaults{
		appName:                      "ai-service",
		appVersion:                   "0.1.0",
		serverHost:                   "0.0.0.0",
		serverPort:                   8080,
		serverMode:                   "debug",
		serverReadTimeout:            120,
		serverWriteTimeout:           0,
		dbDriver:                     "sqlite",
		dbHost:                       "127.0.0.1",
		dbPort:                       3306,
		dbUser:                       "ai",
		dbName:                       "data/ai-service.db",
		redisDB:                      1,
		authJWTAlgorithm:             "HS256",
		authLeewaySeconds:            30,
		authJWTHeadKey:               "Authorization",
		embeddingTimeoutSec:          20,
		llmName:                      "default",
		llmProvider:                  "openai",
		llmDisplayName:               "Default LLM",
		llmDescription:               "OpenAI-compatible chat model",
		llmTimeoutSec:                300,
		llmMaxToolHops:               16,
		llmTemperature:               0.7,
		diagDefaultSessionTimeoutSec: 1800,
		diagPollIntervalSec:          5.0,
		diagRequestTimeoutSec:        15,
		agentReloadIntervalSec:       60,
		agentSessionSummary:          true,
		agentKeepAliveIntervalSec:    15,
		agentSessionDeadlineSec:      1800,
		agentDrainBudgetSec:          10,
		agentCorpusDir:               "corpus",
		agentAttachmentDir:           "data/attachments",
		agentSpillDir:                "data/spill",
		caseRetentionDays:            180,
		agentEngine:                  "runtime",
		permgateMode:                 "default",
		shutdownTimeoutSec:           10,
		tracingProtocol:              "grpc",
		tracingInsecure:              true,
		tracingSampleRate:            1.0,
	}
}

// applyFileDefaults 把 YAML 显式提供的值填入默认底；未提供的键保留内置默认。
func applyFileDefaults(fd *fileConfigDefaults, f *fileConfig) {
	if f.App.Name != "" {
		fd.appName = f.App.Name
	}
	if f.App.Version != "" {
		fd.appVersion = f.App.Version
	}
	if f.Server.Host != "" {
		fd.serverHost = f.Server.Host
	}
	if f.Server.Port != 0 {
		fd.serverPort = f.Server.Port
	}
	if f.Server.Mode != "" {
		fd.serverMode = f.Server.Mode
	}
	if f.Server.ReadTimeout != 0 {
		fd.serverReadTimeout = f.Server.ReadTimeout
	}
	if f.Server.WriteTimeout != 0 {
		fd.serverWriteTimeout = f.Server.WriteTimeout
	}
	if f.Database.Driver != "" {
		fd.dbDriver = f.Database.Driver
	}
	if f.Database.Host != "" {
		fd.dbHost = f.Database.Host
	}
	if f.Database.Port != 0 {
		fd.dbPort = f.Database.Port
	}
	if f.Database.User != "" {
		fd.dbUser = f.Database.User
	}
	if f.Database.Password != "" {
		fd.dbPassword = f.Database.Password
	}
	if f.Database.DBName != "" {
		fd.dbName = f.Database.DBName
	}
	if f.Database.DSN != "" {
		fd.dbDSN = f.Database.DSN
	}
	if f.Redis != nil {
		fd.redisEnabled = true
		if f.Redis.Addr != "" {
			fd.redisAddr = f.Redis.Addr
		}
		if f.Redis.Password != "" {
			fd.redisPassword = f.Redis.Password
		}
		if f.Redis.DB != nil {
			fd.redisDB = *f.Redis.DB
		}
	}
	if f.Auth.JWTSecret != "" {
		fd.authJWTSecret = f.Auth.JWTSecret
	}
	if f.Auth.JWTAlgorithm != "" {
		fd.authJWTAlgorithm = f.Auth.JWTAlgorithm
	}
	if f.Auth.Issuer != "" {
		fd.authIssuer = f.Auth.Issuer
	}
	if f.Auth.Audience != "" {
		fd.authAudience = f.Auth.Audience
	}
	if f.Auth.LeewaySeconds != 0 {
		fd.authLeewaySeconds = f.Auth.LeewaySeconds
	}
	if len(f.Auth.PassPaths) > 0 {
		fd.authPassPaths = f.Auth.PassPaths
	}
	if f.Auth.JWTHeadKey != "" {
		fd.authJWTHeadKey = f.Auth.JWTHeadKey
	}
	if len(f.Auth.AuthMethods) > 0 {
		fd.authMethods = f.Auth.AuthMethods
	}
	if f.Auth.PassSignSecret != "" {
		fd.authPassSignSecret = f.Auth.PassSignSecret
	}
	if f.Embedding.BaseURL != "" {
		fd.embeddingBaseURL = f.Embedding.BaseURL
	}
	if f.Embedding.APIKey != "" {
		fd.embeddingAPIKey = f.Embedding.APIKey
	}
	if f.Embedding.Model != "" {
		fd.embeddingModel = f.Embedding.Model
	}
	if f.Embedding.TimeoutSec != 0 {
		fd.embeddingTimeoutSec = f.Embedding.TimeoutSec
	}
	if f.LLM.Name != "" {
		fd.llmName = f.LLM.Name
	}
	if f.LLM.Provider != "" {
		fd.llmProvider = f.LLM.Provider
	}
	if f.LLM.DisplayName != "" {
		fd.llmDisplayName = f.LLM.DisplayName
	}
	if f.LLM.Description != "" {
		fd.llmDescription = f.LLM.Description
	}
	if f.LLM.BaseURL != "" {
		fd.llmBaseURL = f.LLM.BaseURL
	}
	if f.LLM.APIKey != "" {
		fd.llmAPIKey = f.LLM.APIKey
	}
	if f.LLM.Model != "" {
		fd.llmModel = f.LLM.Model
	}
	if f.LLM.SystemPrompt != "" {
		fd.llmSystemPrompt = f.LLM.SystemPrompt
	}
	if f.LLM.DeepThink != nil {
		fd.llmDeepThink = *f.LLM.DeepThink
	}
	if f.LLM.TimeoutSec != 0 {
		fd.llmTimeoutSec = f.LLM.TimeoutSec
	}
	if f.LLM.MaxToolHops != 0 {
		fd.llmMaxToolHops = f.LLM.MaxToolHops
	}
	if f.LLM.MaxToolCalls != 0 {
		fd.llmMaxToolCalls = f.LLM.MaxToolCalls
	}
	if f.LLM.ForceFinalPrompt != "" {
		fd.llmForceFinalPrompt = f.LLM.ForceFinalPrompt
	}
	if f.LLM.Temperature != nil {
		fd.llmTemperature = *f.LLM.Temperature
	}
	if f.LLM.MaxTokens != 0 {
		fd.llmMaxTokens = f.LLM.MaxTokens
	}
	if f.LLM.ExtraYAML != "" {
		fd.llmExtraYAML = f.LLM.ExtraYAML
	}
	if f.Integration.ManagerBaseURL != "" {
		fd.integrationManagerBaseURL = f.Integration.ManagerBaseURL
	}
	if f.Integration.ManagerToken != "" {
		fd.integrationManagerToken = f.Integration.ManagerToken
	}
	if f.Integration.MsgETLBaseURL != "" {
		fd.integrationMsgETLBaseURL = f.Integration.MsgETLBaseURL
	}
	if f.Integration.PermissionProviderURL != "" {
		fd.integrationPermissionProviderURL = f.Integration.PermissionProviderURL
	}
	if f.Integration.DiagliteBaseURL != "" {
		fd.diagDiagliteBaseURL = f.Integration.DiagliteBaseURL
	}
	if f.Integration.DiagagentBaseURL != "" {
		fd.diagDiagagentBaseURL = f.Integration.DiagagentBaseURL
	}
	if f.Integration.DiagAuthHeader != "" {
		fd.diagAuthHeader = f.Integration.DiagAuthHeader
	} else if f.Integration.DiagAuthToken != "" {
		fd.diagAuthHeader = f.Integration.DiagAuthToken
	}
	if f.Diag.DiagliteBaseURL != "" {
		fd.diagDiagliteBaseURL = f.Diag.DiagliteBaseURL
	}
	if f.Diag.DiagagentBaseURL != "" {
		fd.diagDiagagentBaseURL = f.Diag.DiagagentBaseURL
	}
	if f.Diag.AuthHeader != "" {
		fd.diagAuthHeader = f.Diag.AuthHeader
	}
	if f.Diag.DefaultSessionTimeoutSec != 0 {
		fd.diagDefaultSessionTimeoutSec = f.Diag.DefaultSessionTimeoutSec
	}
	if f.Diag.PollIntervalSec != 0 {
		fd.diagPollIntervalSec = f.Diag.PollIntervalSec
	}
	if f.Diag.RequestTimeoutSec != 0 {
		fd.diagRequestTimeoutSec = f.Diag.RequestTimeoutSec
	}
	if len(f.Agent.SuggestedQuestions) > 0 {
		fd.agentSuggestedQuestions = f.Agent.SuggestedQuestions
	}
	if len(f.Agent.SkillDirectories) > 0 {
		fd.agentSkillDirectories = f.Agent.SkillDirectories
	}
	if f.Agent.MCPConfigFile != "" {
		fd.agentMCPConfigFile = f.Agent.MCPConfigFile
	}
	if f.Agent.ReloadIntervalSec != 0 {
		fd.agentReloadIntervalSec = f.Agent.ReloadIntervalSec
	}
	if f.Agent.SessionSummary != nil {
		fd.agentSessionSummary = *f.Agent.SessionSummary
	}
	if f.Agent.KeepAliveIntervalSec != 0 {
		fd.agentKeepAliveIntervalSec = f.Agent.KeepAliveIntervalSec
	}
	if f.Agent.ContextWindowTurns != 0 {
		fd.agentContextWindowTurns = f.Agent.ContextWindowTurns
	}
	if f.Agent.ContextBudgetTokens != 0 {
		fd.agentContextBudgetTokens = f.Agent.ContextBudgetTokens
	}
	if f.Agent.SessionDeadlineSec != 0 {
		fd.agentSessionDeadlineSec = f.Agent.SessionDeadlineSec
	}
	if f.Agent.DrainBudgetSec != 0 {
		fd.agentDrainBudgetSec = f.Agent.DrainBudgetSec
	}
	if f.Agent.CorpusDir != "" {
		fd.agentCorpusDir = f.Agent.CorpusDir
	}
	if f.Agent.AttachmentDir != "" {
		fd.agentAttachmentDir = f.Agent.AttachmentDir
	}
	if f.Agent.SpillDir != "" {
		fd.agentSpillDir = f.Agent.SpillDir
	}
	if f.Agent.CaseRetentionDays != 0 {
		fd.caseRetentionDays = f.Agent.CaseRetentionDays
	}
	if f.Agent.Engine != "" {
		fd.agentEngine = f.Agent.Engine
	}
	if f.Permgate.Mode != "" {
		fd.permgateMode = f.Permgate.Mode
	}
	if len(f.Permgate.AllowedTools) > 0 {
		fd.permgateAllowedTools = f.Permgate.AllowedTools
	}
	if len(f.Permgate.DisallowedTools) > 0 {
		fd.permgateDisallowedTools = f.Permgate.DisallowedTools
	}
	if len(f.Permgate.SubjectKeys) > 0 {
		fd.permgateSubjectKeys = f.Permgate.SubjectKeys
	}
	if len(f.Permgate.Rules.Allow) > 0 {
		fd.permgateRules.Allow = f.Permgate.Rules.Allow
	}
	if len(f.Permgate.Rules.Ask) > 0 {
		fd.permgateRules.Ask = f.Permgate.Rules.Ask
	}
	if len(f.Permgate.Rules.Deny) > 0 {
		fd.permgateRules.Deny = f.Permgate.Rules.Deny
	}
	if f.ShutdownTimeoutSec != nil {
		fd.shutdownTimeoutSec = *f.ShutdownTimeoutSec
	}
	if len(f.CORSAllowOrigins) > 0 {
		fd.corsAllowOrigins = f.CORSAllowOrigins
	}
	if f.Tracing.Endpoint != "" {
		fd.tracingEndpoint = f.Tracing.Endpoint
	}
	if f.Tracing.Protocol != "" {
		fd.tracingProtocol = f.Tracing.Protocol
	}
	if f.Tracing.Insecure != nil {
		fd.tracingInsecure = *f.Tracing.Insecure
	}
	if f.Tracing.SampleRate != nil {
		fd.tracingSampleRate = *f.Tracing.SampleRate
	}
}

// envCSVOrFile 读取 env CSV 列表；env 未设置/为空时回落到 YAML 列表。
func envCSVOrFile(key string, fileDefault []string) []string {
	if v := config.Get(key); v != "" {
		return csv(v)
	}
	return fileDefault
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func csv(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// boolWithDefault / floatWithDefault：core/config 只有 bool/float 的双返回变体。
func boolWithDefault(key string, def bool) bool {
	if v, ok := config.GetBool(key); ok {
		return v
	}
	return def
}

func floatWithDefault(key string, def float64) float64 {
	if v := config.Get(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}
