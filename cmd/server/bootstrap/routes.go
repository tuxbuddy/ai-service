package bootstrap

import (
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/oekit/logx"
	"github.com/tuxbuddy/tuxai-service/internal/app/chat"
	"github.com/tuxbuddy/tuxai-service/internal/app/logstore"
	"github.com/tuxbuddy/tuxai-service/internal/app/memory"
	"github.com/tuxbuddy/tuxai-service/internal/app/pref"
	"github.com/tuxbuddy/tuxai-service/internal/app/session"

	"github.com/tuxbuddy/tuxai-service/internal/app/tools"
	"github.com/tuxbuddy/tuxai-service/internal/conf"
	httphandler "github.com/tuxbuddy/tuxai-service/internal/transport/http/handler"
)

// registerRoutes 挂载业务路由。领域切片在各自落地时追加。
func registerRoutes(h *server.Hertz, cfg *conf.Config, chatSvc *chat.Service) {
	deps := &httphandler.AiDeps{
		Sessions:           session.NewStore(),
		Prefs:              pref.NewStore(),
		Logs:               logstore.NewStore(),
		Chat:               chatSvc,
		SuggestedQuestions: cfg.Agent.SuggestedQuestions,
		Version:            cfg.App.Version,
		HasManager:         cfg.Integration.ManagerBaseURL != "",
		HasDiag:            cfg.Diag.DiagagentBaseURL != "",
	}
	httphandler.RegisterAI(h, deps)
}

// buildRegistry 组装工具注册表：memory 内置工具 + 可选集成工具（diag/manager）。
func buildRegistry(cfg *conf.Config, logger logx.Logger) *tools.Registry {
	reg := tools.NewRegistry()
	tools.RegisterMemoryTools(reg, memory.NewStore())
	if tools.RegisterDiagTools(reg, &cfg.Diag) {
		logger.Info("diag tools registered", "diagagent", cfg.Diag.DiagagentBaseURL)
	}
	if tools.RegisterManagerTools(reg, &cfg.Integration) {
		logger.Info("manager tools registered", "manager", cfg.Integration.ManagerBaseURL)
	}
	return reg
}
