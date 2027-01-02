package bootstrap

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/oagentkit/guardx/invoke"
	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/tuxbuddy/ai-service/internal/app/attachment"
	"github.com/tuxbuddy/ai-service/internal/app/chat"
	"github.com/tuxbuddy/ai-service/internal/app/embed"
	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/mcp"
	"github.com/tuxbuddy/ai-service/internal/app/memory"
	"github.com/tuxbuddy/ai-service/internal/app/pref"
	"github.com/tuxbuddy/ai-service/internal/app/profile"
	"github.com/tuxbuddy/ai-service/internal/app/rag"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/skills"
	"github.com/tuxbuddy/ai-service/internal/app/spillstore"

	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
	httphandler "github.com/tuxbuddy/ai-service/internal/transport/http/handler"
	"github.com/tuxbuddy/ai-service/internal/transport/http/ops"
)

// registerRoutes 挂载业务路由。领域切片在各自落地时追加。
func registerRoutes(ctx context.Context, h *server.Hertz, cfg *conf.Config, chatSvc *chat.Service, mcpEnabled bool, sqlDB *sql.DB) {
	// 知识库索引与附件仓储：构建失败只降级对应能力，不拖垮 AI 服务。
	ragIdx, err := rag.NewIndex(cfg.Agent.CorpusDir)
	if err != nil {
		logx.Default().Warn("rag index build failed", logx.ErrKey, err)
		ragIdx = nil
	}
	attStore, aerr := attachment.NewStore(cfg.Agent.AttachmentDir)
	if aerr != nil {
		logx.Default().Warn("attachment store init failed", logx.ErrKey, aerr)
		attStore = nil
	}
	// 向量化：配置了 EMBEDDING_MODEL 才启用；建向量失败只降级为 BM25，不影响启动。
	embedder := embed.New(cfg.Embedding.BaseURL, cfg.Embedding.Model, cfg.Embedding.APIKey,
		time.Duration(cfg.Embedding.TimeoutSec)*time.Second)
	if embedder.Enabled() && ragIdx != nil && ragIdx.Enabled() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			texts := ragIdx.Texts()
			vecs, err := embedder.Embed(ctx, texts)
			if err != nil {
				logx.Default().Warn("rag embedding failed, retrieval stays bm25-only", logx.ErrKey, err)
				return
			}
			if err := ragIdx.SetVectors(vecs); err != nil {
				logx.Default().Warn("rag vectors rejected", logx.ErrKey, err)
				return
			}
			logx.Default().Info("rag vectors built", "chunks", len(vecs), "model", embedder.Model())
		}()
	}
	if chatSvc != nil {
		chatSvc.SetRAG(ragIdx)
		chatSvc.SetAttachments(attStore)
		chatSvc.SetEmbedder(embedder)
		chatSvc.SetSpill(spillstore.New(cfg.Agent.SpillDir))
	}

	deps := &httphandler.AiDeps{
		RAG:                ragIdx,
		Embedding:          embedder,
		Attachments:        attStore,
		Sessions:           session.NewStore(),
		Profiles:           profile.NewStore(),
		Prefs:              pref.NewStore(),
		Logs:               logstore.NewStore(),
		Chat:               chatSvc,
		SuggestedQuestions: cfg.Agent.SuggestedQuestions,
		KeepAliveSec:       cfg.Agent.KeepAliveIntervalSec,
	}
	httphandler.RegisterAI(h, deps)

	// 平台统一运维接口：/healthz、/readyz、/version、/status。
	capabilities := []string{"chat", "stream", "tools", "memory", "sessions", "preferences", "diagnostics", "metrics", "rag", "attachments", "tools_catalog"}
	ops.Register(h, ops.Deps{
		Service:      cfg.App.Name,
		Version:      BuildInfo.Version,
		Commit:       BuildInfo.Commit,
		BuildTime:    BuildInfo.Date,
		StartTime:    processStart,
		DB:           sqlDB,
		Capabilities: capabilities,
		Dependencies: func() map[string]any {
			embedding := map[string]any{"enabled": embedder.Enabled(), "model": embedder.Model(), "vectors": 0}
			if ragIdx != nil {
				embedding["vectors"] = ragIdx.VectorCount()
			}
			ragInfo := map[string]any{"enabled": false, "documents": 0, "chunks": 0}
			if ragIdx != nil {
				ragInfo = ragIdx.Stats()
			}
			return map[string]any{
				"oc_manager":  map[string]any{"enabled": cfg.Integration.ManagerBaseURL != ""},
				"msg_etl":     map[string]any{"enabled": false},
				"diag_agent":  map[string]any{"enabled": cfg.Diag.DiagagentBaseURL != ""},
				"mcp":         map[string]any{"enabled": mcpEnabled},
				"attachments": map[string]any{"enabled": attStore != nil},
				"embedding":   embedding,
				"rag":         ragInfo,
			}
		},
	})

	// 故障案例沉淀（#7）：主库 GORM 仓储 + 可选 embedding 重排（未配置 = 纯词法）。
	caseStore := incident.NewStore(db.GetDB())
	caseStore.SetEmbedder(embedder)
	httphandler.RegisterIncident(h, &httphandler.IncidentDeps{
		Cases:   caseStore,
		Manager: tools.NewManagerClient(&cfg.Integration),
		Probes:  probesFromEnv(),
		Diag:    diagClientOrNil(&cfg.Diag),
	})

	// 案例保留期清扫（#7 判据 3）：启动先扫一次，之后每小时一轮；保留天数
	// 下限 180（incident.RetentionDays，TuxBuddy#12 诊断结论不可更短）。
	// ctx 由 bootstrap 注入（app.Context()），停机即退出。
	retention := incident.RetentionDays(cfg.Agent.CaseRetentionDays)
	async.GoSafe(func() {
		caseStore.RunRetentionSweeper(ctx, retention, time.Hour, func(n int64, err error) {
			if err != nil {
				logx.Default().Warn("incident case retention sweep failed",
					logx.ErrKey, err, "retention_days", retention)
				return
			}
			if n > 0 {
				logx.Default().Info("incident case retention sweep",
					"deleted", n, "retention_days", retention)
			}
		})
	})
}

// probesFromEnv 管控面诊断任务客户端（导出用）：DIAG_EVIDENCE_BASE_URL 未设置
// 时返回 nil（导出接口对该来源回明确错误，不假装可用）。env 单源在 tools 包。
func probesFromEnv() *probes.Client {
	base := strings.TrimSpace(os.Getenv(tools.EnvDiagEvidenceBaseURL))
	if base == "" {
		return nil
	}
	return probes.NewClient(base, strings.TrimSpace(os.Getenv(tools.EnvDiagEvidenceToken)), nil)
}

// diagClientOrNil diaglite/diagagent HTTP 客户端（自有会话/任务导出用）。
func diagClientOrNil(cfg *conf.DiagConfig) *tools.DiagClient {
	if cfg == nil || strings.TrimSpace(cfg.DiagagentBaseURL) == "" {
		return nil
	}
	return tools.NewDiagClient(cfg)
}

// buildRegistry 组装工具注册表：memory 内置 + MCP（mcp.json）+ 技能 + 可选集成（diag/manager）。
// 返回 registry、always 类型技能的系统提示段与技能清单（Profile 技能子集的引用面，#4）。
func buildRegistry(cfg *conf.Config, logger logx.Logger) (*tools.Registry, string, bool, []*skills.Skill) {
	reg := tools.NewRegistry()
	tools.RegisterMemoryTools(reg, memory.NewStore())

	// textx/spill 取回面：microcompact 清除的工具结果落档，manage_read_spill 分页取回。
	if tools.RegisterReadSpill(reg, spillstore.New(cfg.Agent.SpillDir)) {
		logger.Info("manage_read_spill registered", "dir", cfg.Agent.SpillDir)
	}

	// MCP：配置文件默认 ~/.ai_agent/mcp.json，可用 AGENT_MCP_CONFIG_FILE 覆盖。
	// 协议实现移植自 ai-agent internal/mcp：stdio / SSE / streamable-HTTP，
	// 兼容 Claude Desktop 的 mcpServers 对象形态，出站经 netguard SSRF 防护。
	mcpEnabled := false
	mcpPath := cfg.Agent.MCPConfigFile
	if mcpPath == "" {
		mcpPath, _ = mcp.DefaultConfigPath()
	}
	mgr := mcp.NewManager(mcp.ImplementationInfo{Name: "ai-service", Version: cfg.App.Version})
	if mcpCfg, loadErr := mcp.LoadConfig(mcpPath); loadErr != nil {
		logger.Warn("mcp config load failed", logx.ErrKey, loadErr)
	} else if loadErr := mgr.LoadFromConfig(context.Background(), mcpCfg); loadErr != nil {
		logger.Warn("mcp servers load failed", logx.ErrKey, loadErr)
	} else if n := tools.RegisterMCPTools(reg, mgr); n > 0 {
		logger.Info("mcp tools registered", "count", n, "servers", strings.Join(mgr.ListServers(), ","))
		mcpEnabled = true
	}

	// 技能：默认 ~/.ai_agent/skills + 配置目录。
	skillDirs := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		skillDirs = append(skillDirs, filepath.Join(home, ".ai_agent", "skills"))
	}
	skillDirs = append(skillDirs, cfg.Agent.SkillDirectories...)
	discovered := skills.Discover(skillDirs)
	always := skills.AlwaysPrompt(discovered)
	if skills.RegisterUseSkill(reg, discovered) {
		logger.Info("manage_use_skill registered", "skills", len(discovered))
	}

	if tools.RegisterDiagTools(reg, &cfg.Diag) {
		logger.Info("diag tools registered", "diagagent", cfg.Diag.DiagagentBaseURL)
	}
	// 内核证据/按需探针工具（#5）：诊断面已启用且 DIAG_EVIDENCE_BASE_URL
	// 指向 manage-service 时注册（env 解析在 tools 包内，未动 conf）。
	if tools.RegisterDiagEvidenceTools(reg, &cfg.Diag) {
		logger.Info("diag evidence/probe tools registered",
			"manager", os.Getenv(tools.EnvDiagEvidenceBaseURL))
	}
	if tools.RegisterManagerTools(reg, &cfg.Integration) {
		logger.Info("manager tools registered", "manager", cfg.Integration.ManagerBaseURL)
	}
	if tools.RegisterMsgETLTools(reg, &cfg.Integration) {
		logger.Info("msg_etl tools registered", "msg_etl", cfg.Integration.MsgETLBaseURL)
	}
	if tools.RegisterConfirmProbe(reg) {
		logger.Info("confirm probe tool registered", "env", tools.ConfirmProbeEnv)
	}
	return reg, always, mcpEnabled, discovered
}

// toolRecordPayload invoke.Record → agent_logs payload（结构化留痕）。
func toolRecordPayload(rec invoke.Record) map[string]any {
	stages := make([]map[string]any, 0, len(rec.Stages))
	for _, st := range rec.Stages {
		stages = append(stages, map[string]any{
			"stage": st.Stage, "allow": st.Allow,
			"reason": st.Reason, "duration_ms": st.Duration.Milliseconds(),
		})
	}
	return map[string]any{
		"tool":        rec.Call.Name,
		"server":      rec.Call.Server,
		"caller":      rec.Call.Caller,
		"allowed":     rec.Allowed,
		"stages":      stages,
		"err":         errString(rec.Err),
		"duration_ms": rec.Duration.Milliseconds(),
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
