// cases.go 故障案例上下文（ai-service #7，判据 2）：
// 会话开始时按「目标 IP + 用户问题」检索案例库相似历史案例，渲染为分析
// 上下文注入 prompt（与 #5 证据块并列）——新告警可检索到相似历史案例并
// 作为分析上下文。检索失败只降级为不注入，不拖垮诊断会话。
package diagagent

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// 案例库运行时状态（#16 D2 可观测面）：
//   - enabled：已按配置打开并 AutoMigrate，会话检索与自动归档可用；
//   - disabled：未配置案例库（缺省关闭语义，不静默——启动日志 WARN + 状态暴露）；
//   - error：配置了但解析/打开/迁移失败（启动日志 WARN + 原因暴露）。
const (
	CasesStatusEnabled  = "enabled"
	CasesStatusDisabled = "disabled"
	CasesStatusError    = "error"
)

// CasesConfig 故障案例配置（yaml cases 段 + env 覆盖）。
type CasesConfig struct {
	// DBPath 兼容旧配置：案例库 sqlite 路径（指向与 ai-service 主库同一文件时，
	// 两侧读写同一份案例；WAL 跨进程并发）。空且 Driver/DSN 均未配置 =
	// 案例能力关闭（启动日志 WARN + cases_status=disabled，不静默）。
	// env DIAG_CASE_DB_PATH 覆盖。
	DBPath string `yaml:"db_path"`
	// Driver 主库同源驱动：sqlite / mysql / postgres（#16）。
	// 空且 DBPath 非空 = sqlite；mysql/postgres 主库配 driver+dsn（或分项），
	// 也可共享主服务 DB_DRIVER/DB_DSN/DB_* 环境变量无需重复配置。
	// env DIAG_CASE_DRIVER 覆盖。
	Driver string `yaml:"driver"`
	// DSN 主库同源连接串：mysql（user:pass@tcp(host:port)/db?...）/ postgres
	// （host=... dbname=... 或 postgres://...）；sqlite 可填文件路径/DSN。
	// env DIAG_CASE_DSN 覆盖。
	DSN string `yaml:"dsn"`
	// Host/Port/User/Password/DBName 主库同源分项（与 ai-service database 段
	// 同口径；DSN 为空时按主服务同口径组装）。env DIAG_CASE_HOST/PORT/USER/
	// PASSWORD/DB_NAME 覆盖。
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	DBName   string `yaml:"db_name"`
	// AutoArchive 会话结束自动归档草稿；缺省 true（env DIAG_CASE_AUTO_ARCHIVE 覆盖）。
	AutoArchive *bool `yaml:"auto_archive"`
	// TopK 会话开始注入的相似案例条数；缺省 3，显式 0 = 关闭注入。
	TopK *int `yaml:"top_k"`
	// MaxChars 注入块字符上限；缺省 3000（Load 时夹紧）。
	MaxChars int `yaml:"max_chars"`
}

// CasesStatus 返回案例库运行时状态（enabled/disabled/error）。
func (r *Root) CasesStatus() string {
	if r == nil {
		return CasesStatusDisabled
	}
	if r.casesStatus != "" {
		return r.casesStatus
	}
	if r.caseStore != nil {
		return CasesStatusEnabled
	}
	return CasesStatusDisabled
}

// CasesDriver 返回案例库驱动（sqlite/mysql/postgres；未接线/未知时为空）。
func (r *Root) CasesDriver() string {
	if r == nil {
		return ""
	}
	if r.casesDriver != "" {
		return r.casesDriver
	}
	if r.caseStore != nil {
		return "sqlite"
	}
	return ""
}

// CasesReason 返回案例库不可用/降级原因（enabled 时为空；便于健康面与排查）。
func (r *Root) CasesReason() string {
	if r == nil {
		return ""
	}
	return r.casesReason
}

// Close 关闭独立进程打开的案例库连接（nil 安全；主服务连接由 bootstrap 托管）。
func (r *Root) Close() error {
	if r == nil || r.caseStore == nil {
		return nil
	}
	return r.caseStore.Close()
}

// hasExplicitCasesDB 显式 cases.* 配置是否存在（含旧 db_path 语义）。
func (c *CasesConfig) hasExplicitCasesDB() bool {
	return strings.TrimSpace(c.DBPath) != "" ||
		strings.TrimSpace(c.Driver) != "" ||
		strings.TrimSpace(c.DSN) != "" ||
		strings.TrimSpace(c.Host) != "" ||
		c.Port != 0 ||
		strings.TrimSpace(c.User) != "" ||
		c.Password != "" ||
		strings.TrimSpace(c.DBName) != ""
}

// resolveDB 解析案例库连接配置（#16 主库同源）。
// 返回 (nil, nil) = 未配置（能力关闭，显式告警 + cases_status=disabled）。
//
// 优先级：
//  1. 显式 cases.* / DIAG_CASE_*（sqlite 用 DBPath，三驱动可用 Driver+DSN 或分项）；
//  2. 无显式配置时复用主服务同一套 DB_DRIVER/DB_DSN/DB_* 环境变量（仅当主库
//     配置确实显式存在；sqlite 缺省路径不自动开启，保持"未配置即关闭"语义）。
func (c *CasesConfig) resolveDB() (*conf.DatabaseConfig, error) {
	mainCfg, hasMain := mainDBConfigFromEnv()
	if !c.hasExplicitCasesDB() {
		if hasMain {
			return mainCfg, nil
		}
		return nil, nil
	}

	driver := strings.ToLower(strings.TrimSpace(c.Driver))
	if driver == "" {
		switch {
		case strings.TrimSpace(c.DBPath) != "":
			driver = "sqlite"
		case strings.TrimSpace(c.DSN) != "":
			driver = inferDriverFromDSN(c.DSN)
			if driver == "" {
				return nil, fmt.Errorf("cases.driver 为空且无法从 dsn 推断驱动（需 sqlite/mysql/postgres）")
			}
		case hasMain:
			driver = mainCfg.Driver
		default:
			return nil, fmt.Errorf("cases.driver 为空且无法推断驱动（需 sqlite/mysql/postgres）")
		}
	}
	switch driver {
	case "sqlite", "mysql", "postgres":
	default:
		return nil, fmt.Errorf("cases.driver 不合法: %q（需 sqlite/mysql/postgres）", c.Driver)
	}
	if driver != "sqlite" && strings.TrimSpace(c.DBPath) != "" {
		return nil, fmt.Errorf("cases.db_path 仅用于 sqlite，与 cases.driver=%s 冲突", driver)
	}

	base := &conf.DatabaseConfig{Driver: driver}
	if hasMain && mainCfg.Driver == driver {
		base = mainCfg
	}
	if v := strings.TrimSpace(c.DSN); v != "" {
		base.DSN = v
	}
	if v := strings.TrimSpace(c.Host); v != "" {
		base.Host = v
	}
	if c.Port != 0 {
		base.Port = c.Port
	}
	if v := strings.TrimSpace(c.User); v != "" {
		base.User = v
	}
	if c.Password != "" {
		base.Password = c.Password
	}
	if v := strings.TrimSpace(c.DBName); v != "" {
		base.DBName = v
	}
	if driver == "sqlite" {
		if p := strings.TrimSpace(c.DBPath); p != "" {
			base.DBName = p
			base.DSN = ""
		}
		// 兼容 sqlite 连接串写在 dsn 字段：交给 incident.Open/db.Open 统一处理。
		if strings.TrimSpace(base.DBName) == "" && strings.TrimSpace(base.DSN) != "" {
			base.DBName = strings.TrimSpace(base.DSN)
			base.DSN = ""
		}
		if strings.TrimSpace(base.DBName) == "" {
			return nil, fmt.Errorf("cases sqlite 路径为空（需 cases.db_path 或 cases.dsn）")
		}
	}
	return base, nil
}

// mainDBConfigFromEnv 复用主服务同一套 DB_* 环境变量（#16 主库同源）。
// 仅当主库配置在环境中显式存在才返回 true——不把主服务缺省 sqlite 路径
// （data/ai-service.db）当成"自动开启案例库"的暗号。
func mainDBConfigFromEnv() (*conf.DatabaseConfig, bool) {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("DB_DRIVER")))
	dsn := strings.TrimSpace(os.Getenv("DB_DSN"))
	host := strings.TrimSpace(os.Getenv("DB_HOST"))
	if driver == "" && dsn == "" && host == "" {
		return nil, false
	}
	cfg := &conf.DatabaseConfig{
		Driver:   driver,
		Host:     host,
		Port:     envIntDefault("DB_PORT", 3306),
		User:     strings.TrimSpace(os.Getenv("DB_USER")),
		Password: os.Getenv("DB_PASSWORD"),
		DBName:   strings.TrimSpace(os.Getenv("DB_NAME")),
		DSN:      dsn,
	}
	if cfg.Driver == "" {
		cfg.Driver = "sqlite"
	}
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.User == "" {
		cfg.User = "ai"
	}
	if cfg.DBName == "" && cfg.DSN == "" {
		cfg.DBName = "data/ai-service.db"
	}
	// sqlite 主库缺省路径不自动开启（保持既有 cases.db_path 空/非空语义）。
	if cfg.Driver == "sqlite" &&
		strings.TrimSpace(os.Getenv("DB_NAME")) == "" && dsn == "" {
		return nil, false
	}
	return cfg, true
}

func envIntDefault(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// inferDriverFromDSN 在只给 DSN 未显式写 driver 时做明确形态推断；推断不出
// 返回空串（调用方报错，不猜）。
func inferDriverFromDSN(dsn string) string {
	d := strings.ToLower(strings.TrimSpace(dsn))
	switch {
	case strings.HasPrefix(d, "postgres://"), strings.HasPrefix(d, "postgresql://"),
		strings.Contains(d, "dbname=") && (strings.Contains(d, "host=") || strings.Contains(d, "sslmode=")):
		return "postgres"
	case strings.Contains(d, "@tcp("), strings.Contains(d, "@unix("), strings.HasPrefix(d, "mysql://"):
		return "mysql"
	case strings.HasPrefix(d, "file:"), strings.Contains(d, "?_pragma="), strings.HasSuffix(d, ".db"):
		return "sqlite"
	}
	return ""
}

// autoArchiveEnabled 自动归档开关（缺省开；配置/env 显式 false 才关）。
func (r *Root) autoArchiveEnabled() bool {
	return r == nil || r.Cases.AutoArchive == nil || *r.Cases.AutoArchive
}

// similarCasesBlock 检索相似历史案例并渲染注入块。
// 无案例库 / 关闭注入 / 检索失败 / 无命中 → 返回空串（调用方不注入）。
func (r *Root) similarCasesBlock(ctx context.Context, ip, question string) string {
	if r == nil || r.caseStore == nil {
		return ""
	}
	topK := 3
	if r.Cases.TopK != nil {
		topK = *r.Cases.TopK
	}
	if topK <= 0 {
		return ""
	}
	q := strings.TrimSpace(strings.Join([]string{ip, question}, " "))
	cases, err := r.caseStore.Search(ctx, incident.SearchInput{Q: q, Limit: topK})
	if err != nil {
		log.Printf("WARN: 相似案例检索失败（本次不注入，不阻塞会话）: %v", err)
		return ""
	}
	// MaxChars<=0 由 RenderSimilarBlock 视为不截断（测试直构 Root 的兜底）。
	return incident.RenderSimilarBlock(cases, r.Cases.MaxChars)
}
