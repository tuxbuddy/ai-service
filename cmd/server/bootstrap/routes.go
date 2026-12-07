package bootstrap

import (
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/tuxai-service/internal/conf"
)

// registerRoutes 挂载业务路由。领域（对话/工具编排/诊断等）在各切片落地时追加。
func registerRoutes(h *server.Hertz, cfg *conf.Config) {
	// 业务域路由在此注册（见 internal/app/*）。
}
