package conf

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/oekit/core/config"
)

// clearConfEnv 清空可能影响 Load 的环境变量，避免宿主环境污染断言。
func clearConfEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"CONFIG_PATH", "CONFIG_ENV",
		"APP_NAME", "APP_VERSION",
		"SERVER_HOST", "SERVER_PORT", "SERVER_MODE", "SERVER_READ_TIMEOUT", "SERVER_WRITE_TIMEOUT",
		"DB_DRIVER", "DB_HOST", "DB_PORT", "DB_USER", "DB_PASSWORD", "DB_NAME", "DB_DSN",
		"ENABLE_REDIS", "REDIS_ADDR", "REDIS_PASSWORD", "REDIS_DB",
		"AUTH_JWT_SECRET", "AUTH_JWT_ALGORITHM", "AUTH_ISSUER", "AUTH_JWT_AUDIENCE",
		"AUTH_LEEWAY_SECONDS", "AUTH_JWT_HEAD_KEY", "AUTH_METHODS", "PASS_SIGN_SECRET", "AUTH_PASS_PATHS",
		"EMBEDDING_BASE_URL", "EMBEDDING_API_KEY", "EMBEDDING_MODEL", "EMBEDDING_TIMEOUT_SEC",
		"LLM_NAME", "LLM_PROVIDER", "LLM_DISPLAY_NAME", "LLM_DESCRIPTION", "LLM_BASE_URL",
		"LLM_API_KEY", "LLM_MODEL", "LLM_SYSTEM_PROMPT", "LLM_DEEP_THINK", "LLM_TIMEOUT_SEC",
		"LLM_MAX_TOOL_HOPS", "LLM_MAX_TOOL_CALLS", "LLM_FORCE_FINAL_PROMPT", "LLM_TEMPERATURE",
		"LLM_MAX_TOKENS", "LLM_EXTRA_YAML",
		"MANAGER_BASE_URL", "MANAGER_TOKEN", "MSG_ETL_BASE_URL", "PERMISSION_PROVIDER_URL",
		"DIAGLITE_BASE_URL", "DIAGAGENT_BASE_URL", "DIAG_AUTH_HEADER",
		"DIAG_DEFAULT_SESSION_TIMEOUT", "DIAG_POLL_INTERVAL_SECONDS", "DIAG_REQUEST_TIMEOUT_SECONDS",
		"AGENT_SUGGESTED_QUESTIONS", "AGENT_SKILL_DIRECTORIES", "AGENT_MCP_CONFIG_FILE",
		"AGENT_RELOAD_INTERVAL_SEC", "AGENT_SESSION_SUMMARY", "AGENT_KEEPALIVE_INTERVAL_SEC",
		"CONTEXT_WINDOW_TURNS", "CONTEXT_BUDGET_TOKENS", "SESSION_DEADLINE_SEC", "DRAIN_BUDGET_SEC",
		"AGENT_CORPUS_DIR", "AGENT_ATTACHMENT_DIR", "AGENT_SPILL_DIR", "CASE_RETENTION_DAYS", "CHAT_ENGINE",
		"PERMGATE_MODE", "PERMGATE_ALLOWED_TOOLS", "PERMGATE_DISALLOWED_TOOLS", "PERMGATE_SUBJECT_KEYS",
		"SHUTDOWN_TIMEOUT_SEC", "CORS_ALLOW_ORIGINS",
		"TRACING_ENDPOINT", "TRACING_PROTOCOL", "TRACING_INSECURE", "TRACING_SAMPLE_RATE_PCT", "TRACING_SAMPLE_RATE",
		"NACOS_CONFIG_ENABLED", "NACOS_CONFIG_ADDR", "NACOS_CONFIG_NAMESPACE", "NACOS_CONFIG_GROUP",
		"NACOS_CONFIG_DATA_ID", "NACOS_CONFIG_USERNAME", "NACOS_CONFIG_PASSWORD", "NACOS_ENV",
		"NACOS_FIRST_READ_ATTEMPTS",
	} {
		t.Setenv(k, "")
	}
}

// YAML 值必须真正生效（CONFIG_PATH 显式路径），且 env 优先于 YAML。
func TestLoadYAMLValuesAndEnvPrecedence(t *testing.T) {
	clearConfEnv(t)
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	body := `app:
  name: yaml-app
server:
  host: 127.0.0.2
  port: 19001
  mode: debug
  read_timeout: 44
  write_timeout: 55
database:
  driver: postgres
  host: db.example
  port: 5433
  user: yamluser
  password: yamlpass
  db_name: yamldb
redis:
  addr: 127.0.0.1:6399
  password: redispass
  db: 3
auth:
  jwt_secret: yaml-secret
  issuer: yaml-issuer
  auth_methods: [jwt, pass]
llm:
  base_url: http://llm.example/v1/
  api_key: yaml-key
  model: yaml-model
  system_prompt: yaml-prompt
  deep_think: true
  timeout_sec: 99
  max_tool_hops: 7
  temperature: 0.3
integration:
  manager_base_url: http://manager.example/
  manager_token: yaml-token
  diaglite_base_url: http://diaglite.example/
  diagagent_base_url: http://diagagent.example/
  diag_auth_token: "Bearer yaml-diag"
  msg_etl_base_url: http://etl.example/
  permission_provider_url: http://perm.example/
permgate:
  rules:
    allow:
      - tool: manage_list_memories
    deny:
      - tool: manage_confirm_probe
        content: "prefix:*"
shutdown_timeout_sec: 42
cors_allow_origins:
  - https://a.example
  - https://b.example
tracing:
  endpoint: http://otel.example
  protocol: http
  insecure: false
  sample_rate: 0.25
`
	if err := os.WriteFile(yamlPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	t.Setenv("CONFIG_PATH", yamlPath)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.App.Name != "yaml-app" {
		t.Errorf("App.Name=%q want yaml-app", cfg.App.Name)
	}
	if cfg.Server.Host != "127.0.0.2" || cfg.Server.Port != 19001 || cfg.Server.ReadTimeout != 44 || cfg.Server.WriteTimeout != 55 {
		t.Errorf("Server=%+v", cfg.Server)
	}
	if cfg.Database.Driver != "postgres" || cfg.Database.Host != "db.example" || cfg.Database.Port != 5433 ||
		cfg.Database.User != "yamluser" || cfg.Database.Password != "yamlpass" || cfg.Database.DBName != "yamldb" {
		t.Errorf("Database=%+v", cfg.Database)
	}
	if cfg.Redis == nil || cfg.Redis.Addr != "127.0.0.1:6399" || cfg.Redis.Password != "redispass" || cfg.Redis.DB != 3 {
		t.Errorf("Redis=%+v", cfg.Redis)
	}
	if cfg.Auth.JWTSecret != "yaml-secret" || cfg.Auth.Issuer != "yaml-issuer" || len(cfg.Auth.AuthMethods) != 2 {
		t.Errorf("Auth=%+v", cfg.Auth)
	}
	if cfg.LLM.BaseURL != "http://llm.example/v1" || cfg.LLM.APIKey != "yaml-key" || cfg.LLM.Model != "yaml-model" ||
		cfg.LLM.SystemPrompt != "yaml-prompt" || !cfg.LLM.DeepThink || cfg.LLM.TimeoutSec != 99 ||
		cfg.LLM.MaxToolHops != 7 || cfg.LLM.Temperature != 0.3 {
		t.Errorf("LLM=%+v", cfg.LLM)
	}
	if cfg.Integration.ManagerBaseURL != "http://manager.example" || cfg.Integration.ManagerToken != "yaml-token" ||
		cfg.Integration.MsgETLBaseURL != "http://etl.example" || cfg.Integration.PermissionProviderURL != "http://perm.example" {
		t.Errorf("Integration=%+v", cfg.Integration)
	}
	if cfg.Diag.DiagliteBaseURL != "http://diaglite.example" || cfg.Diag.DiagagentBaseURL != "http://diagagent.example" ||
		cfg.Diag.AuthHeader != "Bearer yaml-diag" {
		t.Errorf("Diag=%+v", cfg.Diag)
	}
	if len(cfg.Permgate.Rules.Allow) != 1 || cfg.Permgate.Rules.Allow[0].Tool != "manage_list_memories" ||
		len(cfg.Permgate.Rules.Deny) != 1 || cfg.Permgate.Rules.Deny[0].Content != "prefix:*" {
		t.Errorf("Permgate.Rules=%+v", cfg.Permgate.Rules)
	}
	if cfg.ShutdownTimeout.Seconds() != 42 {
		t.Errorf("ShutdownTimeout=%v want 42s", cfg.ShutdownTimeout)
	}
	if len(cfg.CORSAllowOrigins) != 2 || cfg.CORSAllowOrigins[0] != "https://a.example" {
		t.Errorf("CORSAllowOrigins=%v", cfg.CORSAllowOrigins)
	}
	if cfg.Tracing.Endpoint != "http://otel.example" || cfg.Tracing.Protocol != "http" ||
		cfg.Tracing.Insecure || cfg.Tracing.SampleRate != 0.25 {
		t.Errorf("Tracing=%+v", cfg.Tracing)
	}

	// env 优先于 YAML。
	t.Setenv("SERVER_PORT", "19002")
	t.Setenv("LLM_MODEL", "env-model")
	cfg2, err := Load()
	if err != nil {
		t.Fatalf("Load env override: %v", err)
	}
	if cfg2.Server.Port != 19002 {
		t.Errorf("env 未覆盖 YAML port: %d", cfg2.Server.Port)
	}
	if cfg2.LLM.Model != "env-model" {
		t.Errorf("env 未覆盖 YAML model: %q", cfg2.LLM.Model)
	}
	if cfg2.App.Name != "yaml-app" {
		t.Errorf("YAML 其他值丢失: %q", cfg2.App.Name)
	}
}

// 未设 CONFIG_PATH 时按 CONFIG_ENV 发现 etc/config-{env}.yaml；文件缺失回落内置默认。
func TestLoadDefaultDiscovery(t *testing.T) {
	clearConfEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)

	// 文件全缺失：纯 env 启动仍可用，回落内置默认。
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load without file: %v", err)
	}
	if cfg.Server.Port != 18000 || cfg.App.Name != "ai-service" {
		t.Errorf("defaults=%+v / %+v", cfg.Server, cfg.App)
	}

	if err := os.MkdirAll("etc", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("etc/config-local.yaml", []byte("server:\n  port: 19111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load etc/config-local.yaml: %v", err)
	}
	if cfg.Server.Port != 19111 {
		t.Errorf("port=%d want 19111", cfg.Server.Port)
	}

	if err := os.WriteFile("etc/config-prod.yaml", []byte("server:\n  port: 19222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_ENV", "prod")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load etc/config-prod.yaml: %v", err)
	}
	if cfg.Server.Port != 19222 {
		t.Errorf("port=%d want 19222", cfg.Server.Port)
	}
}

// 显式 CONFIG_PATH 指向不存在文件：fail-fast（issue #23），启动即报错且带路径，
// 不能静默降级成内置默认（挂载错误/拼写错误会延迟成大故障）。
func TestLoadMissingConfigPathFails(t *testing.T) {
	clearConfEnv(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	t.Setenv("CONFIG_PATH", missing)
	cfg, err := Load()
	if err == nil {
		t.Fatalf("显式 CONFIG_PATH 指向不存在文件应报错，得到 %+v", cfg)
	}
	if !strings.Contains(err.Error(), "nope.yaml") {
		t.Fatalf("错误应带显式路径: %v", err)
	}
}

// 未设置 CONFIG_PATH 时约定路径（etc/）仍允许缺省：纯 env 启动不受影响。
func TestLoadNoConfigPathPureEnvStillWorks(t *testing.T) {
	clearConfEnv(t)
	t.Chdir(t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 18000 {
		t.Errorf("port=%d want 18000", cfg.Server.Port)
	}
}

// 严格解码（issue #29）：未知键拒载，错误带嵌套路径、该层合法键与近似拼写建议。
func TestStrictUnknownKeyRejected(t *testing.T) {
	clearConfEnv(t)
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	// 拼写错误：max_tool_hop（正确为 max_tool_hops）——历史上被静默忽略。
	body := "llm:\n  base_url: http://llm.example\n  max_tool_hop: 8\n"
	if err := os.WriteFile(yamlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", yamlPath)
	_, err := Load()
	if err == nil {
		t.Fatal("未知键应拒载（严格模式）")
	}
	for _, want := range []string{"llm.max_tool_hop", "max_tool_hops"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误缺 %q: %v", want, err)
		}
	}

	// 默认发现路径同样严格：etc/config.yaml 有未知键即拒载。
	t.Chdir(dir)
	if err := os.MkdirAll("etc", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("etc/config.yaml", []byte("auth:\n  token_ttl_hours: 24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", "")
	// 未知键必须报错；死键已删除，残留同样按未知键拒载（迁移提示见 example）。
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "token_ttl_hours") {
		t.Fatalf("已删除死键残留应拒载: %v", err)
	}
}

// 严格模式放行全部已知键：合法完整配置（含各段）加载成功。
func TestStrictAcceptsAllKnownKeys(t *testing.T) {
	clearConfEnv(t)
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	body := `app:
  name: strict-app
server:
  port: 19003
auth:
  jwt_secret: s
  pass_paths: [/ping]
embedding:
  model: bge-m3
llm:
  base_url: http://llm.example
  max_tool_hops: 8
integration:
  manager_base_url: http://manager.example
diag:
  diaglite_base_url: http://diaglite.example
agent:
  engine: runtime
  suggested_questions: [first]
permgate:
  mode: default
  rules:
    ask:
      - tool: manage_confirm_probe
        content: "prefix:*"
shutdown_timeout_sec: 5
cors_allow_origins: [https://a.example]
tracing:
  endpoint: http://otel.example
`
	if err := os.WriteFile(yamlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", yamlPath)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("合法配置不应拒载: %v", err)
	}
	if cfg.Agent.Engine != "runtime" || cfg.Permgate.Mode != "default" || len(cfg.Permgate.Rules.Ask) != 1 {
		t.Fatalf("严格加载值丢失: engine=%q permgate=%+v", cfg.Agent.Engine, cfg.Permgate)
	}
}

// 显式路径存在但 YAML 非法时必须启动即失败（不能静默降级）。
func TestLoadInvalidYAMLFileFails(t *testing.T) {
	clearConfEnv(t)
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("server: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", bad)
	if _, err := Load(); err == nil {
		t.Fatal("非法 YAML 应返回错误")
	}

	t.Chdir(dir)
	if err := os.MkdirAll("etc", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("etc/config-local.yaml", []byte("server: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", "")
	if _, err := Load(); err == nil {
		t.Fatal("默认发现路径下非法 YAML 应返回错误")
	}
}

// exampleExamplePath 仓库内样例配置路径（测试 cwd = internal/conf）。
func exampleConfigPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "etc", "config.yaml.example")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("样例配置缺失: %v", err)
	}
	return path
}

// 样例 YAML 必须通过严格模式加载（issue #35）：example 里出现过的键
// 全部是 fileConfig 已知键——死键/改名残留直接红。
func TestExampleConfigStrictLoad(t *testing.T) {
	var fc fileConfig
	if err := config.LoadFile(exampleConfigPath(t), &fc, config.WithStrict()); err != nil {
		t.Fatalf("etc/config.yaml.example 严格加载失败: %v", err)
	}
	if fc.Server.Port != 18000 || fc.LLM.MaxToolHops != 8 || fc.ShutdownTimeoutSec == nil || *fc.ShutdownTimeoutSec != 10 {
		t.Fatalf("样例活动键取值异常: server=%+v llm=%+v shutdown=%+v", fc.Server, fc.LLM, fc.ShutdownTimeoutSec)
	}
}

// yamlKeysOf 递归收集结构体（含指针/嵌套）的全部 yaml 键名。
func yamlKeysOf(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		out = append(out, tag)
		out = append(out, yamlKeysOf(f.Type)...)
	}
	return out
}

// 样例必须覆盖 fileConfig 全部段与键（issue #35）：注释态也算——
// 文档价值在于让用户看到可用项；段内按块扫描，防止跨段同名键漏报。
func TestExampleConfigCoversAllFileConfigKeys(t *testing.T) {
	ft := reflect.TypeOf(fileConfig{})
	if ft.Kind() != reflect.Struct {
		t.Fatal("fileConfig 应为结构体")
	}
	raw, err := os.ReadFile(exampleConfigPath(t))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")

	// 顶层段头（含注释态）：`seg:` / `seg: 值` 或 `# seg:`，其后缩进行/注释行都属于该段。
	// 注释头只认 `# ` 单空格形态（段内注释键是 `#   key:` 不会误配）。
	headerRe := regexp.MustCompile(`^# ?([a-z_]+):`)
	activeRe := regexp.MustCompile(`^([a-z_]+):`)
	type block struct{ start, end int }
	blocks := map[string]*block{}
	order := []string{}
	for i, ln := range lines {
		var seg string
		if m := activeRe.FindStringSubmatch(ln); m != nil {
			seg = m[1]
		} else if m := headerRe.FindStringSubmatch(ln); m != nil {
			seg = m[1]
		}
		if seg == "" {
			continue
		}
		blocks[seg] = &block{start: i, end: len(lines)}
		order = append(order, seg)
	}
	for i, seg := range order {
		if i+1 < len(order) {
			blocks[seg].end = blocks[order[i+1]].start
		}
	}

	for i := 0; i < ft.NumField(); i++ {
		f := ft.Field(i)
		seg := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if seg == "" || seg == "-" {
			continue
		}
		blk, ok := blocks[seg]
		if !ok {
			t.Errorf("样例缺顶层段 %q（fileConfig 已支持，注释态即可）", seg)
			continue
		}
		body := strings.Join(lines[blk.start:blk.end], "\n")
		for _, key := range yamlKeysOf(f.Type) {
			if !strings.Contains(body, key) {
				t.Errorf("样例段 %q 缺键 %q", seg, key)
			}
		}
	}
}
