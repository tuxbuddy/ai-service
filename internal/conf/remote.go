package conf

import (
	"fmt"
	"strings"
	"time"

	"github.com/oekit/core/config"
	"github.com/oekit/pkg/reflectx"
)

// RemoteConfig 是 Nacos 远程 dataId 的解析结果：schema 与 etc/config.yaml 同形
// （同一份 fileConfig，严格解码）。
type RemoteConfig = fileConfig

// ParseRemoteConfig 解析远程 dataId 内容：与本地 YAML 同一条解码线
// （core/config.Unmarshal：${VAR} 展开 + WithStrict 未知键拒载 + 合法键清单/
// 拼写建议）。
func ParseRemoteConfig(data []byte) (*RemoteConfig, error) {
	var rc RemoteConfig
	if err := config.Unmarshal(data, &rc, config.WithStrict()); err != nil {
		return nil, fmt.Errorf("parse nacos remote config: %w", err)
	}
	// 敏感键不进远程：命中即整份拒载（fail-loud，不静默忽略）。
	if hit := remoteSensitivePaths(&rc); len(hit) > 0 {
		return nil, fmt.Errorf("nacos remote config 不得包含敏感键 %v：敏感值只走环境变量 / 本地 YAML", hit)
	}
	return &rc, nil
}

// remoteSensitivePaths 报告远程文档里出现的敏感键（yaml 路径）。
//
// 口径对齐 manage-service：敏感值只走 env / 本地 YAML（平台 check-nacos-configs
// 判据）。manage-service 在 schema 上把敏感字段打成 yaml:"-" 结构性挡住；本服务
// 的远程文档沿用 etc/config.yaml 的 fileConfig schema，所以在应用前显式拒绝
// （fail-loud，不静默忽略）。
func remoteSensitivePaths(rc *RemoteConfig) []string {
	if rc == nil {
		return nil
	}
	var hit []string
	add := func(on bool, path string) {
		if on {
			hit = append(hit, path)
		}
	}
	add(rc.Auth.JWTSecret != "", "auth.jwt_secret")
	add(rc.Auth.PassSignSecret != "", "auth.pass_sign_secret")
	add(rc.Database.Password != "", "database.password")
	add(rc.Redis != nil && rc.Redis.Password != "", "redis.password")
	add(rc.LLM.APIKey != "", "llm.api_key")
	add(strings.TrimSpace(rc.LLM.ExtraYAML) != "", "llm.extra_yaml")
	add(rc.Embedding.APIKey != "", "embedding.api_key")
	add(rc.Integration.ManagerToken != "", "integration.manager_token")
	add(rc.Integration.DiagAuthToken != "", "integration.diag_auth_token")
	add(rc.Integration.DiagAuthHeader != "", "integration.diag_auth_header")
	add(rc.Diag.AuthHeader != "", "diag.auth_header")
	return hit
}

// remoteHotFields 运行期热更白名单（yaml 键名）。
//
// 入选判据：消费方每次使用都从 conf.GlobalConfig 或 chat.Service.cfg（与
// GlobalConfig 同一指针）现读，改完下一次调用即生效；非敏感；改错爆炸半径可控。
// 其余字段运行期改了只在内存里改一半（消费方启动期已固化），故进 ignored。
var remoteHotFields = map[string]bool{
	"auth.jwt_head_key":           true, // auth 中间件每请求现读 conf.GlobalConfig
	"agent.context_window_turns":  true, // chat 构建上下文每轮现读 s.cfg
	"agent.context_budget_tokens": true, // 每轮 token 预算现读 s.cfg
	"agent.session_summary":       true, // 每轮摘要门控现读 s.cfg
	"llm.force_final_prompt":      true, // 每轮收尾提示现读 s.cfg
}

// ApplyStartup 把启动期首读的远程配置整份盖到 cfg 上。
//
// 优先级：远程非零值 > 环境变量 > 本地 YAML（与 manage-service 同口径）。
// 启动期尚未装配任何运行态资源，全部非敏感字段都可以生效。敏感键不进远程
// （见 remoteSensitivePaths），调用方（nacosconf.LoadRemote）应用前应先拒绝。
// 返回发生变化的字段路径（yaml 键名）。
func ApplyStartup(cfg *Config, rc *RemoteConfig) []string {
	if cfg == nil || rc == nil {
		return nil
	}
	return overlayRemote(cfg, rc, nil)
}

// ApplyHotReload 运行期热更：只把白名单字段应用到 cfg；其余变化进 ignored
// 供调用方 warn（运行期改了不生效，需重启）。rc 归调用方所有，不会被改写。
func ApplyHotReload(cfg *Config, rc *RemoteConfig) (applied, ignored []string) {
	if cfg == nil || rc == nil {
		return nil, nil
	}
	// 全量覆盖的差异集在独立副本上算（不碰 live），再减去白名单已应用的部分。
	probe := reflectx.DeepCopy(*cfg)
	all := overlayRemote(&probe, rc, nil)
	applied = overlayRemote(cfg, rc, remoteHotFields)
	if len(all) == 0 {
		return applied, nil
	}
	inApplied := make(map[string]struct{}, len(applied))
	for _, p := range applied {
		inApplied[p] = struct{}{}
	}
	for _, p := range all {
		if _, ok := inApplied[p]; !ok {
			ignored = append(ignored, p)
		}
	}
	return applied, ignored
}

// overlayRemote 是远程文档 → Config 的唯一映射点。allow 为 nil = 全部非敏感
// 字段；非 nil = 只应用 map 里为 true 的 yaml 路径。
func overlayRemote(cfg *Config, rc *RemoteConfig, allow map[string]bool) []string {
	var changed []string
	want := func(path string) bool { return allow == nil || allow[path] }
	hit := func(path string) { changed = append(changed, path) }

	str := func(path string, dst *string, src string) {
		if want(path) && src != "" && *dst != src {
			*dst = src
			hit(path)
		}
	}
	url := func(path string, dst *string, src string) {
		if want(path) && src != "" {
			t := strings.TrimRight(src, "/")
			if *dst != t {
				*dst = t
				hit(path)
			}
		}
	}
	intv := func(path string, dst *int, src int) {
		if want(path) && src != 0 && *dst != src {
			*dst = src
			hit(path)
		}
	}
	intptr := func(path string, dst *int, src *int) {
		if want(path) && src != nil && *dst != *src {
			*dst = *src
			hit(path)
		}
	}
	float := func(path string, dst *float64, src float64) {
		if want(path) && src != 0 && *dst != src {
			*dst = src
			hit(path)
		}
	}
	floatptr := func(path string, dst *float64, src *float64) {
		if want(path) && src != nil && *dst != *src {
			*dst = *src
			hit(path)
		}
	}
	boolptr := func(path string, dst *bool, src *bool) {
		if want(path) && src != nil && *dst != *src {
			*dst = *src
			hit(path)
		}
	}
	strs := func(path string, dst *[]string, src []string) {
		if want(path) && len(src) > 0 {
			*dst = append([]string(nil), src...)
			hit(path)
		}
	}

	// App / Server
	str("app.name", &cfg.App.Name, rc.App.Name)
	str("app.version", &cfg.App.Version, rc.App.Version)
	str("server.host", &cfg.Server.Host, rc.Server.Host)
	intv("server.port", &cfg.Server.Port, rc.Server.Port)
	str("server.mode", &cfg.Server.Mode, rc.Server.Mode)
	intv("server.read_timeout", &cfg.Server.ReadTimeout, rc.Server.ReadTimeout)
	intv("server.write_timeout", &cfg.Server.WriteTimeout, rc.Server.WriteTimeout)

	// Database（password 敏感：不进远程）
	str("database.driver", &cfg.Database.Driver, rc.Database.Driver)
	str("database.host", &cfg.Database.Host, rc.Database.Host)
	intv("database.port", &cfg.Database.Port, rc.Database.Port)
	str("database.user", &cfg.Database.User, rc.Database.User)
	str("database.db_name", &cfg.Database.DBName, rc.Database.DBName)
	str("database.dsn", &cfg.Database.DSN, rc.Database.DSN)

	// Redis（password 敏感：不进远程）
	if rc.Redis != nil && (want("redis.addr") || want("redis.db")) {
		if cfg.Redis == nil {
			cfg.Redis = &RedisConfig{}
			hit("redis")
		}
		str("redis.addr", &cfg.Redis.Addr, rc.Redis.Addr)
		if rc.Redis.DB != nil {
			intptr("redis.db", &cfg.Redis.DB, rc.Redis.DB)
		}
	}

	// Auth（jwt_secret / pass_sign_secret 敏感：不进远程）
	str("auth.jwt_algorithm", &cfg.Auth.JWTAlgorithm, rc.Auth.JWTAlgorithm)
	str("auth.issuer", &cfg.Auth.Issuer, rc.Auth.Issuer)
	str("auth.audience", &cfg.Auth.Audience, rc.Auth.Audience)
	intv("auth.leeway_seconds", &cfg.Auth.LeewaySeconds, rc.Auth.LeewaySeconds)
	str("auth.jwt_head_key", &cfg.Auth.JWTHeadKey, rc.Auth.JWTHeadKey)
	strs("auth.auth_methods", &cfg.Auth.AuthMethods, rc.Auth.AuthMethods)
	if want("auth.pass_paths") && len(rc.Auth.PassPaths) > 0 {
		// 与本地 YAML 同口径：默认健康检查路径保留，远程列表追加在后。
		paths := []string{"/healthz", "/readyz", "/version", "/status", "/metrics"}
		paths = append(paths, rc.Auth.PassPaths...)
		cfg.Auth.PassPaths = paths
		hit("auth.pass_paths")
	}

	// Embedding（api_key 敏感：不进远程）
	url("embedding.base_url", &cfg.Embedding.BaseURL, rc.Embedding.BaseURL)
	str("embedding.model", &cfg.Embedding.Model, rc.Embedding.Model)
	intv("embedding.timeout_sec", &cfg.Embedding.TimeoutSec, rc.Embedding.TimeoutSec)

	// LLM（api_key / extra_yaml 敏感：不进远程）
	str("llm.name", &cfg.LLM.Name, rc.LLM.Name)
	str("llm.provider", &cfg.LLM.Provider, rc.LLM.Provider)
	str("llm.display_name", &cfg.LLM.DisplayName, rc.LLM.DisplayName)
	str("llm.description", &cfg.LLM.Description, rc.LLM.Description)
	url("llm.base_url", &cfg.LLM.BaseURL, rc.LLM.BaseURL)
	str("llm.model", &cfg.LLM.Model, rc.LLM.Model)
	str("llm.system_prompt", &cfg.LLM.SystemPrompt, rc.LLM.SystemPrompt)
	boolptr("llm.deep_think", &cfg.LLM.DeepThink, rc.LLM.DeepThink)
	intv("llm.timeout_sec", &cfg.LLM.TimeoutSec, rc.LLM.TimeoutSec)
	intv("llm.max_tool_hops", &cfg.LLM.MaxToolHops, rc.LLM.MaxToolHops)
	intv("llm.max_tool_calls", &cfg.LLM.MaxToolCalls, rc.LLM.MaxToolCalls)
	str("llm.force_final_prompt", &cfg.LLM.ForceFinalPrompt, rc.LLM.ForceFinalPrompt)
	floatptr("llm.temperature", &cfg.LLM.Temperature, rc.LLM.Temperature)
	intv("llm.max_tokens", &cfg.LLM.MaxTokens, rc.LLM.MaxTokens)

	// Integration（manager_token / diag_auth_* 敏感：不进远程）
	url("integration.manager_base_url", &cfg.Integration.ManagerBaseURL, rc.Integration.ManagerBaseURL)
	url("integration.msg_etl_base_url", &cfg.Integration.MsgETLBaseURL, rc.Integration.MsgETLBaseURL)
	url("integration.permission_provider_url", &cfg.Integration.PermissionProviderURL, rc.Integration.PermissionProviderURL)

	// Diag：integration.diaglite_base_url / diagagent_base_url 是历史别名，
	// diag.* 段优先（与 applyFileDefaults 的覆盖顺序一致：先别名后 diag）。
	url("integration.diaglite_base_url", &cfg.Diag.DiagliteBaseURL, rc.Integration.DiagliteBaseURL)
	url("integration.diagagent_base_url", &cfg.Diag.DiagagentBaseURL, rc.Integration.DiagagentBaseURL)
	str("integration.diag_auth_header", &cfg.Diag.AuthHeader, rc.Integration.DiagAuthHeader)
	str("integration.diag_auth_token", &cfg.Diag.AuthHeader, rc.Integration.DiagAuthToken)
	url("diag.diaglite_base_url", &cfg.Diag.DiagliteBaseURL, rc.Diag.DiagliteBaseURL)
	url("diag.diagagent_base_url", &cfg.Diag.DiagagentBaseURL, rc.Diag.DiagagentBaseURL)
	str("diag.auth_header", &cfg.Diag.AuthHeader, rc.Diag.AuthHeader)
	intv("diag.default_session_timeout_sec", &cfg.Diag.DefaultSessionTimeoutSec, rc.Diag.DefaultSessionTimeoutSec)
	float("diag.poll_interval_sec", &cfg.Diag.PollIntervalSec, rc.Diag.PollIntervalSec)
	intv("diag.request_timeout_sec", &cfg.Diag.RequestTimeoutSec, rc.Diag.RequestTimeoutSec)

	// Agent
	strs("agent.suggested_questions", &cfg.Agent.SuggestedQuestions, rc.Agent.SuggestedQuestions)
	strs("agent.skill_directories", &cfg.Agent.SkillDirectories, rc.Agent.SkillDirectories)
	str("agent.mcp_config_file", &cfg.Agent.MCPConfigFile, rc.Agent.MCPConfigFile)
	intv("agent.reload_interval_sec", &cfg.Agent.ReloadIntervalSec, rc.Agent.ReloadIntervalSec)
	boolptr("agent.session_summary", &cfg.Agent.SessionSummary, rc.Agent.SessionSummary)
	intv("agent.keepalive_interval_sec", &cfg.Agent.KeepAliveIntervalSec, rc.Agent.KeepAliveIntervalSec)
	intv("agent.context_window_turns", &cfg.Agent.ContextWindowTurns, rc.Agent.ContextWindowTurns)
	intv("agent.context_budget_tokens", &cfg.Agent.ContextBudgetTokens, rc.Agent.ContextBudgetTokens)
	intv("agent.session_deadline_sec", &cfg.Agent.SessionDeadlineSec, rc.Agent.SessionDeadlineSec)
	intv("agent.drain_budget_sec", &cfg.Agent.DrainBudgetSec, rc.Agent.DrainBudgetSec)
	str("agent.corpus_dir", &cfg.Agent.CorpusDir, rc.Agent.CorpusDir)
	str("agent.attachment_dir", &cfg.Agent.AttachmentDir, rc.Agent.AttachmentDir)
	str("agent.spill_dir", &cfg.Agent.SpillDir, rc.Agent.SpillDir)
	intv("agent.case_retention_days", &cfg.Agent.CaseRetentionDays, rc.Agent.CaseRetentionDays)
	str("agent.engine", &cfg.Agent.Engine, rc.Agent.Engine)

	// Permgate
	str("permgate.mode", &cfg.Permgate.Mode, rc.Permgate.Mode)
	strs("permgate.allowed_tools", &cfg.Permgate.AllowedTools, rc.Permgate.AllowedTools)
	strs("permgate.disallowed_tools", &cfg.Permgate.DisallowedTools, rc.Permgate.DisallowedTools)
	strs("permgate.subject_keys", &cfg.Permgate.SubjectKeys, rc.Permgate.SubjectKeys)
	if want("permgate.rules") {
		r := rc.Permgate.Rules
		if len(r.Allow) > 0 || len(r.Ask) > 0 || len(r.Deny) > 0 {
			cfg.Permgate.Rules = PermgateRulesConfig{Allow: r.Allow, Ask: r.Ask, Deny: r.Deny}
			hit("permgate.rules")
		}
	}

	// 其余
	if rc.ShutdownTimeoutSec != nil && want("shutdown_timeout_sec") {
		d := time.Duration(*rc.ShutdownTimeoutSec) * time.Second
		if cfg.ShutdownTimeout != d {
			cfg.ShutdownTimeout = d
			hit("shutdown_timeout_sec")
		}
	}
	strs("cors_allow_origins", &cfg.CORSAllowOrigins, rc.CORSAllowOrigins)
	str("tracing.endpoint", &cfg.Tracing.Endpoint, rc.Tracing.Endpoint)
	str("tracing.protocol", &cfg.Tracing.Protocol, rc.Tracing.Protocol)
	boolptr("tracing.insecure", &cfg.Tracing.Insecure, rc.Tracing.Insecure)
	floatptr("tracing.sample_rate", &cfg.Tracing.SampleRate, rc.Tracing.SampleRate)

	return changed
}
