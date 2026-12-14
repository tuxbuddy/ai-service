// Package conf 加载服务配置：env 优先（oekit/core/config），支持 CONFIG_PATH YAML 叠加。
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

// expandEnvPlaceholders 仅展开 ${VAR} 形态；未设置变量与 $VAR/$$ 等 shell 特殊写法保持字面量。
func expandEnvPlaceholders(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '$' && i+2 < len(s) && s[i+1] == '{' {
			rel := s[i+2:]
			if j := strings.IndexByte(rel, '}'); j >= 0 {
				key := rel[:j]
				if key != "" {
					if v, ok := os.LookupEnv(key); ok {
						b.WriteString(v)
					} else {
						b.WriteString(s[i : i+3+j])
					}
					i += 3 + j
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func loadYAMLExpanded(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return config.Unmarshal([]byte(expandEnvPlaceholders(string(data))), dst)
}

func Load() (*Config, error) {
	// 本地 YAML 底（可选）：存在才读，失败不阻断（纯 env 部署）
	path := config.Get("CONFIG_PATH")
	if path == "" {
		path = "configs/config.yaml"
	}
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			var fileCfg map[string]any
			if err := loadYAMLExpanded(path, &fileCfg); err != nil {
				return nil, fmt.Errorf("load config file %s: %w", path, err)
			}
		}
	}

	cfg := &Config{
		App: AppConfig{
			Name:    config.GetStringWithDefault("APP_NAME", "ai-service"),
			Version: config.GetStringWithDefault("APP_VERSION", "0.1.0"),
		},
		Server: ServerConfig{
			Host: config.GetStringWithDefault("SERVER_HOST", "0.0.0.0"),
			Port: config.GetIntWithDefault("SERVER_PORT", 18000),
			Mode: config.GetStringWithDefault("SERVER_MODE", "debug"),
			// 写超时 0 = 不限制：SSE 对话流可能长时间静默。
			ReadTimeout:  config.GetIntWithDefault("SERVER_READ_TIMEOUT", 120),
			WriteTimeout: config.GetIntWithDefault("SERVER_WRITE_TIMEOUT", 0),
		},
		Database: DatabaseConfig{
			Driver:   config.GetStringWithDefault("DB_DRIVER", "sqlite"),
			Host:     config.GetStringWithDefault("DB_HOST", "127.0.0.1"),
			Port:     config.GetIntWithDefault("DB_PORT", 3306),
			User:     config.GetStringWithDefault("DB_USER", "ai"),
			Password: config.GetStringWithDefault("DB_PASSWORD", ""),
			DBName:   config.GetStringWithDefault("DB_NAME", "data/ai-service.db"),
			DSN:      config.GetStringWithDefault("DB_DSN", ""),
		},
		Auth: AuthConfig{
			JWTSecret:      config.GetStringWithDefault("AUTH_JWT_SECRET", ""),
			JWTAlgorithm:   config.GetStringWithDefault("AUTH_JWT_ALGORITHM", "HS256"),
			Issuer:         config.GetStringWithDefault("AUTH_ISSUER", ""),
			Audience:       config.GetStringWithDefault("AUTH_JWT_AUDIENCE", ""),
			LeewaySeconds:  config.GetIntWithDefault("AUTH_LEEWAY_SECONDS", 30),
			JWTHeadKey:     config.GetStringWithDefault("AUTH_JWT_HEAD_KEY", "Authorization"),
			AuthMethods:    csv(config.Get("AUTH_METHODS")),
			PassSignSecret: config.GetStringWithDefault("PASS_SIGN_SECRET", ""),
		},
		Embedding: EmbeddingConfig{
			// BaseURL/APIKey 缺省复用 LLM（同一网关）；Model 必须显式配置才启用。
			BaseURL:    "",
			Model:      "",
			TimeoutSec: 20,
		},
		LLM: LLMConfig{
			Name:             config.GetStringWithDefault("LLM_NAME", "default"),
			Provider:         config.GetStringWithDefault("LLM_PROVIDER", "openai"),
			DisplayName:      config.GetStringWithDefault("LLM_DISPLAY_NAME", "Default LLM"),
			Description:      config.GetStringWithDefault("LLM_DESCRIPTION", "OpenAI-compatible chat model"),
			BaseURL:          strings.TrimRight(config.GetStringWithDefault("LLM_BASE_URL", ""), "/"),
			APIKey:           config.GetStringWithDefault("LLM_API_KEY", ""),
			Model:            config.GetStringWithDefault("LLM_MODEL", ""),
			SystemPrompt:     config.GetStringWithDefault("LLM_SYSTEM_PROMPT", ""),
			DeepThink:        boolWithDefault("LLM_DEEP_THINK", false),
			TimeoutSec:       config.GetIntWithDefault("LLM_TIMEOUT_SEC", 300),
			MaxToolHops:      config.GetIntWithDefault("LLM_MAX_TOOL_HOPS", 16),
			MaxToolCalls:     config.GetIntWithDefault("LLM_MAX_TOOL_CALLS", 0),
			ForceFinalPrompt: config.GetStringWithDefault("LLM_FORCE_FINAL_PROMPT", ""),
			Temperature:      floatWithDefault("LLM_TEMPERATURE", 0.7),
			MaxTokens:        config.GetIntWithDefault("LLM_MAX_TOKENS", 0),
			ExtraYAML:        config.GetStringWithDefault("LLM_EXTRA_YAML", ""),
		},
		Integration: IntegrationConfig{
			ManagerBaseURL:        strings.TrimRight(config.GetStringWithDefault("MANAGER_BASE_URL", ""), "/"),
			ManagerToken:          config.GetStringWithDefault("MANAGER_TOKEN", ""),
			MsgETLBaseURL:         strings.TrimRight(config.GetStringWithDefault("MSG_ETL_BASE_URL", ""), "/"),
			PermissionProviderURL: strings.TrimRight(config.GetStringWithDefault("PERMISSION_PROVIDER_URL", ""), "/"),
		},
		Diag: DiagConfig{
			DiagliteBaseURL:          strings.TrimRight(config.GetStringWithDefault("DIAGLITE_BASE_URL", ""), "/"),
			DiagagentBaseURL:         strings.TrimRight(config.GetStringWithDefault("DIAGAGENT_BASE_URL", ""), "/"),
			AuthHeader:               config.GetStringWithDefault("DIAG_AUTH_HEADER", ""),
			DefaultSessionTimeoutSec: config.GetIntWithDefault("DIAG_DEFAULT_SESSION_TIMEOUT", 1800),
			PollIntervalSec:          floatWithDefault("DIAG_POLL_INTERVAL_SECONDS", 5.0),
			RequestTimeoutSec:        config.GetIntWithDefault("DIAG_REQUEST_TIMEOUT_SECONDS", 15),
		},
		Agent: AgentBehaviorConfig{
			SuggestedQuestions:   csvOrYAML(config.Get("AGENT_SUGGESTED_QUESTIONS")),
			SkillDirectories:     csv(config.Get("AGENT_SKILL_DIRECTORIES")),
			MCPConfigFile:        config.GetStringWithDefault("AGENT_MCP_CONFIG_FILE", ""),
			ReloadIntervalSec:    config.GetIntWithDefault("AGENT_RELOAD_INTERVAL_SEC", 60),
			SessionSummary:       boolWithDefault("AGENT_SESSION_SUMMARY", true),
			KeepAliveIntervalSec: config.GetIntWithDefault("AGENT_KEEPALIVE_INTERVAL_SEC", 15),
			ContextWindowTurns:   config.GetIntWithDefault("CONTEXT_WINDOW_TURNS", 0),
			ContextBudgetTokens:  config.GetIntWithDefault("CONTEXT_BUDGET_TOKENS", 0),
			SessionDeadlineSec:   config.GetIntWithDefault("SESSION_DEADLINE_SEC", 1800),
			DrainBudgetSec:       config.GetIntWithDefault("DRAIN_BUDGET_SEC", 10),
			CorpusDir:            config.GetStringWithDefault("AGENT_CORPUS_DIR", "corpus"),
			AttachmentDir:        config.GetStringWithDefault("AGENT_ATTACHMENT_DIR", "data/attachments"),
			SpillDir:             config.GetStringWithDefault("AGENT_SPILL_DIR", "data/spill"),
			// 案例保留期（#7 判据 3）：诊断结论 ≥180 天；下限夹紧在 incident 包单源。
			CaseRetentionDays: config.GetIntWithDefault("CASE_RETENTION_DAYS", 180),
			// 回合编排引擎（#3）：缺省 runtime（agentloop 收敛形态）；legacy 为回退面。
			Engine: config.GetStringWithDefault("CHAT_ENGINE", "runtime"),
		},
		ShutdownTimeout: time.Duration(config.GetIntWithDefault("SHUTDOWN_TIMEOUT_SEC", 10)) * time.Second,
		Tracing: TracingConfig{
			Endpoint:   config.GetStringWithDefault("TRACING_ENDPOINT", ""),
			Protocol:   config.GetStringWithDefault("TRACING_PROTOCOL", "grpc"),
			Insecure:   true,
			SampleRate: 1.0,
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
		Mode:            config.GetStringWithDefault("PERMGATE_MODE", "default"),
		AllowedTools:    csv(config.Get("PERMGATE_ALLOWED_TOOLS")),
		DisallowedTools: csv(config.Get("PERMGATE_DISALLOWED_TOOLS")),
		SubjectKeys:     csv(config.Get("PERMGATE_SUBJECT_KEYS")),
	}

	// CORS 白名单：逗号分隔。
	if origins := config.Get("CORS_ALLOW_ORIGINS"); origins != "" {
		cfg.CORSAllowOrigins = csv(origins)
	}

	// Redis 可选：ENABLE_REDIS=true 且 REDIS_ADDR 非空才启用。
	redisAddr := config.Get("REDIS_ADDR")
	enabledRedis := false
	if v, ok := config.GetBool("ENABLE_REDIS"); ok {
		enabledRedis = v
	}
	if enabledRedis && redisAddr != "" {
		cfg.Redis = &RedisConfig{
			Addr:     redisAddr,
			Password: config.GetStringWithDefault("REDIS_PASSWORD", ""),
			DB:       config.GetIntWithDefault("REDIS_DB", 1),
		}
	}

	// 免鉴权路径：默认健康检查，可 CSV 追加。
	cfg.Auth.PassPaths = []string{"/health", "/api/v2/ai/health", "/metrics", "/ping"}
	for _, p := range csv(config.Get("AUTH_PASS_PATHS")) {
		cfg.Auth.PassPaths = append(cfg.Auth.PassPaths, p)
	}

	if cfg.Server.Mode == "release" && cfg.Auth.JWTSecret == "" && cfg.Integration.PermissionProviderURL == "" {
		return nil, fmt.Errorf("AUTH_JWT_SECRET or PERMISSION_PROVIDER_URL is required in release mode")
	}

	// 回合编排引擎词表校验（#3）：词表外取值 fail-fast，不静默回落。
	if !ChatEngineValid(cfg.Agent.Engine) {
		return nil, fmt.Errorf("CHAT_ENGINE must be runtime or legacy, got %q", cfg.Agent.Engine)
	}
	if cfg.Agent.Engine == "" {
		cfg.Agent.Engine = "runtime"
	}

	// 向量化端点：默认复用 LLM 的 BaseURL/APIKey（同一网关），只要求显式给模型名。
	cfg.Embedding.BaseURL = strings.TrimRight(
		config.GetStringWithDefault("EMBEDDING_BASE_URL", cfg.LLM.BaseURL), "/")
	cfg.Embedding.APIKey = config.GetStringWithDefault("EMBEDDING_API_KEY", cfg.LLM.APIKey)
	cfg.Embedding.Model = strings.TrimSpace(config.GetStringWithDefault("EMBEDDING_MODEL", ""))
	cfg.Embedding.TimeoutSec = config.GetIntWithDefault("EMBEDDING_TIMEOUT_SEC", 20)

	return cfg, nil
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

func csvOrYAML(s string) []string {
	if s == "" {
		return nil
	}
	return csv(s)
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
