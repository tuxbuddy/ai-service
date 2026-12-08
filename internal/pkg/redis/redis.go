// Package redis Redis 客户端初始化（可选依赖；ENABLE_REDIS 时启用）。
package redis

import (
	"github.com/oekit/redisx"
	"github.com/redis/go-redis/v9"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

var client *redis.Client

// Init 初始化全局 Redis 客户端（bootstrap 托管关闭）。
func Init(cfg *conf.RedisConfig) error {
	c, err := redisx.NewClientFromAddr(cfg.Addr, cfg.Password, cfg.DB)
	if err != nil {
		return err
	}
	client = c.Client().(*redis.Client)
	return nil
}

// GetClient 返回原生客户端；未初始化时为 nil。
func GetClient() *redis.Client { return client }

// Close 关闭（幂等）。
func Close() error {
	if client != nil {
		return client.Close()
	}
	return nil
}
