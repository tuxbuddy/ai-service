package diagagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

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
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cases.db")
	yamlPath := filepath.Join(dir, "diagagent.yaml")
	yaml := "listen: \"\"\nllm:\n  base_url: \"http://127.0.0.1:9/v1\"\n  model: \"m\"\n"
	if err := os.WriteFile(yamlPath, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	// 清掉可能影响 Load 的证据阶段 env。
	t.Setenv("DIAG_EVIDENCE_BASE_URL", "")
	t.Setenv("DIAG_EVIDENCE_TOKEN", "")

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

	// env 缺省：db_path 空 = 案例能力关闭；归档开关缺省为开。
	t.Setenv("DIAG_CASE_DB_PATH", "")
	t.Setenv("DIAG_CASE_AUTO_ARCHIVE", "")
	cfg2, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load#2: %v", err)
	}
	if cfg2.caseStore != nil {
		t.Fatal("db_path 为空时不应打开案例库")
	}
	if !cfg2.autoArchiveEnabled() {
		t.Fatal("归档开关缺省必须为开（issue 意图：默认归档）")
	}
}
