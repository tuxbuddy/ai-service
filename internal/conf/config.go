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
	App             AppConfig
	Server          ServerConfig
	Database        DatabaseConfig
	Redis           *RedisConfig
	Auth            AuthConfig
	LLM             LLMConfig
	Integration     IntegrationConfig
	ShutdownTimeout time.Duration
	// CORSAllowOrigins 生产建议显式白名单；空 = ["*"]（仅开发）。
	CORSAllowOrigins []string
	// Tracing OTLP 导出；Endpoint 空 = 只装本地 provider。
	Tracing TracingConfig
}

// AppConfig 应用标识（服务名 / 版本元数据）。
type AppConfig struct {
	Name string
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
	DBName   string
	Params string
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
	// JWTSecret 会话令牌签名密钥；未设置时告警并使用开发密钥。
	JWTSecret string
	Issuer    string
	// TokenTTLHours 会话令牌有效期；缺省 24。
	TokenTTLHours int
}

// LLMConfig OpenAI 兼容推理服务；BaseURL 为空时对话接口返回未配置错误。
type LLMConfig struct {
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string
	TimeoutSec   int
	// MaxToolHops 单轮对话最多工具调用往返数；缺省 8。
	MaxToolHops int
}

// IntegrationConfig 可选外部集成；BaseURL 为空 = 该集成关闭，运行时不拨号。
type IntegrationConfig struct {
	// Manager 管控面（manage-service / 兼容 旧系统控制面 语义的 REST）。
	ManagerBaseURL string
	ManagerToken   string
	// Diag 监控诊断（diaglite 任务网关 + diagagent 多轮诊断）。
	DiagliteBaseURL  string
	DiagagentBaseURL string
	DiagAuthToken    string
	// IMGateway / MsgETL / PermissionProvider 存量平台旁路集成。
	IMGatewayBaseURL      string
	MsgETLBaseURL         string
	PermissionProviderURL string
	PermissionToken       string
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
			Name: config.GetStringWithDefault("APP_NAME", "tuxai-service"),
		},
		Server: ServerConfig{
			Host:         config.GetStringWithDefault("SERVER_HOST", "0.0.0.0"),
			Port:         config.GetIntWithDefault("SERVER_PORT", 18000),
			Mode:         config.GetStringWithDefault("SERVER_MODE", "debug"),
			// 写超时 0 = 不限制：SSE 对话流可能长时间静默。
			ReadTimeout:  config.GetIntWithDefault("SERVER_READ_TIMEOUT", 120),
			WriteTimeout: config.GetIntWithDefault("SERVER_WRITE_TIMEOUT", 0),
		},
		Database: DatabaseConfig{
			Driver:   config.GetStringWithDefault("DB_DRIVER", "sqlite"),
			Host:     config.GetStringWithDefault("DB_HOST", "127.0.0.1"),
			Port:     config.GetIntWithDefault("DB_PORT", 3306),
			User:     config.GetStringWithDefault("DB_USER", "tuxai"),
			Password: config.GetStringWithDefault("DB_PASSWORD", ""),
			DBName:   config.GetStringWithDefault("DB_NAME", "data/tuxai-service.db"),
			DSN:      config.GetStringWithDefault("DB_DSN", ""),
		},
		Auth: AuthConfig{
			JWTSecret:     config.GetStringWithDefault("AUTH_JWT_SECRET", ""),
			Issuer:        config.GetStringWithDefault("AUTH_ISSUER", "tuxai-service"),
			TokenTTLHours: config.GetIntWithDefault("AUTH_TOKEN_TTL_HOURS", 24),
		},
		LLM: LLMConfig{
			BaseURL:      strings.TrimRight(config.GetStringWithDefault("LLM_BASE_URL", ""), "/"),
			APIKey:       config.GetStringWithDefault("LLM_API_KEY", ""),
			Model:        config.GetStringWithDefault("LLM_MODEL", ""),
			SystemPrompt: config.GetStringWithDefault("LLM_SYSTEM_PROMPT", ""),
			TimeoutSec:   config.GetIntWithDefault("LLM_TIMEOUT_SEC", 120),
			MaxToolHops:  config.GetIntWithDefault("LLM_MAX_TOOL_HOPS", 8),
		},
		Integration: IntegrationConfig{
			ManagerBaseURL:        strings.TrimRight(config.GetStringWithDefault("MANAGER_BASE_URL", ""), "/"),
			ManagerToken:          config.GetStringWithDefault("MANAGER_TOKEN", ""),
			DiagliteBaseURL:       strings.TrimRight(config.GetStringWithDefault("DIAGLITE_BASE_URL", ""), "/"),
			DiagagentBaseURL:      strings.TrimRight(config.GetStringWithDefault("DIAGAGENT_BASE_URL", ""), "/"),
			DiagAuthToken:         config.GetStringWithDefault("DIAG_AUTH_TOKEN", ""),
			IMGatewayBaseURL:      strings.TrimRight(config.GetStringWithDefault("IM_GATEWAY_BASE_URL", ""), "/"),
			MsgETLBaseURL:         strings.TrimRight(config.GetStringWithDefault("MSG_ETL_BASE_URL", ""), "/"),
			PermissionProviderURL: strings.TrimRight(config.GetStringWithDefault("PERMISSION_PROVIDER_URL", ""), "/"),
			PermissionToken:       config.GetStringWithDefault("PERMISSION_TOKEN", ""),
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

	// CORS 白名单：逗号分隔。
	if origins := config.Get("CORS_ALLOW_ORIGINS"); origins != "" {
		for _, o := range strings.Split(origins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				cfg.CORSAllowOrigins = append(cfg.CORSAllowOrigins, o)
			}
		}
	}

	// Redis 可选：ENABLE_REDIS=true 或 REDIS_ADDR 非空才启用。
	redisAddr := config.Get("REDIS_ADDR")
	enabledRedis := false
	if v, ok := config.GetBool("ENABLE_REDIS"); ok {
		enabledRedis = v
	}
	if enabledRedis && redisAddr != "" {
		cfg.Redis = &RedisConfig{
			Addr:     redisAddr,
			Password: config.GetStringWithDefault("REDIS_PASSWORD", ""),
			DB:       config.GetIntWithDefault("REDIS_DB", 0),
		}
	}

	if cfg.Server.Mode == "release" && cfg.Auth.JWTSecret == "" {
		return nil, fmt.Errorf("AUTH_JWT_SECRET is required in release mode")
	}
	return cfg, nil
}

// atoiDefault 供 YAML 底解析使用（保留给后续 fileConfig 扩展）。
func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}
