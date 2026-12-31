// Package bootstrap 组装 oekit 生命周期、日志、指标、数据层与 Hertz 服务。
//
// 对齐 manage-service 形态：
//   - bootstrap.New + Run：初始化 → 运行 → 优雅关停
//   - oekit/hertz.RunServer + WithOnReady：探活可建连后置 Ready
//   - mw.DefaultMiddleware：TraceID / Recovery / AccessLog（响应自管）
//   - AddResourceTimeout：单资源独立关停预算
package bootstrap

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	hertzconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/hertz-contrib/cors"
	"github.com/oagentkit/guardx/invoke"
	oekibootstrap "github.com/oekit/bootstrap"
	"github.com/oekit/concurrency/async"
	oekithz "github.com/oekit/hertz"
	"github.com/oekit/hertz/health"
	"github.com/oekit/hertz/hertzotel"
	hzmetrics "github.com/oekit/hertz/metrics"
	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
	mw "github.com/oekit/middleware"
	"github.com/oekit/tracing"

	"github.com/tuxbuddy/ai-service/internal/app/chat"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/spillstore"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/nacosconf"
	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
	"github.com/tuxbuddy/ai-service/internal/pkg/redis"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
	authmw "github.com/tuxbuddy/ai-service/internal/transport/http/middleware"
)

// Run 启动服务；失败时打印错误并返回非 nil（main 据此 exit 1）。
// BuildInfo 由 main 通过 SetBuildInfo 注入（ldflags -X main.version/commit/buildDate）。
// 默认值走本地 go run，一眼能看出不是发布产物。
var BuildInfo = struct {
	Version string
	Commit  string
	Date    string
}{Version: "dev", Commit: "unknown", Date: "unknown"}

// SetBuildInfo 在 Run 之前调用；空值保留默认，避免把空串写进健康检查。
func SetBuildInfo(version, commit, date string) {
	if version != "" {
		BuildInfo.Version = version
	}
	if commit != "" {
		BuildInfo.Commit = commit
	}
	if date != "" {
		BuildInfo.Date = date
	}
}

func Run() error {
	cfg, err := conf.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		return err
	}
	conf.GlobalConfig = cfg

	// Nacos 配置面首读（NACOS_CONFIG_ENABLED，缺省关闭 = 零行为变化）：从
	// dataId 拉远程配置并把全部非敏感字段整份应用进 cfg（启动期尚未装配任何
	// 运行态资源，远程就是启动配置的真相源）。首读/解析/校验失败回落本地
	// 配置（env + CONFIG_PATH）并 warn，不阻断启动。30s 上限兜住首读退避。
	if cfg.Nacos.ConfigEnabled {
		readCtx, cancelRead := context.WithTimeout(context.Background(), 30*time.Second)
		if applied, err := nacosconf.LoadRemote(readCtx, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "nacos remote config first read failed; falling back to local config: %v\n", err)
		} else if len(applied) > 0 {
			fmt.Fprintf(os.Stderr, "nacos remote config applied: dataId=%s fields=%v\n", cfg.Nacos.DataId, applied)
		}
		cancelRead()
	}

	// 出站放行名单：把配置里的集成端点（管控面 / 诊断端点 / 消息旁路 / LLM 网关）
	// 登记进 netguard。不登记的话，K8s 服务 DNS 名（*.svc.cluster.local，命中
	// guardx 默认拦截后缀 .local）会在拨号层被拒——集群内集成出站全部失败。
	netguard.SetAllowHosts(netguard.AllowHostsFromURLs(
		cfg.LLM.BaseURL,
		cfg.Integration.ManagerBaseURL,
		os.Getenv(tools.EnvDiagEvidenceBaseURL),
		os.Getenv(tools.EnvDiagReadingsBaseURL),
		cfg.Integration.MsgETLBaseURL,
		cfg.Integration.PermissionProviderURL,
		cfg.Diag.DiagliteBaseURL,
		cfg.Diag.DiagagentBaseURL,
		// 向量化默认与 LLM 同网关，但允许单独配置，所以单独登记。
		cfg.Embedding.BaseURL,
	))

	logger := logx.NewSlogLogger(cfg.App.Name)
	logx.SetDefault(logger)
	// hlog 桥接：Hertz 内建日志汇入 logx
	hlog.SetSilentMode(true)
	hlog.SetLogger(oekithz.NewLogger(logger))

	// 指标统一抓取面：app_build_info / go_* / process_* + 业务计数器
	ekitmetrics.Init(cfg.App.Name)

	// 分布式追踪：必须在一切插桩件构造之前 Init（tracing #170）。
	// TRACING_ENDPOINT 空 = 只装本地 provider 不联网；指标走 /metrics 不走 OTLP。
	traceProv, err := tracing.Init(tracing.Config{
		ServiceName:    cfg.App.Name,
		Endpoint:       cfg.Tracing.Endpoint,
		Protocol:       cfg.Tracing.Protocol,
		Insecure:       cfg.Tracing.Insecure,
		SampleRate:     cfg.Tracing.SampleRate,
		DisableMetrics: true,
	})
	if err != nil {
		logger.Error("tracing init failed", logx.ErrKey, err)
		return err
	}

	b, err := oekibootstrap.New(
		oekibootstrap.WithServiceName(cfg.App.Name),
		oekibootstrap.WithShutdownTimeout(cfg.ShutdownTimeout),
	)
	if err != nil {
		logger.Error("bootstrap new failed", logx.ErrKey, err)
		return err
	}

	return b.Run(func(app *oekibootstrap.App) error {
		app.AddResourceTimeout("tracing", 5*time.Second, func(ctx context.Context) error {
			return traceProv.Shutdown(ctx)
		})

		// Nacos 配置热更监听（NACOS_CONFIG_ENABLED）：挂在 app 生命周期 ctx 上，
		// 关停即摘除订阅。注册失败只 warn——热更失效但首读值继续生效。
		if err := nacosconf.WatchRemote(app.Context(), cfg); err != nil {
			logger.Warn("nacos config watch failed; hot reload disabled",
				"dataId", cfg.Nacos.DataId, logx.ErrKey, err)
		}

		// --- 数据层 ---
		if err := db.Init(&cfg.Database); err != nil {
			logger.Error("init database failed", logx.ErrKey, err)
			return err
		}
		if err := db.AutoMigrate(); err != nil {
			logger.Error("auto migrate failed", logx.ErrKey, err)
			return err
		}
		sqlDB, err := db.GetDB().DB()
		if err != nil {
			logger.Error("get sql.DB failed", logx.ErrKey, err)
			return err
		}
		app.AddResourceTimeout("database", 5*time.Second, func(ctx context.Context) error {
			return sqlDB.Close()
		})

		// --- 鉴权 ---
		var authenticator *authmw.Authenticator
		authEnabled := cfg.Auth.JWTSecret != ""
		if authEnabled {
			authenticator, err = authmw.NewAuthenticator(cfg.Auth)
			if err != nil {
				logger.Error("init authenticator failed", logx.ErrKey, err)
				return err
			}
		} else if cfg.Server.Mode == "release" {
			// release 模式缺密钥已在 conf.Load 拒绝；此处双保险。
			logger.Error("AUTH_JWT_SECRET is required in release mode", logx.ErrKey, nil)
			return fmt.Errorf("AUTH_JWT_SECRET is required in release mode")
		} else {
			logger.Warn("AUTH_JWT_SECRET is not set; /api/v2/ai endpoints are unauthenticated (dev mode)")
		}

		// --- Redis（可选：ENABLE_REDIS + REDIS_ADDR；confirm 存储走 Redis TTL）---
		if cfg.Redis != nil {
			if err := redis.Init(cfg.Redis); err != nil {
				logger.Error("init redis failed", logx.ErrKey, err)
				return err
			}
			app.AddResourceTimeout("redis", 5*time.Second, func(ctx context.Context) error {
				return redis.Close()
			})
		}

		// --- 领域服务 ---
		auditLog := logstore.NewStore()
		registry, alwaysPrompt, mcpEnabled, discoveredSkills := buildRegistry(cfg, logger)
		// spill 存档定期收敛（textx/spill.Prune：按龄 + 按数双护栏，逐会话
		// 目录执行）。启动先收敛一次，之后每小时；停机随 app.Context 取消。
		if spillSt := spillstore.New(cfg.Agent.SpillDir); spillSt.Enabled() {
			spillSt.PruneAll(spillstore.KeepNewest, spillstore.TTL)
			async.GoSafe(func() {
				t := time.NewTicker(time.Hour)
				defer t.Stop()
				for {
					select {
					case <-app.Context().Done():
						return
					case <-t.C:
						spillSt.PruneAll(spillstore.KeepNewest, spillstore.TTL)
					}
				}
			})
		}
		// invoke 链统一调用留痕：每次工具调用（放行/拒绝/报错/panic）恰好
		// 一条 Record → agent_logs（审计对称——能力更强的路径审计不打折）。
		// audit 落库的错误/panic 走实例 handler（concurrency Runner 形态）——
		// 审计丢失必须可见，不能像包级 GoSafe 那样吞掉。
		auditRunner := async.Runner{Handler: func(ctx context.Context, r any, stack []byte) {
			logger.Error("tool audit record failed", logx.ErrKey, r, "stack", string(stack))
		}}
		registry.SetRecorder(func(rec invoke.Record) {
			auditRunner.GoSafeWithErr(func() error {
				return auditLog.SaveRequest(context.Background(), logstore.RequestLog{
					SessionID:   rec.Call.Caller,
					RequestType: "tool_invoke",
					Type:        "record",
					RequestTime: time.Now().UnixMilli(),
					StartedAt:   time.Now().Add(-rec.Duration).UnixMilli(),
					EndedAt:     time.Now().UnixMilli(),
					Payload:     toolRecordPayload(rec),
				})
			})
		})
		// always-skills 作为 dynamic 段传给 chat（sysprompt 分块：stable=配置
		// 身份段持续命中前缀缓存；dynamic=技能热更不击穿缓存）。
		chatSvc, chatErr := chat.NewService(
			session.NewStore(), auditLog, registry, cfg, alwaysPrompt,
		)
		if chatErr != nil {
			// LLM 未配置（如纯会话管理用途）：服务仍可起，对话接口返回明确错误。
			logger.Warn("chat service degraded: no LLM registered", logx.ErrKey, chatErr)
			chatSvc = nil
		}
		if chatSvc != nil {
			// 技能清单注入（#4）：Profile 技能子集按 Discover 结果收窄。
			chatSvc.SetSkills(discoveredSkills)
			if cfg.Redis != nil {
				// confirm 存储走 Redis（TTL 600s，对齐上游 ai:user_confirm:{id}）。
				chatSvc.SetConfirmBackend(chat.NewConfirmStore(redis.GetClient(), 0))
			}
			// 停机排水（oekit/concurrency/drain，kernel/drain 已转 Deprecated 门面）：
			// 预算内等在途对话轮收敛，超时强杀。
			drainBudget := time.Duration(cfg.Agent.DrainBudgetSec) * time.Second
			if drainBudget <= 0 {
				drainBudget = 10 * time.Second
			}
			app.AddResourceTimeout("chat-drain", drainBudget+2*time.Second, func(ctx context.Context) error {
				chatSvc.DrainActive(context.WithoutCancel(ctx), drainBudget)
				return nil
			})
		}

		// --- HTTP ---
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		htrace := hertzotel.NewServerTracing()
		h := server.New(append(hertzTransportOptions(cfg),
			server.WithHostPorts(addr),
			server.WithExitWaitTime(cfg.ShutdownTimeout),
			htrace.Option,
		)...)

		// 标准栈：TraceID → Recovery → AccessLog（DisableResponseWrap：resp 信封自管）
		skip := []string{"/healthz", "/health", "/ping", "/metrics", "/ready", "/live", "/version"}
		h.Use(htrace.Middleware)
		h.Use(mw.DefaultMiddleware(mw.StackConfig{
			SkipPaths:           skip,
			DisableResponseWrap: true,
		})...)
		h.Use(mw.NewPrometheusMetrics(mw.PrometheusConfig{
			Namespace:   "app_http",
			ServiceName: cfg.App.Name,
			SkipPaths:   []string{"/metrics"},
			Registry:    ekitmetrics.Registry,
		}).Middleware())

		// CORS：oekit middleware 官方边界 = hertz-contrib
		allowOrigins := cfg.CORSAllowOrigins
		if len(allowOrigins) == 0 {
			allowOrigins = []string{"*"}
		}
		h.Use(cors.New(cors.Config{
			AllowOrigins:     allowOrigins,
			AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
			AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "X-Requested-With"},
			ExposeHeaders:    []string{"Content-Length", "Content-Type"},
			AllowCredentials: false,
			MaxAge:           24 * time.Hour,
		}))

		if authEnabled {
			h.Use(authmw.RequireAuth(authenticator, cfg.Auth.PassSignSecret,
				authmw.PassEnabled(cfg.Auth.AuthMethods), nil))
		}

		registerRoutes(app.Context(), h, cfg, chatSvc, mcpEnabled)

		// K8s / 运维探针 + 版本端点
		health.RegisterHealthRoutes(h,
			health.WithCheckers(health.NamedDBChecker("database", sqlDB)),
		)

		// Prometheus 抓取面
		h.GET("/metrics", hzmetrics.MetricsHandler())

		// 就绪门：TCP 可建连后置 Ready（接入 NNS / K8s readiness 时生效）
		oekithz.RunServer(app, "hertz", h, oekithz.WithOnReady(func(ctx context.Context) {
			app.Ready()
			logger.Info("server ready", "addr", addr)
		}))

		logger.Info("server starting", "addr", addr)
		<-app.Context().Done()
		logger.Info("server stopped")
		return nil
	})
}

// hertzTransportOptions 是传输层限制。写超时按 0=不限制处理，
// 避免掐断 LLM SSE 对话流；读超时覆盖常规请求体上限。
func hertzTransportOptions(cfg *conf.Config) []hertzconfig.Option {
	var opts []hertzconfig.Option
	if d := time.Duration(cfg.Server.ReadTimeout) * time.Second; d > 0 {
		opts = append(opts, server.WithReadTimeout(d))
	}
	if d := time.Duration(cfg.Server.WriteTimeout) * time.Second; d > 0 {
		opts = append(opts, server.WithWriteTimeout(d))
	}
	return opts
}
