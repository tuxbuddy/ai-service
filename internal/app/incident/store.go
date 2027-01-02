package incident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/logx"
	"gorm.io/gorm"

	"github.com/tuxbuddy/ai-service/internal/app/rag"
	"github.com/tuxbuddy/ai-service/internal/conf"
	diagmodel "github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
)

// candidateCap 检索候选窗口上限：案例量受保留期约束（180 天滚动），
// 单机数百条量级下全窗口打分仍是毫秒级；超过窗口的更早案例不参与本轮
// 检索（按 updated_at 倒序截断）——规模增长后的分片/FTS 化记为后续项。
const candidateCap = 500

// defaultSearchLimit 检索缺省返回条数。
const defaultSearchLimit = 20

// Embedder 可选向量重排（internal/app/embed.Client 满足该接口）。
// 未配置或调用失败时检索保持词法序——不静默冒充语义检索。
type Embedder interface {
	Enabled() bool
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Store 案例仓储（GORM；主库由 repo/db 提供，diagagent 等独立进程经 Open
// 按主服务同一 driver/DSN 打开同一份库——sqlite 时共享同文件，mysql/postgres
// 时直连主库）。
type Store struct {
	db *gorm.DB
	// embedder 启动期设置一次，之后只读（SetEmbedder 在提供服务前调用）。
	embedder Embedder
}

// NewStore 用既有 *gorm.DB 构造仓储（主服务入口）。
func NewStore(g *gorm.DB) *Store { return &Store{db: g} }

// Open 按主服务同源配置（driver sqlite/mysql/postgres + DSN/分项）打开案例库
// 并 AutoMigrate（幂等）。diagagent 等独立进程用它与主服务读写同一份案例：
// 主库为 sqlite 时共享同一文件（WAL + busy_timeout 跨进程并发），主库为
// mysql/postgres 时直连同一主库。空/非法配置返回错误——能力未配置时不静默
// 造一个看不见的孤库。
func Open(cfg *conf.DatabaseConfig) (*Store, error) {
	if cfg == nil {
		return nil, errors.New("incident: 数据库配置为空")
	}
	normalized := *cfg
	normalized.Driver = strings.ToLower(strings.TrimSpace(cfg.Driver))
	switch normalized.Driver {
	case "sqlite":
		// 兼容调用方用 DSN 字段传 sqlite 路径/DSN 的写法。
		if strings.TrimSpace(normalized.DBName) == "" && strings.TrimSpace(normalized.DSN) != "" {
			normalized.DBName = strings.TrimSpace(normalized.DSN)
			normalized.DSN = ""
		}
		if strings.TrimSpace(normalized.DBName) == "" {
			return nil, errors.New("incident: sqlite 路径为空")
		}
	case "mysql", "postgres":
		// mysql/postgres：DSN 与分项由 db.Open 按主库同一口径消费。
	default:
		return nil, fmt.Errorf("incident: 不支持的数据库驱动 %q（需 sqlite/mysql/postgres）", cfg.Driver)
	}
	g, err := db.Open(&normalized)
	if err != nil {
		return nil, fmt.Errorf("incident: 打开案例库(%s): %w", normalized.Driver, err)
	}
	if err := g.AutoMigrate(&model.IncidentCase{}); err != nil {
		if sqlDB, derr := g.DB(); derr == nil {
			_ = sqlDB.Close()
		}
		return nil, fmt.Errorf("incident: migrate: %w", err)
	}
	return NewStore(g), nil
}

// OpenSQLite 以 sqlite 文件打开案例库并 AutoMigrate（兼容旧入口：路径指向
// 与 ai-service 主库相同的 sqlite 时，两侧读写同一份案例）。
// 空路径返回错误——能力未配置时不静默造一个看不见的孤库。
func OpenSQLite(path string) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("incident: sqlite 路径为空")
	}
	return Open(&conf.DatabaseConfig{Driver: "sqlite", DBName: path})
}

// Close 关闭底层连接（独立进程/测试用；主服务连接由 bootstrap 托管）。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// SetEmbedder 设置向量重排（nil/未启用 = 纯词法）。启动期调用一次。
func (s *Store) SetEmbedder(e Embedder) { s.embedder = e }

// ---------- CRUD ----------

// Create 新建案例（规整 + 阶段重算 + 落库）。
func (s *Store) Create(ctx context.Context, c *Case) error {
	if c == nil {
		return fmt.Errorf("%w: 案例为空", ErrValidation)
	}
	if err := c.normalize(); err != nil {
		return err
	}
	row := toRow(c)
	if err := s.db.WithContext(ctx).Create(row).Error; err != nil {
		return err
	}
	// 时间戳由 GORM 写在 row 上，回拷保证 API 响应不是零值。
	c.CreatedAt, c.UpdatedAt = row.CreatedAt, row.UpdatedAt
	return nil
}

// Get 按 id 取案例；不存在返回 gorm.ErrRecordNotFound。
func (s *Store) Get(ctx context.Context, id string) (*Case, error) {
	var row model.IncidentCase
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&row).Error; err != nil {
		return nil, err
	}
	return fromRow(&row), nil
}

// GetScoped 按 id 取案例并做项目作用域校验；越权/不存在统一按
// gorm.ErrRecordNotFound 返回（不泄露他项目案例是否存在）。
func (s *Store) GetScoped(ctx context.Context, id string, projectID *uint64) (*Case, error) {
	c, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if projectID != nil && c.ProjectID != *projectID {
		return nil, gorm.ErrRecordNotFound
	}
	return c, nil
}

// Patch 更新补丁：nil 字段保持原值（可清空场景由调用方传空串指针表示）。
// StagesCompleted/Partial 不进补丁：阶段标注按字段内容单源重算。
type Patch struct {
	Title                  *string
	Phenomenon             *string
	RootCause              *string
	Plan                   *string
	ExecutionRecord        *string
	VerificationStatus     *string
	VerificationConclusion *string
	RunbookRef             *string
	EvidenceIDs            *[]string
	TaskIDs                *[]string
	Tags                   *[]string
	ProjectID              *uint64
}

// Update 局部更新；返回更新后的案例（阶段标注按合并结果重算）。
func (s *Store) Update(ctx context.Context, id string, patch Patch) (*Case, error) {
	c, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.Title != nil {
		c.Title = *patch.Title
	}
	if patch.Phenomenon != nil {
		c.Phenomenon = *patch.Phenomenon
	}
	if patch.RootCause != nil {
		c.RootCause = *patch.RootCause
	}
	if patch.Plan != nil {
		c.Plan = *patch.Plan
	}
	if patch.ExecutionRecord != nil {
		c.ExecutionRecord = *patch.ExecutionRecord
	}
	if patch.VerificationStatus != nil {
		c.Verification.Status = *patch.VerificationStatus
	}
	if patch.VerificationConclusion != nil {
		c.Verification.Conclusion = *patch.VerificationConclusion
	}
	if patch.RunbookRef != nil {
		c.RunbookRef = *patch.RunbookRef
	}
	if patch.EvidenceIDs != nil {
		c.EvidenceIDs = *patch.EvidenceIDs
	}
	if patch.TaskIDs != nil {
		c.TaskIDs = *patch.TaskIDs
	}
	if patch.Tags != nil {
		c.Tags = *patch.Tags
	}
	if patch.ProjectID != nil {
		c.ProjectID = *patch.ProjectID
	}
	// StagesCompleted 不接受外部直写：字段变化后按单源口径重算
	//（否则「阶段标注」与字段内容可以互相矛盾）。
	if err := c.normalize(); err != nil {
		return nil, err
	}
	row := toRow(c)
	if err := s.db.WithContext(ctx).Save(row).Error; err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = row.CreatedAt, row.UpdatedAt
	return c, nil
}

// ListFilter 列表过滤（project/runbook 走 SQL，tags 在内存做全包含匹配）。
type ListFilter struct {
	IncludeRemediation bool `json:"-"`
	ProjectID          *uint64
	Tags               []string
	RunbookRef         string
	Limit              int
	Offset             int
}

// List 案例列表（updated_at 倒序）；返回列表与过滤后总数。
func (s *Store) List(ctx context.Context, f ListFilter) ([]*Case, int64, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := s.db.WithContext(ctx).Model(&model.IncidentCase{})
	q = applyScope(q, f.ProjectID, f.RunbookRef)
	if !f.IncludeRemediation || f.ProjectID == nil {
		q = q.Where("source_type <> ?", SourceRemediation)
	}

	// 无 tags 过滤：SQL 分页 + 计数（大列表不拉全量行）。
	if len(f.Tags) == 0 {
		var total int64
		if err := q.Count(&total).Error; err != nil {
			return nil, 0, err
		}
		var rows []model.IncidentCase
		if err := q.Order("updated_at DESC").Limit(limit).Offset(max(f.Offset, 0)).Find(&rows).Error; err != nil {
			return nil, 0, err
		}
		return fromRows(rows), total, nil
	}

	// 带 tags：候选窗口内内存过滤分页（候选受 candidateCap 约束，见包注释）。
	var rows []model.IncidentCase
	if err := q.Order("updated_at DESC").Limit(candidateCap).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	all := filterTags(fromRows(rows), f.Tags)
	total := int64(len(all))
	off := max(f.Offset, 0)
	if off >= len(all) {
		return []*Case{}, total, nil
	}
	end := off + limit
	if end > len(all) {
		end = len(all)
	}
	return all[off:end], total, nil
}

// SearchInput 检索入参（判据 2：q + tags + limit + 项目/Runbook 过滤）。
type SearchInput struct {
	IncludeRemediation bool `json:"-"`
	Q                  string
	Tags               []string
	ProjectID          *uint64
	RunbookRef         string
	Limit              int
}

// Search 案例检索：词法打分（rag.Tokenize 与知识库同口径的词表）+ 可选
// embedding 重排。q 为空时退化为过滤列表（updated_at 倒序）。
func (s *Store) Search(ctx context.Context, in SearchInput) ([]*Case, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > 100 {
		limit = 100
	}
	q := s.db.WithContext(ctx).Model(&model.IncidentCase{})
	q = applyScope(q, in.ProjectID, in.RunbookRef)
	if !in.IncludeRemediation || in.ProjectID == nil {
		q = q.Where("source_type <> ?", SourceRemediation)
	}
	var rows []model.IncidentCase
	if err := q.Order("updated_at DESC").Limit(candidateCap).Find(&rows).Error; err != nil {
		return nil, err
	}
	cands := filterTags(fromRows(rows), in.Tags)

	query := strings.TrimSpace(in.Q)
	if query == "" {
		if len(cands) > limit {
			cands = cands[:limit]
		}
		return cands, nil
	}

	tokens := rag.Tokenize(query)
	if len(tokens) == 0 {
		if len(cands) > limit {
			cands = cands[:limit]
		}
		return cands, nil
	}
	scored := make([]*Case, 0, len(cands))
	for _, c := range cands {
		if sc := lexicalScore(c, tokens); sc > 0 {
			c.Score = sc
			scored = append(scored, c)
		}
	}
	// 分数降序；同分按 updated_at 新者先（候选本身已按此序，稳定排序保序）。
	sort.SliceStable(scored, func(i, j int) bool { return scored[i].Score > scored[j].Score })
	if len(scored) > candidateCap {
		scored = scored[:candidateCap]
	}
	scored = s.rerankEmbed(ctx, in.Q, scored)
	if len(scored) > limit {
		scored = scored[:limit]
	}
	return scored, nil
}

// lexicalScore 词法打分：标题命中 ×2、标签 ×1.5、正文（现象/根因/计划/执行）
// ×1——只用于排序，不对外承诺「相关度百分比」（与 rag 包同一口径）。
func lexicalScore(c *Case, tokens []string) float64 {
	title := strings.ToLower(c.Title)
	tags := strings.ToLower(strings.Join(c.Tags, " "))
	body := strings.ToLower(strings.Join([]string{
		c.Phenomenon, c.RootCause, c.Plan, clip(c.ExecutionRecord, 8192),
		c.RunbookRef, c.SessionID,
	}, " "))
	var score float64
	for _, tok := range tokens {
		switch {
		case strings.Contains(title, tok):
			score += 2
		case strings.Contains(tags, tok):
			score += 1.5
		case strings.Contains(body, tok):
			score += 1
		}
	}
	return score
}

// rerankEmbed embedding 可用时按「查询↔案例文本」余弦相似度重排；调用失败
// 保持词法序并留痕（降级可见，不静默）。
func (s *Store) rerankEmbed(ctx context.Context, query string, cases []*Case) []*Case {
	e := s.embedder
	if e == nil || !e.Enabled() || len(cases) < 2 {
		return cases
	}
	texts := make([]string, 0, len(cases)+1)
	texts = append(texts, query)
	for _, c := range cases {
		texts = append(texts, strings.Join([]string{c.Title, c.Phenomenon, c.RootCause}, "\n"))
	}
	vecs, err := e.Embed(ctx, texts)
	if err != nil || len(vecs) != len(texts) {
		logx.Default().Warn("incident case embedding rerank skipped, lexical order kept",
			logx.ErrKey, err)
		return cases
	}
	qv := vecs[0]
	type ranked struct {
		c     *Case
		cos   float64
		order int
	}
	rs := make([]ranked, 0, len(cases))
	for i, c := range cases {
		rs = append(rs, ranked{c: c, cos: cosine(qv, vecs[i+1]), order: i})
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].cos != rs[j].cos {
			return rs[i].cos > rs[j].cos
		}
		return rs[i].order < rs[j].order
	})
	out := make([]*Case, 0, len(cases))
	for _, r := range rs {
		out = append(out, r.c)
	}
	return out
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		dot += float64(a[i]) * float64(b[i])
	}
	for _, v := range a {
		na += float64(v) * float64(v)
	}
	for _, v := range b {
		nb += float64(v) * float64(v)
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// UpsertBySource 按 (source_type, source_id) 幂等落库：已存在则合并更新
// （自动归档的「创建/更新草稿」语义），否则创建。合并规则：
//   - 草稿非空字段覆盖；草稿为空的字段保留既有值（不抹掉人工补全）；
//   - 既有 verification=verified 时不被草稿降级（人工复核结论优先）。
func (s *Store) UpsertBySource(ctx context.Context, c *Case) (*Case, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: 案例为空", ErrValidation)
	}
	if err := c.normalize(); err != nil {
		return nil, err
	}
	var existing model.IncidentCase
	err := s.db.WithContext(ctx).
		Where("source_type = ? AND source_id = ?", c.SourceType, c.SourceID).
		First(&existing).Error
	if gormx.IsNotFound(err) {
		row := toRow(c)
		if err := s.db.WithContext(ctx).Create(row).Error; err != nil {
			return nil, err
		}
		c.CreatedAt, c.UpdatedAt = row.CreatedAt, row.UpdatedAt
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	cur := fromRow(&existing)
	mergeDraft(cur, c)
	if err := cur.normalize(); err != nil {
		return nil, err
	}
	row := toRow(cur)
	if err := s.db.WithContext(ctx).Save(row).Error; err != nil {
		return nil, err
	}
	cur.CreatedAt, cur.UpdatedAt = row.CreatedAt, row.UpdatedAt
	return cur, nil
}

// mergeDraft 把归档草稿 d 合并进既有案例 cur（见 UpsertBySource 规则）。
func mergeDraft(cur, d *Case) {
	if d.Title != "" {
		cur.Title = d.Title
	}
	if d.Phenomenon != "" {
		cur.Phenomenon = d.Phenomenon
	}
	if len(d.EvidenceIDs) > 0 {
		cur.EvidenceIDs = dedupNonEmpty(append(cur.EvidenceIDs, d.EvidenceIDs...))
	}
	if d.RootCause != "" && cur.RootCause == "" {
		cur.RootCause = d.RootCause
	}
	if d.Plan != "" && cur.Plan == "" {
		cur.Plan = d.Plan
	}
	if d.ExecutionRecord != "" {
		cur.ExecutionRecord = d.ExecutionRecord
	}
	if len(d.TaskIDs) > 0 {
		cur.TaskIDs = dedupNonEmpty(append(cur.TaskIDs, d.TaskIDs...))
	}
	if d.SessionID != "" {
		cur.SessionID = d.SessionID
	}
	if len(d.Tags) > 0 {
		cur.Tags = dedupNonEmpty(append(cur.Tags, d.Tags...))
	}
	if cur.Verification.Status != VerifyVerified {
		cur.Verification = d.Verification
	}
	if cur.RunbookRef == "" {
		cur.RunbookRef = d.RunbookRef
	}
}

// ---------- 保留期（判据 3） ----------

// RetentionDays 规整保留期配置：小于最短保留期（180 天，TuxBuddy#12 诊断
// 结论留存策略）一律按最短保留期执行——策略下限不可被配置突破。
func RetentionDays(configured int) int {
	if configured < MinRetentionDays {
		return MinRetentionDays
	}
	return configured
}

// SweepRetention 删除创建时间早于保留期的案例，返回删除条数。
func (s *Store) SweepRetention(ctx context.Context, retentionDays int) (int64, error) {
	days := RetentionDays(retentionDays)
	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	res := s.db.WithContext(ctx).
		Where("created_at < ?", cutoff).
		Delete(&model.IncidentCase{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// RunRetentionSweeper 周期清扫循环（阻塞；启动先扫一次，之后每 interval 一轮，
// ctx 取消返回）。onSweep 每轮回调（删除条数/错误）——metric/日志由调用方挂。
func (s *Store) RunRetentionSweeper(ctx context.Context, retentionDays int, interval time.Duration, onSweep func(int64, error)) {
	if interval <= 0 {
		interval = time.Hour
	}
	run := func() {
		n, err := s.SweepRetention(ctx, retentionDays)
		if onSweep != nil {
			onSweep(n, err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// ---------- 内部映射 ----------

func applyScope(q *gorm.DB, projectID *uint64, runbookRef string) *gorm.DB {
	if projectID != nil {
		q = q.Where("project_id = ?", *projectID)
	}
	if runbookRef != "" {
		q = q.Where("runbook_ref = ?", runbookRef)
	}
	return q
}

func filterTags(cases []*Case, tags []string) []*Case {
	if len(tags) == 0 {
		return cases
	}
	want := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.TrimSpace(t); t != "" {
			want = append(want, t)
		}
	}
	if len(want) == 0 {
		return cases
	}
	out := make([]*Case, 0, len(cases))
	for _, c := range cases {
		have := map[string]bool{}
		for _, t := range c.Tags {
			have[t] = true
		}
		ok := true
		for _, t := range want {
			if !have[t] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

func toRow(c *Case) *model.IncidentCase {
	return &model.IncidentCase{
		ID:                     c.ID,
		ProjectID:              c.ProjectID,
		Title:                  c.Title,
		Phenomenon:             c.Phenomenon,
		EvidenceIDs:            marshalIDs(c.EvidenceIDs),
		RootCause:              c.RootCause,
		Plan:                   c.Plan,
		ExecutionRecord:        c.ExecutionRecord,
		VerificationStatus:     c.Verification.Status,
		VerificationConclusion: c.Verification.Conclusion,
		TaskIDs:                marshalIDs(c.TaskIDs),
		SessionID:              c.SessionID,
		SourceType:             c.SourceType,
		SourceID:               c.SourceID,
		RunbookRef:             c.RunbookRef,
		Tags:                   marshalIDs(c.Tags),
		StagesCompleted:        marshalIDs(c.StagesCompleted),
		Partial:                c.Partial,
		Conclusion:             marshalConclusion(c.Conclusion),
		CreatedAt:              c.CreatedAt,
		UpdatedAt:              c.UpdatedAt,
	}
}

func fromRow(r *model.IncidentCase) *Case {
	return &Case{
		ID:              r.ID,
		ProjectID:       r.ProjectID,
		Title:           r.Title,
		Phenomenon:      r.Phenomenon,
		EvidenceIDs:     unmarshalIDs(r.EvidenceIDs),
		RootCause:       r.RootCause,
		Plan:            r.Plan,
		ExecutionRecord: r.ExecutionRecord,
		Verification: Verification{
			Status:     r.VerificationStatus,
			Conclusion: r.VerificationConclusion,
		},
		TaskIDs:         unmarshalIDs(r.TaskIDs),
		SessionID:       r.SessionID,
		SourceType:      r.SourceType,
		SourceID:        r.SourceID,
		RunbookRef:      r.RunbookRef,
		Tags:            unmarshalIDs(r.Tags),
		StagesCompleted: unmarshalIDs(r.StagesCompleted),
		Partial:         r.Partial,
		Conclusion:      unmarshalConclusion(r.Conclusion),
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
	}
}

func fromRows(rows []model.IncidentCase) []*Case {
	out := make([]*Case, 0, len(rows))
	for i := range rows {
		out = append(out, fromRow(&rows[i]))
	}
	return out
}

// marshalIDs id 集 → JSON 数组字符串（空集存 "[]" 而非 NULL：读侧口径统一）。
func marshalIDs(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func unmarshalIDs(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		return nil
	}
	return ids
}

// marshalConclusion 结构化结论 → JSON 列（nil 存 ""：读侧按「无结论」处理，
// 不把空对象伪装成结论）。序列化失败同样回 ""（字段固定，失败不可能）。
func marshalConclusion(c *diagmodel.DiagnosisConclusion) string {
	if c == nil {
		return ""
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return string(b)
}

// unmarshalConclusion JSON 列 → 结构化结论（空/坏 JSON 返回 nil——
// 坏数据不阻塞案例读取，但也绝不当成合格结论）。
func unmarshalConclusion(s string) *diagmodel.DiagnosisConclusion {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var c diagmodel.DiagnosisConclusion
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		return nil
	}
	return &c
}
