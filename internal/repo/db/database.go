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
	"github.com/tuxbuddy/ai-service/internal/pkg/sqlitedsn"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var DB *gorm.DB

// sqliteMaxOpenConns 是 sqlite 连接池上限（口径单源 internal/pkg/sqlitedsn，
// 与 diag 子服务的 TaskStore 同参——SQLITE_BUSY 修复曾只落主库造成漂移）。
const sqliteMaxOpenConns = sqlitedsn.MaxOpenConns

// sqliteDSN 委托单源组装（WAL + busy_timeout + synchronous(NORMAL) +
// _txlock=immediate；immediate 是并发写的关键——deferred 事务升级写锁会
// 撞 SQLITE_BUSY_SNAPSHOT，busy_timeout 救不了）。
func sqliteDSN(path string) string {
	return sqlitedsn.DSN(path)
}

// SQLiteDSN 暴露生产 sqlite DSN 的组装口径，供跨包回归测试复用，
// 避免测试里的 DSN 与生产漂移。
func SQLiteDSN(path string) string {
	return sqliteDSN(path)
}

// Open 按驱动打开数据库连接（sqlite / mysql / postgres），返回独立 *gorm.DB，
// 不写全局 DB、不执行迁移。主库（Init）与独立进程的同源案例库
// （internal/app/incident.Open）共用同一套 driver/DSN/连接池口径。
// sqlite 走 oekit/gormx/sqlitedrv（纯 Go opt-in，避免与 modernc 双注册 panic）。
// mysql 优先 gormx.OpenMySQL（Host/Port fail-fast + 构造期 Ping）；显式 DSN 时
// 走 gormx.Open + mysql dialector（与 postgres 同口径）。
// postgres 走 gormx.Open + postgres dialector。
func Open(cfg *conf.DatabaseConfig) (*gorm.DB, error) {
	if cfg == nil {
		return nil, fmt.Errorf("database config is nil")
	}
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	var (
		db  *gorm.DB
		err error
	)

	switch driver {
	case "mysql":
		if dsn := strings.TrimSpace(cfg.DSN); dsn != "" {
			db, err = gormx.Open(gormmysql.Open(dsn),
				gormx.WithConnectionPool(100, 10, time.Hour))
		} else {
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
		}
	case "postgres":
		db, err = gormx.Open(postgres.Open(cfg.DSNPostgres()),
			gormx.WithConnectionPool(100, 10, time.Hour))
	case "sqlite":
		path := cfg.DBName
		if strings.TrimSpace(path) == "" {
			path = cfg.DSN
		}
		if strings.TrimSpace(path) == "" {
			return nil, fmt.Errorf("sqlite db_name is empty")
		}
		// 裸文件路径：先建父目录（容器首启 / 全新克隆下 data/ 不存在）。
		if !strings.Contains(path, "?") && !strings.HasPrefix(path, "file:") {
			if dir := filepath.Dir(path); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return nil, fmt.Errorf("create sqlite data dir %s: %w", dir, err)
				}
			}
		}
		db, err = sqlitedrv.Open(sqliteDSN(path),
			gormx.WithConnectionPool(sqliteMaxOpenConns, sqliteMaxOpenConns, 0))
	default:
		return nil, fmt.Errorf("unsupported database driver: %s", cfg.Driver)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect database: %w", err)
	}

	// mysql 的池由 OpenMySQL/Open 默认；postgres 在 Open 时已显式给池。
	if driver == "sqlite" {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.SetMaxOpenConns(sqliteMaxOpenConns)
			sqlDB.SetMaxIdleConns(sqliteMaxOpenConns)
		}
	}

	return db, nil
}

// Init 按驱动打开主库并写入全局 DB（bootstrap 入口）。
func Init(cfg *conf.DatabaseConfig) error {
	db, err := Open(cfg)
	if err != nil {
		return err
	}
	DB = db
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
