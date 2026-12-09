// Package db 数据层初始化：sqlite（默认单机）/ mysql / postgres。
package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/sqlitedrv"
	"github.com/oekit/logx"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var DB *gorm.DB

// sqliteMaxOpenConns 是 sqlite 连接池上限。WAL 模式下读写可并发（写仍单写者，
// 由 busy_timeout 排队），池给到 8 足够单机服务使用；此前固定 1 会把
// 所有请求串行化，是默认部署下的最大延迟放大器。
const sqliteMaxOpenConns = 8

// sqliteDSN 为裸路径 DSN 补上 file: 前缀与性能/稳健性 pragma：
//   - journal_mode(WAL)：默认 rollback journal 下读写互斥，WAL 允许读写并发；
//   - busy_timeout(5000)：默认遇到锁立即报 SQLITE_BUSY，外部工具会随机失败；
//   - synchronous(NORMAL)：WAL 下的推荐档位，兼顾持久性与写入吞吐；
//   - _txlock=immediate：事务开启即取写锁。
//
// _txlock=immediate 是并发写的关键：事务若"先 SELECT 后 INSERT"，deferred 事务
// 会先拿读快照再升级写锁，别处一旦已提交，升级即返回 SQLITE_BUSY_SNAPSHOT——
// busy_timeout 对该错误无效（不能靠等待解决），表现为瞬时 "database is locked"，
// 同会话并发两轮必然有一轮失败。改用 immediate 后写锁在事务开头排队获取，
// 并发写互相等待而不是打死。
//
// 已含 query 参数或 file: 前缀的 DSN 视为调用方显式配置，原样透传。
func sqliteDSN(path string) string {
	if path == "" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return path
	}
	return "file:" + path +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"
}

// SQLiteDSN 暴露生产 sqlite DSN 的组装口径，供跨包回归测试复用，
// 避免测试里的 DSN 与生产漂移。
func SQLiteDSN(path string) string {
	return sqliteDSN(path)
}

// Init 按驱动打开数据库。
// sqlite 走 oekit/gormx/sqlitedrv（纯 Go opt-in，避免与 modernc 双注册 panic）。
// mysql 走 gormx.OpenMySQL（Host/Port fail-fast + 构造期 Ping）。
// postgres 走 gormx.Open + postgres dialector。
func Init(cfg *conf.DatabaseConfig) error {
	var (
		db  *gorm.DB
		err error
	)

	switch cfg.Driver {
	case "mysql":
		db, err = gormx.OpenMySQL(gormx.MySQLConfig{
			Host:           cfg.Host,
			Port:           cfg.Port,
			User:           cfg.User,
			Password:       cfg.Password,
			DBName:         cfg.DBName,
			MaxIdleConns:   10,
			MaxOpenConns:   100,
			ConnMaxLifeMin: 60,
		})
	case "postgres":
		db, err = gormx.Open(postgres.Open(cfg.DSNPostgres()),
			gormx.WithConnectionPool(100, 10, time.Hour))
	case "sqlite":
		// 裸文件路径：先建父目录（容器首启 / 全新克隆下 data/ 不存在）。
		if !strings.Contains(cfg.DBName, "?") && !strings.HasPrefix(cfg.DBName, "file:") {
			if dir := filepath.Dir(cfg.DBName); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return fmt.Errorf("create sqlite data dir %s: %w", dir, err)
				}
			}
		}
		db, err = sqlitedrv.Open(sqliteDSN(cfg.DBName))
	default:
		return fmt.Errorf("unsupported database driver: %s", cfg.Driver)
	}
	if err != nil {
		return fmt.Errorf("failed to connect database: %w", err)
	}

	DB = db

	// mysql 的池由 OpenMySQL 默认；postgres 在 Open 时已显式给池。
	if cfg.Driver == "sqlite" {
		if sqlDB, err := DB.DB(); err == nil {
			sqlDB.SetMaxOpenConns(sqliteMaxOpenConns)
			sqlDB.SetMaxIdleConns(sqliteMaxOpenConns)
		}
	}

	logx.Info("database connected", "driver", cfg.Driver)
	return nil
}

// Close 关闭底层连接（bootstrap 已用 AddResourceTimeout 托管；测试可直调）。
func Close() error {
	if DB != nil {
		sqlDB, err := DB.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}
	return nil
}

// GetDB 返回全局 *gorm.DB。
func GetDB() *gorm.DB {
	return DB
}
