package diagagent

// #16 主库同源集成用例（sqlite 默认路径 + mysql/postgres env 门控）：
//   - 主服务侧经 repo/db.Init 打开主库，HTTP /api/v1/incident-cases 用主库仓储；
//   - diagagent 侧 Load 按同一 driver/DSN 打开案例库，会话开始检索到主库已有
//     案例（注入上下文），会话结束自动归档写回同一库；
//   - HTTP 案例列表/检索可读回 diagagent 刚归档的同一条案例。
//
// mysql/postgres 用例需要真实实例：设置 TEST_MYSQL_DSN / TEST_POSTGRES_DSN 即
// 运行（红绿可判）；未设置时 t.Skip 如实跳过（CI 无 DB 服务）。

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hertzserver "github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"gopkg.in/yaml.v3"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
	"github.com/tuxbuddy/ai-service/internal/transport/http/handler"
)

type casesListEnvelope struct {
	Code int `json:"code"`
	Data struct {
		Cases []incident.Case `json:"cases"`
		Total int64           `json:"total"`
	} `json:"data"`
}

func writeSharedDiagYAML(t *testing.T, llmURL string, cases map[string]any) string {
	t.Helper()
	doc := map[string]any{
		"listen": "",
		"llm": map[string]any{
			"base_url": llmURL, "api_key": "test-key", "model": "scripted",
			"retry_times": 1, "retry_delay": "10ms",
		},
		"diaglite": map[string]any{"base_url": llmURL},
		"cases":    cases,
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal diagagent yaml: %v", err)
	}
	p := filepath.Join(t.TempDir(), "diagagent.yaml")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write diagagent yaml: %v", err)
	}
	return p
}

func runSharedCaseFlow(t *testing.T, driver string, serverCfg *conf.DatabaseConfig, casesCfg map[string]any) {
	t.Helper()
	clearCasesEnv(t)

	// 主服务侧：与 bootstrap 同入口 db.Init 打开主库。
	if err := db.Init(serverCfg); err != nil {
		t.Fatalf("db.Init(%s): %v", driver, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		db.DB = nil
	})
	serverStore := incident.NewStore(db.GetDB())

	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"## 结论\n对照历史案例，本次同为 iowait 问题。"}`,
	}, &seen)

	// diagagent 侧：独立进程/独立连接，按主库同源配置 Load 接线。
	cfg, err := Load(writeSharedDiagYAML(t, llm.URL, casesCfg))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(func() { _ = cfg.Close() })
	if cfg.CasesStatus() != CasesStatusEnabled || cfg.CasesDriver() != driver {
		t.Fatalf("diagagent 案例库状态错误: status=%s driver=%s reason=%s",
			cfg.CasesStatus(), cfg.CasesDriver(), cfg.CasesReason())
	}

	ctx := context.Background()
	seedTitle := "磁盘 iowait 飙高导致写超时-" + driver
	seed := &incident.Case{
		Title:           seedTitle,
		Phenomenon:      "业务写延迟飙升，iowait 持续 95%，磁盘队列饱和",
		EvidenceIDs:     []string{"ev_001"},
		RootCause:       "sda 队列深度饱和",
		Tags:            []string{"io"},
		Verification:    incident.Verification{Status: incident.VerifyVerified, Conclusion: "换盘后恢复"},
		StagesCompleted: nil, // 由 normalize 重算
	}
	if err := serverStore.Create(ctx, seed); err != nil {
		t.Fatalf("seed case into main db(%s): %v", driver, err)
	}
	t.Cleanup(func() {
		if g := db.GetDB(); g != nil {
			_ = g.Where("id = ?", seed.ID).Delete(&model.IncidentCase{}).Error
		}
	})

	sessionID, err := newSessionID()
	if err != nil {
		t.Fatalf("newSessionID: %v", err)
	}
	if _, err := RunSessionByID(ctx, cfg, sessionID, "10.0.0.7", "磁盘 iowait 高，业务写超时", nil); err != nil {
		t.Fatalf("RunSessionByID: %v", err)
	}
	t.Cleanup(func() {
		if g := db.GetDB(); g != nil {
			_ = g.Where("source_type = ? AND source_id = ?",
				incident.SourceDiagSession, sessionID).Delete(&model.IncidentCase{}).Error
		}
	})

	// 1) 会话检索走主库：首轮 LLM 上下文含主库预置案例。
	if len(seen) == 0 {
		t.Fatal("LLM 未被调用")
	}
	var joined strings.Builder
	for _, m := range seen[0] {
		joined.WriteString(m.Content)
		joined.WriteString("\n")
	}
	if !strings.Contains(joined.String(), seedTitle) {
		t.Fatalf("会话未检索到主库预置案例 %q:\n%s", seedTitle, joined.String())
	}

	// 2) 自动归档走主库，HTTP /api/v1/incident-cases 用主库仓储可读回同一条。
	h := hertzserver.New()
	handler.RegisterIncident(h, &handler.IncidentDeps{Cases: serverStore})

	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/incident-cases?limit=200", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET incident-cases status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env casesListEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("parse incident-cases response: %v (%s)", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("incident-cases biz code=%d body=%s", env.Code, rec.Body.String())
	}
	var archived *incident.Case
	for i := range env.Data.Cases {
		if env.Data.Cases[i].SessionID == sessionID {
			archived = &env.Data.Cases[i]
			break
		}
	}
	if archived == nil {
		t.Fatalf("HTTP 案例列表未读回 diagagent 归档的会话 %s（total=%d）",
			sessionID, env.Data.Total)
	}
	if archived.SourceType != incident.SourceDiagSession || archived.SourceID != sessionID {
		t.Fatalf("归档案例 source=%s/%s want %s/%s",
			archived.SourceType, archived.SourceID, incident.SourceDiagSession, sessionID)
	}
	if archived.Title == "" || !strings.Contains(archived.ExecutionRecord, "iowait") {
		t.Fatalf("归档案例字段不完整: title=%q exec=%q", archived.Title, archived.ExecutionRecord)
	}
	hasAgentTag := false
	for _, tag := range archived.Tags {
		if tag == "diagagent" {
			hasAgentTag = true
			break
		}
	}
	if !hasAgentTag {
		t.Fatalf("归档案例应带 diagagent 标签: %v", archived.Tags)
	}

	// 3) HTTP 检索也读同一主库：搜 iowait 能命中预置案例。
	searchRec := ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/incident-cases/search?q=iowait&limit=50", nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET incident-cases/search status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var searchEnv casesListEnvelope
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchEnv); err != nil {
		t.Fatalf("parse search response: %v (%s)", err, searchRec.Body.String())
	}
	foundSeed := false
	for _, c := range searchEnv.Data.Cases {
		if c.ID == seed.ID {
			foundSeed = true
			break
		}
	}
	if !foundSeed {
		t.Fatalf("HTTP 检索未命中主库预置案例 %q", seed.ID)
	}
}

func TestSharedDBCaseFlowSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ai-service.db")
	runSharedCaseFlow(t, "sqlite",
		&conf.DatabaseConfig{Driver: "sqlite", DBName: dbPath},
		map[string]any{"db_path": dbPath})
}

func testDSN(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func TestSharedDBCaseFlowMySQL(t *testing.T) {
	dsn := testDSN("TEST_MYSQL_DSN", "AI_SERVICE_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN 未设置：跳过真实 MySQL 主库同源集成用例")
	}
	runSharedCaseFlow(t, "mysql",
		&conf.DatabaseConfig{Driver: "mysql", DSN: dsn},
		map[string]any{"driver": "mysql", "dsn": dsn})
}

func TestSharedDBCaseFlowPostgres(t *testing.T) {
	dsn := testDSN("TEST_POSTGRES_DSN", "AI_SERVICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN 未设置：跳过真实 Postgres 主库同源集成用例")
	}
	runSharedCaseFlow(t, "postgres",
		&conf.DatabaseConfig{Driver: "postgres", DSN: dsn},
		map[string]any{"driver": "postgres", "dsn": dsn})
}
