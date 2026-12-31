package conf

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 远程文档与本地 YAML 同一解码线：严格模式未知键拒载。
func TestParseRemoteConfigStrictRejectsUnknownKey(t *testing.T) {
	_, err := ParseRemoteConfig([]byte("server:\n  prot: 8080\n"))
	if err == nil {
		t.Fatal("未知键应被严格解码拒载")
	}
	if !strings.Contains(err.Error(), "prot") {
		t.Fatalf("错误应带上未知键名: %v", err)
	}
}

// 敏感键不进远程：命中即整份拒载（fail-loud，不静默忽略）。
func TestParseRemoteConfigRejectsSensitiveKeys(t *testing.T) {
	cases := map[string]string{
		"auth.jwt_secret":           "auth:\n  jwt_secret: x\n",
		"auth.pass_sign_secret":     "auth:\n  pass_sign_secret: x\n",
		"database.password":         "database:\n  password: x\n",
		"redis.password":            "redis:\n  addr: r:6379\n  password: x\n",
		"llm.api_key":               "llm:\n  api_key: x\n",
		"llm.extra_yaml":            "llm:\n  extra_yaml: |-\n    - name: x\n",
		"embedding.api_key":         "embedding:\n  api_key: x\n",
		"integration.manager_token": "integration:\n  manager_token: x\n",
		"diag.auth_header":          "diag:\n  auth_header: 'Authorization: Bearer x'\n",
	}
	for path, doc := range cases {
		_, err := ParseRemoteConfig([]byte(doc))
		if err == nil {
			t.Errorf("%s 写在远程文档里应被拒载", path)
			continue
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("错误应点名敏感键 %s: %v", path, err)
		}
	}
}

// 启动期首读：全部非敏感字段整份生效；敏感字段不在映射面（保持不变）。
func TestApplyStartupOverlaysConfig(t *testing.T) {
	cfg := &Config{
		Server:  ServerConfig{Host: "127.0.0.1", Port: 8080, Mode: "debug"},
		LLM:     LLMConfig{Model: "local-model", APIKey: "local-key", DeepThink: false},
		Auth:    AuthConfig{JWTSecret: "local-secret", JWTHeadKey: "X-User"},
		Agent:   AgentBehaviorConfig{ContextWindowTurns: 3, SessionSummary: true},
		Redis:   &RedisConfig{Addr: "redis:6379", Password: "local-redis-pass"},
		Tracing: TracingConfig{SampleRate: 0.1, Insecure: false},
	}
	rc, err := ParseRemoteConfig([]byte(`
server:
  host: 0.0.0.0
  port: 9090
llm:
  model: remote-model
  base_url: https://llm.example/v1/
  deep_think: true
agent:
  context_window_turns: 7
  session_summary: false
redis:
  addr: remote-redis:6380
  db: 2
tracing:
  sample_rate: 0.25
  insecure: true
`))
	if err != nil {
		t.Fatalf("ParseRemoteConfig: %v", err)
	}

	applied := ApplyStartup(cfg, rc)
	if cfg.Server.Host != "0.0.0.0" || cfg.Server.Port != 9090 {
		t.Fatalf("server 未生效: %+v", cfg.Server)
	}
	if cfg.LLM.Model != "remote-model" || cfg.LLM.BaseURL != "https://llm.example/v1" || !cfg.LLM.DeepThink {
		t.Fatalf("llm 未生效: %+v", cfg.LLM)
	}
	if cfg.Agent.ContextWindowTurns != 7 || cfg.Agent.SessionSummary {
		t.Fatalf("agent 未生效: %+v", cfg.Agent)
	}
	if cfg.Redis == nil || cfg.Redis.Addr != "remote-redis:6380" || cfg.Redis.DB != 2 {
		t.Fatalf("redis 未生效: %+v", cfg.Redis)
	}
	if cfg.Tracing.SampleRate != 0.25 || !cfg.Tracing.Insecure {
		t.Fatalf("tracing 未生效: %+v", cfg.Tracing)
	}
	// 敏感字段不在远程映射面：本地值原样保留。
	if cfg.LLM.APIKey != "local-key" || cfg.Auth.JWTSecret != "local-secret" || cfg.Redis.Password != "local-redis-pass" {
		t.Fatalf("敏感字段被改写: %+v", cfg)
	}
	got := map[string]bool{}
	for _, p := range applied {
		got[p] = true
	}
	for _, p := range []string{"server.port", "llm.model", "llm.deep_think", "agent.context_window_turns", "redis.addr", "tracing.sample_rate"} {
		if !got[p] {
			t.Errorf("applied 缺少 %s: %v", p, applied)
		}
	}
}

// 运行期热更：只应用白名单字段；其余变化进 ignored（不改 live）。
func TestApplyHotReloadWhitelistOnly(t *testing.T) {
	cfg := &Config{
		Server: ServerConfig{Port: 8080},
		LLM:    LLMConfig{ForceFinalPrompt: "old", Model: "m"},
		Auth:   AuthConfig{JWTHeadKey: "X-User"},
		Agent:  AgentBehaviorConfig{ContextWindowTurns: 3, ContextBudgetTokens: 1000, SessionSummary: true},
	}
	rc, err := ParseRemoteConfig([]byte(`
server:
  port: 9999
llm:
  force_final_prompt: new-prompt
  model: other-model
auth:
  jwt_head_key: X-New-User
agent:
  context_window_turns: 9
  context_budget_tokens: 2000
  session_summary: false
`))
	if err != nil {
		t.Fatalf("ParseRemoteConfig: %v", err)
	}

	applied, ignored := ApplyHotReload(cfg, rc)

	if cfg.LLM.ForceFinalPrompt != "new-prompt" || cfg.Auth.JWTHeadKey != "X-New-User" ||
		cfg.Agent.ContextWindowTurns != 9 || cfg.Agent.ContextBudgetTokens != 2000 || cfg.Agent.SessionSummary {
		t.Fatalf("白名单字段未生效: %+v", cfg)
	}
	if cfg.Server.Port != 8080 || cfg.LLM.Model != "m" {
		t.Fatalf("非白名单字段被改写: server=%+v llm=%+v", cfg.Server, cfg.LLM)
	}
	inApplied := map[string]bool{}
	for _, p := range applied {
		inApplied[p] = true
	}
	for _, p := range []string{"auth.jwt_head_key", "agent.context_window_turns", "agent.context_budget_tokens", "agent.session_summary", "llm.force_final_prompt"} {
		if !inApplied[p] {
			t.Errorf("applied 缺少白名单字段 %s: %v", p, applied)
		}
	}
	inIgnored := map[string]bool{}
	for _, p := range ignored {
		inIgnored[p] = true
	}
	for _, p := range []string{"server.port", "llm.model"} {
		if !inIgnored[p] {
			t.Errorf("ignored 缺少非白名单字段 %s: %v", p, ignored)
		}
	}
}

// NacosConfig 缺省值 / 接入面校验（与 manage-service 同口径）。
func TestNacosConfigDefaultsAndValidation(t *testing.T) {
	dev := NacosConfig{}
	dev.applyDefaults("ai-service", "debug")
	if dev.Env != "dev" || dev.DataId != "ai-service.yaml" {
		t.Fatalf("dev 缺省: env=%q dataId=%q", dev.Env, dev.DataId)
	}
	prod := NacosConfig{}
	prod.applyDefaults("ai-service", "release")
	if prod.Env != "prod" || prod.DataId != "ai-service-prod.yaml" {
		t.Fatalf("prod 缺省: env=%q dataId=%q", prod.Env, prod.DataId)
	}

	disabled := NacosConfig{}
	if err := disabled.validate(); err != nil {
		t.Fatalf("缺省关闭不应报错: %v", err)
	}
	noAddr := NacosConfig{ConfigEnabled: true}
	if err := noAddr.validate(); err == nil {
		t.Fatal("开启但无 addr 应 fail-fast")
	}
	badProd := NacosConfig{ConfigEnabled: true, Addr: "nacos:8848", Env: "prod", DataId: "ai-service.yaml"}
	if err := badProd.validate(); err == nil {
		t.Fatal("prod 环境 dataId 不以 -prod 结尾应 fail-fast")
	}
	goodProd := NacosConfig{ConfigEnabled: true, Addr: "nacos:8848", Env: "prod", DataId: "ai-service-prod.yaml"}
	if err := goodProd.validate(); err != nil {
		t.Fatalf("合法 prod dataId 不应报错: %v", err)
	}
	// 未显式给 Env 时由 SERVER_MODE=release 推出 prod。
	c := NacosConfig{Addr: "nacos:8848"}
	c.applyDefaults("ai-service", "release")
	if c.Env != "prod" || c.DataId != "ai-service-prod.yaml" {
		t.Fatalf("release 推导: %+v", c)
	}
}

// 关闭态 Load 默认不启用 Nacos（零行为变化）。
func TestLoadNacosDisabledByDefault(t *testing.T) {
	clearConfEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Nacos.ConfigEnabled {
		t.Fatal("缺省不应启用 Nacos 配置面")
	}
}

// 启用 Nacos 但地址缺失 → Load fail-fast。
func TestLoadNacosEnabledRequiresAddr(t *testing.T) {
	clearConfEnv(t)
	t.Setenv("NACOS_CONFIG_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("NACOS_CONFIG_ENABLED=true 且无 addr 应 fail-fast")
	}
}

// 启用 Nacos 时 dataId 缺省按应用名推导（release → -prod）。
func TestLoadNacosDerivesDataId(t *testing.T) {
	clearConfEnv(t)
	t.Setenv("NACOS_CONFIG_ENABLED", "true")
	t.Setenv("NACOS_CONFIG_ADDR", "nacos:8848")
	t.Setenv("SERVER_MODE", "release")
	t.Setenv("AUTH_JWT_SECRET", "s")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Nacos.Env != "prod" || cfg.Nacos.DataId != "ai-service-prod.yaml" {
		t.Fatalf("dataId 推导不符: %+v", cfg.Nacos)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Fatalf("ShutdownTimeout = %v", cfg.ShutdownTimeout)
	}
}

// 配置模板入库：必须能过 ParseRemoteConfig（严格解码 + 敏感键拒载），
// 且模板自身不含任何敏感值。
func TestNacosConfigExampleTemplate(t *testing.T) {
	data, err := os.ReadFile("../../etc/nacos-config.yaml.example")
	if err != nil {
		t.Fatalf("读取模板失败: %v", err)
	}
	if _, err := ParseRemoteConfig(data); err != nil {
		t.Fatalf("模板过不了远程解析: %v", err)
	}
	secretKey := regexp.MustCompile(`(?m)^\s*(jwt_secret|pass_sign_secret|password|api_key|extra_yaml|manager_token|auth_header|auth_token)\s*:`)
	if m := secretKey.FindString(string(data)); m != "" {
		t.Errorf("模板不得出现敏感键 %q", strings.TrimSpace(m))
	}
	for _, key := range []string{"jwt_head_key:", "context_window_turns:", "context_budget_tokens:", "session_summary:", "force_final_prompt:"} {
		if !strings.Contains(string(data), key) {
			t.Errorf("模板缺少热更白名单键 %q", key)
		}
	}
}
