package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/oekit/logx"
	"github.com/tuxbuddy/tuxai-service/internal/app/chat"
	"github.com/tuxbuddy/tuxai-service/internal/app/logstore"
	"github.com/tuxbuddy/tuxai-service/internal/app/mcp"
	"github.com/tuxbuddy/tuxai-service/internal/app/memory"
	"github.com/tuxbuddy/tuxai-service/internal/app/pref"
	"github.com/tuxbuddy/tuxai-service/internal/app/session"
	"github.com/tuxbuddy/tuxai-service/internal/app/skills"

	"github.com/tuxbuddy/tuxai-service/internal/app/tools"
	"github.com/tuxbuddy/tuxai-service/internal/conf"
	httphandler "github.com/tuxbuddy/tuxai-service/internal/transport/http/handler"
)

// registerRoutes 挂载业务路由。领域切片在各自落地时追加。
func registerRoutes(h *server.Hertz, cfg *conf.Config, chatSvc *chat.Service, mcpEnabled bool) {
	deps := &httphandler.AiDeps{
		Sessions:           session.NewStore(),
		Prefs:              pref.NewStore(),
		Logs:               logstore.NewStore(),
		Chat:               chatSvc,
		SuggestedQuestions: cfg.Agent.SuggestedQuestions,
		Version:            cfg.App.Version,
		HasManager:         cfg.Integration.ManagerBaseURL != "",
		HasDiag:            cfg.Diag.DiagagentBaseURL != "",
		HasMCP:             mcpEnabled,
	}
	httphandler.RegisterAI(h, deps)
}

// buildRegistry 组装工具注册表：memory 内置 + MCP（mcp.json）+ 技能 + 可选集成（diag/manager）。
// 返回 registry 与 always 类型技能的系统提示段。
func buildRegistry(cfg *conf.Config, logger logx.Logger) (*tools.Registry, string, bool) {
	reg := tools.NewRegistry()
	tools.RegisterMemoryTools(reg, memory.NewStore())

	// MCP：配置文件默认 ~/.tuxai_agent/mcp.json，可用 AGENT_MCP_CONFIG_FILE 覆盖。
	mcpEnabled := false
	mcpPath := cfg.Agent.MCPConfigFile
	if mcpPath == "" {
		mcpPath = mcp.DefaultConfigPath()
	}
	if mcpCfg, err := mcp.LoadConfig(mcpPath); err == nil && len(mcpCfg.MCPServers) > 0 {
		mgr := mcp.NewManager()
		if errs := mgr.ConnectAll(context.Background(), mcpCfg); len(errs) > 0 {
			for _, e := range errs {
				logger.Warn("mcp server connect failed", logx.ErrKey, e)
			}
		}
		if n := tools.RegisterMCPTools(reg, mgr); n > 0 {
			logger.Info("mcp tools registered", "count", n, "servers", strings.Join(mgr.Names(), ","))
			mcpEnabled = true
		}
	}

	// 技能：默认 ~/.tuxai_agent/skills + 配置目录。
	skillDirs := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		skillDirs = append(skillDirs, filepath.Join(home, ".tuxai_agent", "skills"))
	}
	skillDirs = append(skillDirs, cfg.Agent.SkillDirectories...)
	discovered := skills.Discover(skillDirs)
	always := skills.AlwaysPrompt(discovered)
	if skills.RegisterUseSkill(reg, discovered) {
		logger.Info("use_skill registered", "skills", len(discovered))
	}

	if tools.RegisterDiagTools(reg, &cfg.Diag) {
		logger.Info("diag tools registered", "diagagent", cfg.Diag.DiagagentBaseURL)
	}
	if tools.RegisterManagerTools(reg, &cfg.Integration) {
		logger.Info("manager tools registered", "manager", cfg.Integration.ManagerBaseURL)
	}
	return reg, always, mcpEnabled
}
