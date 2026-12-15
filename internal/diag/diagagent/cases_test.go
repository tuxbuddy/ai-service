package diagagent

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// clearCasesEnv 清掉所有与案例库/主库相关的环境变量，避免测试间/宿主
// 环境（DB_DRIVER 等）污染 Load 的接线路径。
func clearCasesEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"DIAG_CASE_DB_PATH", "DIAG_CASE_DRIVER", "DIAG_CASE_DSN",
		"DIAG_CASE_HOST", "DIAG_CASE_PORT", "DIAG_CASE_USER",
		"DIAG_CASE_PASSWORD", "DIAG_CASE_DB_NAME", "DIAG_CASE_AUTO_ARCHIVE",
		"DB_DRIVER", "DB_DSN", "DB_HOST", "DB_PORT",
		"DB_USER", "DB_PASSWORD", "DB_NAME",
		"DIAG_EVIDENCE_BASE_URL", "DIAG_EVIDENCE_TOKEN",
	} {
		t.Setenv(k, "")
	}
}

// captureLog 捕获标准 log 输出（验证显式告警，不静默）。
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	})
	return &buf
}

func writeDiagAgentYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "diagagent.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	return p
}

// seedCaseStore 构造临时案例库并预置一条与「iowait/磁盘」相关的历史案例。
func seedCaseStore(t *testing.T) *incident.Store {
	t.Helper()
	st, err := incident.OpenSQLite(filepath.Join(t.TempDir(), "cases.db"))
	if err != nil {
		t.Fatalf("open case store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Create(context.Background(), &incident.Case{
		Title:       "磁盘 iowait 飙高导致写超时",
		Phenomenon:  "业务写延迟飙升，iowait 持续 95%，磁盘队列饱和",
		EvidenceIDs: []string{"ev_001"},
		RootCause:   "sda 队列深度饱和",
		Tags:        []string{"io"},
		Verification: incident.Verification{
			Status: incident.VerifyVerified, Conclusion: "换盘后恢复",
		},
		StagesCompleted: nil, // 由 normalize 重算
	}); err != nil {
		t.Fatalf("seed case: %v", err)
	}
	// 无关案例：不应命中「iowait 磁盘」查询。
	if err := st.Create(context.Background(), &incident.Case{
		Title:        "网络重传抖动",
		Phenomenon:   "tcp_retrans 激增",
		Verification: incident.Verification{Status: incident.VerifyUnverified},
	}); err != nil {
		t.Fatalf("seed case2: %v", err)
	}
	return st
}

// 判据 2：新告警（会话开始）检索到相似历史案例并作为分析上下文——
// 首轮 LLM messages 含相似案例块（标题/根因/验证结论），且无关案例不注入。
func TestRunSessionInjectsSimilarCases(t *testing.T) {
	st := seedCaseStore(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"对照历史案例，本次同为 iowait 问题。"}`,
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.caseStore = st

	var traces []string
	report, err := RunSession(context.Background(), cfg, "10.0.0.7", "磁盘 iowait 高，业务写超时", func(s string) {
		traces = append(traces, s)
	})
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if report == "" {
		t.Fatal("报告为空")
	}
	if len(seen) == 0 {
		t.Fatal("LLM 未被调用")
	}
	joined := ""
	for _, m := range seen[0] {
		joined += m.Content + "\n"
	}
	for _, want := range []string{
		"相似历史案例", "磁盘 iowait 飙高导致写超时", "根因: sda 队列深度饱和",
		"验证=verified", "ev_001", "不得直接套用结论",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("首轮上下文缺相似案例要素 %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "网络重传抖动") {
		t.Fatal("无关案例不应注入")
	}
	traced := strings.Join(traces, "")
	if !strings.Contains(traced, "[cases] 相似历史案例已注入上下文") {
		t.Fatalf("trace 缺注入标记: %s", traced)
	}
}

// 案例库未配置（caseStore=nil）：不注入案例块，会话行为与 #7 之前一致。
func TestRunSessionWithoutCaseStore(t *testing.T) {
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"ok"}`,
	}, &seen)
	cfg := diagTestRoot(llm.URL) // caseStore 未接线 = nil
	if _, err := RunSession(context.Background(), cfg, "10.0.0.7", "负载高", nil); err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	for _, m := range seen[0] {
		if strings.Contains(m.Content, "相似历史案例") {
			t.Fatal("案例库关闭时不应注入案例块")
		}
	}
}

// Load 接线：DIAG_CASE_DB_PATH 打开案例库（表就位）、
// DIAG_CASE_AUTO_ARCHIVE=false 关闭归档、env 缺省时归档默认开。
func TestLoadCasesConfig(t *testing.T) {
	clearCasesEnv(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cases.db")
	yamlPath := writeDiagAgentYAML(t, "listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\n")

	t.Setenv("DIAG_CASE_DB_PATH", dbPath)
	t.Setenv("DIAG_CASE_AUTO_ARCHIVE", "false")
	cfg, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.caseStore == nil {
		t.Fatal("DIAG_CASE_DB_PATH 命中时案例库必须接线")
	}
	defer cfg.caseStore.Close()
	if cfg.CasesStatus() != CasesStatusEnabled || cfg.CasesDriver() != "sqlite" {
		t.Fatalf("sqlite 接线状态错误: status=%s driver=%s reason=%s",
			cfg.CasesStatus(), cfg.CasesDriver(), cfg.CasesReason())
	}
	if cfg.autoArchiveEnabled() {
		t.Fatal("DIAG_CASE_AUTO_ARCHIVE=false 应关闭归档")
	}
	if cfg.Cases.MaxChars != 3000 {
		t.Fatalf("max_chars 缺省应 3000: %d", cfg.Cases.MaxChars)
	}
	// 库文件与表已就位（AutoMigrate）。
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("案例库文件未创建: %v", err)
	}

	// env 缺省：db_path 空 = 案例能力关闭（不静默：状态 disabled）；归档开关缺省为开。
	t.Setenv("DIAG_CASE_DB_PATH", "")
	t.Setenv("DIAG_CASE_AUTO_ARCHIVE", "")
	cfg2, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load#2: %v", err)
	}
	if cfg2.caseStore != nil {
		t.Fatal("db_path 为空时不应打开案例库")
	}
	if cfg2.CasesStatus() != CasesStatusDisabled {
		t.Fatalf("未配置时状态应为 disabled: %s", cfg2.CasesStatus())
	}
	if !cfg2.autoArchiveEnabled() {
		t.Fatal("归档开关缺省必须为开（issue 意图：默认归档）")
	}
}

// #16 配置解析（dry-run，不连真实 DB）：三驱动 + sqlite 兼容 + 主库 env 同源。
func TestResolveCasesDBConfig(t *testing.T) {
	tests := []struct {
		name       string
		cases      CasesConfig
		env        map[string]string
		wantNil    bool
		wantErr    bool
		wantDriver string
		check      func(t *testing.T, cfg *conf.DatabaseConfig)
	}{
		{
			name:       "legacy db_path = sqlite",
			cases:      CasesConfig{DBPath: "/tmp/a.db"},
			wantDriver: "sqlite",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if cfg.DBName != "/tmp/a.db" {
					t.Fatalf("db_name=%q", cfg.DBName)
				}
			},
		},
		{
			name:       "mysql driver+dsn",
			cases:      CasesConfig{Driver: "mysql", DSN: "u:p@tcp(127.0.0.1:3306)/ai?parseTime=True"},
			wantDriver: "mysql",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if !strings.Contains(cfg.DSN, "@tcp(127.0.0.1:3306)/ai") {
					t.Fatalf("dsn=%q", cfg.DSN)
				}
			},
		},
		{
			name: "postgres driver+dsn",
			cases: CasesConfig{Driver: "postgres",
				DSN: "host=db port=5432 user=ai password=p dbname=ai sslmode=disable"},
			wantDriver: "postgres",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if !strings.Contains(cfg.DSNPostgres(), "host=db port=5432") {
					t.Fatalf("dsn=%q", cfg.DSNPostgres())
				}
			},
		},
		{
			name: "postgres driver+分项组装",
			cases: CasesConfig{Driver: "postgres", Host: "db", Port: 5432,
				User: "ai", Password: "p", DBName: "ai"},
			wantDriver: "postgres",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				got := cfg.DSNPostgres()
				for _, want := range []string{"host=db", "port=5432", "user=ai", "dbname=ai"} {
					if !strings.Contains(got, want) {
						t.Fatalf("dsn %q missing %q", got, want)
					}
				}
			},
		},
		{
			name:       "仅 dsn 推断 postgres",
			cases:      CasesConfig{DSN: "postgres://u:p@127.0.0.1:5432/ai?sslmode=disable"},
			wantDriver: "postgres",
		},
		{
			name:       "仅 dsn 推断 mysql",
			cases:      CasesConfig{DSN: "u:p@tcp(127.0.0.1:3306)/ai"},
			wantDriver: "mysql",
		},
		{
			name:       "仅 dsn 推断 sqlite",
			cases:      CasesConfig{DSN: "/tmp/x.db"},
			wantDriver: "sqlite",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if cfg.DBName != "/tmp/x.db" {
					t.Fatalf("db_name=%q", cfg.DBName)
				}
			},
		},
		{
			name: "主库 DB_* env 同源 mysql",
			env: map[string]string{
				"DB_DRIVER": "mysql", "DB_HOST": "10.0.0.5", "DB_PORT": "3307",
				"DB_USER": "ai", "DB_PASSWORD": "secret", "DB_NAME": "ai",
			},
			wantDriver: "mysql",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if cfg.Host != "10.0.0.5" || cfg.Port != 3307 ||
					cfg.User != "ai" || cfg.Password != "secret" || cfg.DBName != "ai" {
					t.Fatalf("config=%+v", cfg)
				}
			},
		},
		{
			name: "主库 DB_* env 同源 postgres dsn",
			env: map[string]string{
				"DB_DRIVER": "postgres",
				"DB_DSN":    "host=10.0.0.6 port=5432 user=ai dbname=ai sslmode=disable",
			},
			wantDriver: "postgres",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if !strings.Contains(cfg.DSNPostgres(), "host=10.0.0.6") {
					t.Fatalf("dsn=%q", cfg.DSNPostgres())
				}
			},
		},
		{
			name:       "主库 DB_* env 同源 sqlite（显式 DB_NAME）",
			env:        map[string]string{"DB_DRIVER": "sqlite", "DB_NAME": "/data/main.db"},
			wantDriver: "sqlite",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if cfg.DBName != "/data/main.db" {
					t.Fatalf("db_name=%q", cfg.DBName)
				}
			},
		},
		{
			name:  "显式 cases 覆盖主库 env 分项",
			cases: CasesConfig{Driver: "mysql", Host: "cases-db", Port: 3308, DBName: "cases"},
			env: map[string]string{
				"DB_DRIVER": "mysql", "DB_HOST": "main-db", "DB_PORT": "3306",
				"DB_USER": "main-user", "DB_NAME": "main",
			},
			wantDriver: "mysql",
			check: func(t *testing.T, cfg *conf.DatabaseConfig) {
				if cfg.Host != "cases-db" || cfg.Port != 3308 || cfg.DBName != "cases" ||
					cfg.User != "main-user" {
					t.Fatalf("config=%+v", cfg)
				}
			},
		},
		{
			name:    "未配置 = 关闭",
			wantNil: true,
		},
		{
			name:    "非法 driver 报错",
			cases:   CasesConfig{Driver: "oracle", DSN: "x"},
			wantErr: true,
		},
		{
			name:    "db_path 与 mysql 冲突报错",
			cases:   CasesConfig{DBPath: "/tmp/a.db", Driver: "mysql"},
			wantErr: true,
		},
		{
			name:    "仅 dsn 无法推断报错",
			cases:   CasesConfig{DSN: "not-a-real-dsn"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearCasesEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := tt.cases.resolveDB()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveDB: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected config, got nil")
			}
			if got.Driver != tt.wantDriver {
				t.Fatalf("driver=%q want %q", got.Driver, tt.wantDriver)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

// #16 可观测性：未配置/打开失败显式 WARN + CasesStatus/Driver/Reason 可读；
// 成功接线给 enabled + 明确驱动。
func TestLoadCasesStatusExplicitWarning(t *testing.T) {
	t.Run("disabled 显式告警", func(t *testing.T) {
		clearCasesEnv(t)
		logs := captureLog(t)
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CasesStatus() != CasesStatusDisabled || cfg.caseStore != nil {
			t.Fatalf("status=%s store=%v", cfg.CasesStatus(), cfg.caseStore)
		}
		if cfg.CasesReason() == "" {
			t.Fatal("disabled 必须带可观测原因")
		}
		if !strings.Contains(logs.String(), "cases_status=disabled") {
			t.Fatalf("启动日志缺显式告警: %s", logs.String())
		}
	})

	t.Run("sqlite 启用", func(t *testing.T) {
		clearCasesEnv(t)
		logs := captureLog(t)
		dbPath := filepath.Join(t.TempDir(), "cases.db")
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\ncases:\n  db_path: "+strconv.Quote(dbPath)+"\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		defer cfg.Close()
		if cfg.CasesStatus() != CasesStatusEnabled || cfg.CasesDriver() != "sqlite" {
			t.Fatalf("status=%s driver=%s reason=%s", cfg.CasesStatus(), cfg.CasesDriver(), cfg.CasesReason())
		}
		if cfg.CasesReason() != "" {
			t.Fatalf("enabled 时 reason 应为空: %q", cfg.CasesReason())
		}
		if !strings.Contains(logs.String(), "cases_status=enabled") {
			t.Fatalf("启动日志缺启用信息: %s", logs.String())
		}
	})

	t.Run("非法配置显式 error 不拖垮 Load", func(t *testing.T) {
		clearCasesEnv(t)
		logs := captureLog(t)
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\ncases:\n  driver: oracle\n  dsn: x\n"))
		if err != nil {
			t.Fatalf("Load 不应因案例库配置无效而失败: %v", err)
		}
		if cfg.CasesStatus() != CasesStatusError || cfg.caseStore != nil {
			t.Fatalf("status=%s store=%v", cfg.CasesStatus(), cfg.caseStore)
		}
		if !strings.Contains(cfg.CasesReason(), "oracle") {
			t.Fatalf("reason=%q 应点明非法驱动", cfg.CasesReason())
		}
		if !strings.Contains(logs.String(), "cases_status=error") {
			t.Fatalf("启动日志缺 error 告警: %s", logs.String())
		}
	})

	t.Run("mysql 打开失败显式 error", func(t *testing.T) {
		clearCasesEnv(t)
		logs := captureLog(t)
		// host 为空 → gormx.OpenMySQL 构造期 fail-fast（不拨号、快速失败）。
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\ncases:\n  driver: mysql\n  user: ai\n  db_name: ai\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CasesStatus() != CasesStatusError || cfg.caseStore != nil {
			t.Fatalf("status=%s store=%v", cfg.CasesStatus(), cfg.caseStore)
		}
		if cfg.CasesDriver() != "mysql" {
			t.Fatalf("driver=%q want mysql", cfg.CasesDriver())
		}
		if !strings.Contains(cfg.CasesReason(), "mysql") {
			t.Fatalf("reason=%q 应含 driver 上下文", cfg.CasesReason())
		}
		if !strings.Contains(logs.String(), "cases_status=error") {
			t.Fatalf("启动日志缺 error 告警: %s", logs.String())
		}
	})
}

// #16 主库 env 同源：DB_DRIVER=sqlite + DB_NAME 时无需 DIAG_CASE_DB_PATH 自动
// 接线到主库同一文件；mysql 环境下配置错误同样显式 error 而非静默。
func TestLoadCasesFromMainDBEnv(t *testing.T) {
	t.Run("sqlite 主库同源", func(t *testing.T) {
		clearCasesEnv(t)
		dbPath := filepath.Join(t.TempDir(), "ai-service.db")
		t.Setenv("DB_DRIVER", "sqlite")
		t.Setenv("DB_NAME", dbPath)
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		defer cfg.Close()
		if cfg.CasesStatus() != CasesStatusEnabled || cfg.CasesDriver() != "sqlite" {
			t.Fatalf("status=%s driver=%s reason=%s", cfg.CasesStatus(), cfg.CasesDriver(), cfg.CasesReason())
		}
		if _, err := os.Stat(dbPath); err != nil {
			t.Fatalf("主库同源案例库文件未创建: %v", err)
		}
	})

	t.Run("mysql 主库 env 同源打开失败可见", func(t *testing.T) {
		clearCasesEnv(t)
		t.Setenv("DB_DRIVER", "mysql")
		t.Setenv("DB_HOST", "127.0.0.1")
		t.Setenv("DB_PORT", "1") // 立即连接拒绝
		t.Setenv("DB_USER", "ai")
		t.Setenv("DB_NAME", "ai")
		cfg, err := Load(writeDiagAgentYAML(t,
			"listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CasesStatus() != CasesStatusError || cfg.CasesDriver() != "mysql" {
			t.Fatalf("status=%s driver=%s reason=%s", cfg.CasesStatus(), cfg.CasesDriver(), cfg.CasesReason())
		}
		if cfg.CasesReason() == "" {
			t.Fatal("打开失败必须带可观测 reason")
		}
	})
}
