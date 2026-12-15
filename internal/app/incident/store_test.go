package incident

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "cases.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustCreate(t *testing.T, s *Store, c *Case) *Case {
	t.Helper()
	if err := s.Create(context.Background(), c); err != nil {
		t.Fatalf("create: %v", err)
	}
	return c
}

// 落库 → 读取 → 更新 → 阶段重算：整链字段与 evidence_id 集合端到端保持。
func TestCreateGetUpdateRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	c := mustCreate(t, s, &Case{
		ProjectID:       3,
		Title:           "磁盘 iowait 飙高",
		Phenomenon:      "业务写延迟飙升，iowait 持续 >90%",
		EvidenceIDs:     []string{"ev_001", "ev_002", "ev_003", "ev_002", ""},
		RootCause:       "",
		ExecutionRecord: `{"report":"sda 队列饱和"}`,
		Verification:    Verification{Status: VerifyUnverified},
		Tags:            []string{"io", "disk"},
		RunbookRef:      "runbook-io-slow",
		TaskIDs:         []string{"12"},
		SourceType:      SourceManageTask,
		SourceID:        "12",
	})
	// 去空去重：evidence_ids 端到端为 3 条。
	if len(c.EvidenceIDs) != 3 {
		t.Fatalf("evidence 去重错误: %v", c.EvidenceIDs)
	}
	if c.Partial != true {
		t.Fatalf("草稿应 partial=true: %+v", c.StagesCompleted)
	}
	if c.CreatedAt.IsZero() || c.UpdatedAt.IsZero() {
		t.Fatalf("时间戳应回填: created=%v updated=%v", c.CreatedAt, c.UpdatedAt)
	}

	got, err := s.Get(ctx, c.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != c.Title || len(got.EvidenceIDs) != 3 ||
		got.RunbookRef != "runbook-io-slow" || got.ProjectID != 3 {
		t.Fatalf("round-trip 字段丢失: %+v", got)
	}
	// 阶段：phenomenon/evidence/execution 打通，root_cause/plan/verification 未打通。
	wantStages := map[string]bool{
		StagePhenomenon: true, StageEvidence: true, StageExecution: true,
	}
	if len(got.StagesCompleted) != 3 {
		t.Fatalf("阶段数=%d want 3: %v", len(got.StagesCompleted), got.StagesCompleted)
	}
	for _, st := range got.StagesCompleted {
		if !wantStages[st] {
			t.Fatalf("意外阶段 %q: %v", st, got.StagesCompleted)
		}
	}

	// 复核补全根因 + 标 verified → 阶段重算，partial 仍 true（plan 未打通）。
	rc := "sda 设备队列深度饱和，elevated by 日志写入"
	st := VerifyVerified
	updated, err := s.Update(ctx, c.ID, Patch{RootCause: &rc, VerificationStatus: &st})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.RootCause != rc || updated.Verification.Status != VerifyVerified {
		t.Fatalf("更新未生效: %+v", updated)
	}
	if !containsStage(updated, StageRootCause) || !containsStage(updated, StageVerification) {
		t.Fatalf("阶段未重算: %v", updated.StagesCompleted)
	}
	if updated.Partial != true {
		t.Fatal("plan 未打通时 partial 必须保持 true")
	}
	if updated.UpdatedAt.Before(c.UpdatedAt) {
		t.Fatal("updated_at 应前进")
	}
}

func containsStage(c *Case, stage string) bool {
	for _, s := range c.StagesCompleted {
		if s == stage {
			return true
		}
	}
	return false
}

// 项目作用域：错项目读/列表不可见（越权按不存在处理，不泄露存在性）。
func TestProjectScoping(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p1, p2 := uint64(1), uint64(2)

	mustCreate(t, s, &Case{ProjectID: p1, Title: "项目一案例",
		Verification: Verification{Status: VerifyUnverified}})
	other := mustCreate(t, s, &Case{ProjectID: p2, Title: "项目二案例",
		Verification: Verification{Status: VerifyUnverified}})

	if _, err := s.GetScoped(ctx, other.ID, &p1); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("跨项目读必须按不存在处理: %v", err)
	}
	got, err := s.GetScoped(ctx, other.ID, &p2)
	if err != nil || got.ID != other.ID {
		t.Fatalf("本项目读失败: %v %+v", err, got)
	}
	list, total, err := s.List(ctx, ListFilter{ProjectID: &p1})
	if err != nil || total != 1 || len(list) != 1 || list[0].ProjectID != p1 {
		t.Fatalf("列表作用域错误: total=%d len=%d err=%v", total, len(list), err)
	}
	// 不带 project_id = 全量可见（管理面）。
	_, all, err := s.List(ctx, ListFilter{})
	if err != nil || all != 2 {
		t.Fatalf("无过滤列表应见全部: total=%d err=%v", all, err)
	}
}

// 判据 2 前半：词法检索命中相似案例、无关案例不进结果；tags/runbook 过滤可用。
func TestSearchSimilarCase(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	similar := mustCreate(t, s, &Case{
		Title:        "磁盘 iowait 飙高导致写超时",
		Phenomenon:   "业务写延迟飙升，iowait 持续 95%，磁盘队列饱和",
		EvidenceIDs:  []string{"ev_001"},
		Tags:         []string{"io"},
		RunbookRef:   "runbook-io-slow",
		Verification: Verification{Status: VerifyVerified, Conclusion: "换盘后恢复"},
	})
	mustCreate(t, s, &Case{
		Title:        "TCP 重传导致接口抖动",
		Phenomenon:   "net.tcp_retrans 激增，接口超时",
		Tags:         []string{"net"},
		Verification: Verification{Status: VerifyUnverified},
	})

	hits, err := s.Search(ctx, SearchInput{Q: "iowait 磁盘 延迟", Limit: 5})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != similar.ID {
		t.Fatalf("相似案例应命中且仅命中它: %+v", hits)
	}
	if hits[0].Score <= 0 {
		t.Fatal("命中应带正分")
	}

	// tags 过滤：io 标签下检索。
	hits, err = s.Search(ctx, SearchInput{Q: "超时", Tags: []string{"io"}, Limit: 5})
	if err != nil || len(hits) != 1 || hits[0].ID != similar.ID {
		t.Fatalf("tags 过滤错误: %d %v", len(hits), err)
	}
	// runbook 过滤。
	hits, err = s.Search(ctx, SearchInput{Q: "iowait", RunbookRef: "runbook-io-slow"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("runbook 过滤错误: %d %v", len(hits), err)
	}
	// q 为空 = 过滤列表（不打分）。
	hits, err = s.Search(ctx, SearchInput{Tags: []string{"net"}})
	if err != nil || len(hits) != 1 || hits[0].Title != "TCP 重传导致接口抖动" {
		t.Fatalf("空 q 过滤列表错误: %+v %v", hits, err)
	}
	// 无命中不返回零分案例（不编造相似度）。
	hits, err = s.Search(ctx, SearchInput{Q: "完全无关的量子纠缠问题"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("无关查询应无结果: %+v %v", hits, err)
	}
}

// embedding 可用时按余弦重排；失败回退词法序（降级可见）。
func TestSearchEmbeddingRerank(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	a := mustCreate(t, s, &Case{Title: "延迟案例甲", Phenomenon: "接口延迟高",
		Verification: Verification{Status: VerifyUnverified}})
	b := mustCreate(t, s, &Case{Title: "延迟案例乙", Phenomenon: "延迟抖动明显",
		Verification: Verification{Status: VerifyUnverified}})

	// 词法序：候选按 updated_at 倒序（b 更新）→ b 在前。
	hits, err := s.Search(ctx, SearchInput{Q: "延迟"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("词法检索: %d %v", len(hits), err)
	}
	if hits[0].ID != b.ID {
		t.Fatalf("词法序应 b 先: %s", hits[0].ID)
	}

	// 假 embedder：查询向量与案例甲文本向量同向 → 甲重排到第一。
	s.SetEmbedder(&fakeEmbedder{alignWithFirst: true})
	hits, err = s.Search(ctx, SearchInput{Q: "延迟"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("重排检索: %d %v", len(hits), err)
	}
	if hits[0].ID != a.ID {
		t.Fatalf("embedding 重排后应甲先: %s", hits[0].ID)
	}

	// embedder 失败：回退词法序（b 先），不留死错误。
	s.SetEmbedder(&fakeEmbedder{fail: true})
	hits, err = s.Search(ctx, SearchInput{Q: "延迟"})
	if err != nil || hits[0].ID != b.ID {
		t.Fatalf("embed 失败应回词法序: %+v %v", hits, err)
	}
}

type fakeEmbedder struct {
	fail           bool
	alignWithFirst bool
}

func (f *fakeEmbedder) Enabled() bool { return !f.fail }

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if f.fail {
		return nil, errors.New("embed down")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		if f.alignWithFirst && i == 1 {
			out[i] = []float32{1, 0} // 第一个案例与查询同向
			continue
		}
		out[i] = []float32{0, 1}
	}
	return out, nil
}

// 自动归档幂等：同 source upsert 只有一行；人工补全不被空草稿抹掉；
// verified 不被归档降级。
func TestUpsertBySourceIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	draft := func(report string, ev []string) *Case {
		return &Case{
			Title:           "诊断 10.0.0.7：负载高",
			Phenomenon:      "目标机 10.0.0.7\n问题: 负载高",
			EvidenceIDs:     ev,
			ExecutionRecord: `{"report":"` + report + `"}`,
			Verification:    Verification{Status: VerifyUnverified},
			SessionID:       "sess1",
			SourceType:      SourceDiagSession,
			SourceID:        "sess1",
		}
	}
	first, err := s.UpsertBySource(ctx, draft("round1", []string{"ev_001"}))
	if err != nil {
		t.Fatalf("upsert#1: %v", err)
	}
	second, err := s.UpsertBySource(ctx, draft("round2", []string{"ev_001", "ev_002"}))
	if err != nil {
		t.Fatalf("upsert#2: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("同 source 应同案例: %s vs %s", first.ID, second.ID)
	}
	_, total, err := s.List(ctx, ListFilter{})
	if err != nil || total != 1 {
		t.Fatalf("应只有 1 行: total=%d err=%v", total, err)
	}
	if len(second.EvidenceIDs) != 2 {
		t.Fatalf("证据集应合并: %v", second.EvidenceIDs)
	}

	// 人工补全根因/计划 → 再归档（空字段草稿）不被抹掉。
	rc, plan := "根因X", "计划Y"
	if _, err := s.Update(ctx, first.ID, Patch{RootCause: &rc, Plan: &plan}); err != nil {
		t.Fatalf("人工更新: %v", err)
	}
	st := VerifyVerified
	if _, err := s.Update(ctx, first.ID, Patch{VerificationStatus: &st}); err != nil {
		t.Fatalf("标 verified: %v", err)
	}
	merged, err := s.UpsertBySource(ctx, draft("round3", nil))
	if err != nil {
		t.Fatalf("upsert#3: %v", err)
	}
	if merged.RootCause != rc || merged.Plan != plan {
		t.Fatalf("人工补全被抹掉: %+v", merged)
	}
	if merged.Verification.Status != VerifyVerified {
		t.Fatalf("verified 不应被归档降级: %s", merged.Verification.Status)
	}
	if merged.ExecutionRecord == "" || merged.ExecutionRecord == `{"report":"round2"}` {
		// 执行记录应被草稿覆盖为 round3。
		t.Fatalf("执行记录未更新: %s", merged.ExecutionRecord)
	}
}

// 保留期（判据 3）：配置低于 180 天按 180 执行；超期案例被清扫、未超期保留。
func TestSweepRetention(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// 策略下限：配置 30 天 → 按 180 天执行（不可配置突破）。
	if got := RetentionDays(30); got != MinRetentionDays {
		t.Fatalf("RetentionDays(30)=%d want %d", got, MinRetentionDays)
	}
	if got := RetentionDays(365); got != 365 {
		t.Fatalf("RetentionDays(365)=%d", got)
	}

	old := mustCreate(t, s, &Case{Title: "超期案例",
		Verification: Verification{Status: VerifyUnverified}})
	fresh := mustCreate(t, s, &Case{Title: "新鲜案例",
		Verification: Verification{Status: VerifyUnverified}})
	// 回拨 created_at 至 200 天前（超出 180 天保留期）。
	long := time.Now().UTC().AddDate(0, 0, -200)
	if err := s.db.Exec("UPDATE incident_cases SET created_at = ? WHERE id = ?",
		long, old.ID).Error; err != nil {
		t.Fatalf("回拨 created_at: %v", err)
	}

	n, err := s.SweepRetention(ctx, 0) // 0 → 按下限 180 天
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Fatalf("应删 1 条，实删 %d", n)
	}
	if _, err := s.Get(ctx, old.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("超期案例应删除: %v", err)
	}
	if _, err := s.Get(ctx, fresh.ID); err != nil {
		t.Fatalf("未超期案例应保留: %v", err)
	}
}

// 周期清扫：启动先扫一次并回调，ctx 取消退出。
func TestRunRetentionSweeper(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	mustCreate(t, s, &Case{Title: "将被回拨", Verification: Verification{Status: VerifyUnverified}})
	s.db.Exec("UPDATE incident_cases SET created_at = ?",
		time.Now().UTC().AddDate(0, 0, -400))

	sweeps := make(chan int64, 4)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		s.RunRetentionSweeper(runCtx, 180, time.Hour, func(n int64, err error) {
			if err != nil {
				t.Errorf("sweep 回调带错: %v", err)
			}
			sweeps <- n
		})
		close(done)
	}()
	select {
	case n := <-sweeps:
		if n != 1 {
			t.Fatalf("启动首扫应删 1 条，实删 %d", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("启动首扫未在 3s 内完成")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 取消后 sweeper 未退出")
	}
}

// #16 主库同源入口：incident.Open 支持 sqlite/mysql/postgres 三驱动配置
// （sqlite 走与主库同一 DSN/池口径；mysql/postgres 配置错误显式报错，不静默）。
func TestOpenWithDatabaseConfig(t *testing.T) {
	t.Run("sqlite config 路径可用", func(t *testing.T) {
		s, err := Open(&conf.DatabaseConfig{
			Driver: "sqlite",
			DBName: filepath.Join(t.TempDir(), "nested", "cases.db"),
		})
		if err != nil {
			t.Fatalf("Open sqlite: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		mustCreate(t, s, &Case{Title: "sqlite 配置路径案例",
			Verification: Verification{Status: VerifyUnverified}})
		if got := listLen(t, s); got != 1 {
			t.Fatalf("cases=%d want 1", got)
		}
	})

	t.Run("空配置/非法驱动报错", func(t *testing.T) {
		if _, err := Open(nil); err == nil {
			t.Fatal("nil 配置必须报错")
		}
		if _, err := Open(&conf.DatabaseConfig{Driver: "sqlite"}); err == nil {
			t.Fatal("sqlite 空路径必须报错")
		}
		if _, err := Open(&conf.DatabaseConfig{Driver: "oracle", DSN: "x"}); err == nil ||
			!strings.Contains(err.Error(), "oracle") {
			t.Fatalf("非法驱动应显式报错: %v", err)
		}
	})

	t.Run("mysql 配置路径构造失败显式报错", func(t *testing.T) {
		_, err := Open(&conf.DatabaseConfig{Driver: "mysql", User: "ai", DBName: "ai"})
		if err == nil || !strings.Contains(err.Error(), "mysql") {
			t.Fatalf("缺 host 的 mysql 配置应显式失败: %v", err)
		}
	})

	t.Run("postgres 配置路径连接失败显式报错", func(t *testing.T) {
		_, err := Open(&conf.DatabaseConfig{
			Driver: "postgres",
			DSN:    "host=127.0.0.1 port=1 user=ai password=x dbname=ai connect_timeout=1 sslmode=disable",
		})
		if err == nil || !strings.Contains(err.Error(), "postgres") {
			t.Fatalf("不可达 postgres 应显式失败: %v", err)
		}
	})
}

func listLen(t *testing.T, s *Store) int {
	t.Helper()
	cases, _, err := s.List(context.Background(), ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return len(cases)
}
