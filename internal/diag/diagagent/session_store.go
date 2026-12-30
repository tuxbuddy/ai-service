package diagagent

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oekit/authx/uidgen"
	"github.com/oekit/concurrency/async"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// SessionStatus 综合诊断会话状态。
type SessionStatus string

const (
	SessionPending SessionStatus = "pending"
	SessionRunning SessionStatus = "running"
	SessionSuccess SessionStatus = "success"
	SessionFailed  SessionStatus = "failed"

	// sessionTTL 是已完成（success/failed）会话在内存中保留的最长时间。
	// 超过后由 cleanupLoop 清理，避免 sessions map 只增不减导致内存泄漏（见 issue IK18NV）。
	sessionTTL = 30 * time.Minute
	// sessionStaleTimeout 是 pending/running 会话超过多久未完成视为僵死可清理。
	sessionStaleTimeout = 1 * time.Hour
	// sessionCleanupInterval 是 cleanupLoop 的清理周期。
	sessionCleanupInterval = 5 * time.Minute
)

// Session 大模型综合诊断会话（异步执行）。
type Session struct {
	ID       string        `json:"id"`
	IP       string        `json:"ip"`
	Question string        `json:"q"`
	Status   SessionStatus `json:"status"`
	Report   string        `json:"report,omitempty"`
	Error    string        `json:"error,omitempty"`
	Trace    string        `json:"trace,omitempty"`
	// EvidenceIDs 会话内核证据编号集（#7 归档元数据）：导出案例时端到端携带。
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
	// CitationReview is generated from the injected records, never decoded from a model reply.
	CitationReview *evidence.CitationReview `json:"citation_review,omitempty"`
	// TaskIDs 会话内执行过的诊断任务 id 集（案例互引用）。
	TaskIDs []string `json:"task_ids,omitempty"`
	// Conclusion 结构化诊断结论（#8 权威块；与 report 并列返回，
	// Valid=false 表示未通过 evidence_id 强制校验——不合格也如实回传）。
	Conclusion *model.DiagnosisConclusion `json:"conclusion,omitempty"`
	// CasesStatus 会话发生时 diagagent 案例库状态（#16 可观测面：
	// enabled/disabled/error；disabled/error 时相似检索与自动归档不可用）。
	CasesStatus string     `json:"cases_status,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

type sessionRecord struct {
	Session
	traceBuf strings.Builder
	mu       sync.Mutex
}

// SessionStore 进程内会话存储。
type SessionStore struct {
	mu          sync.RWMutex
	sessions    map[string]*sessionRecord
	cleanupStop chan struct{}
}

func NewSessionStore() *SessionStore {
	st := &SessionStore{
		sessions:    make(map[string]*sessionRecord),
		cleanupStop: make(chan struct{}),
	}
	// 启动后台清理 goroutine，定期淘汰过期会话，防止 sessions map 无限增长（见 issue IK18NV）。
	async.GoSafe(st.cleanupLoop)
	return st
}

// Stop 停止后台清理 goroutine。进程退出时可不显式调用。
func (st *SessionStore) Stop() {
	select {
	case <-st.cleanupStop:
		// 已关闭，避免重复 close panic。
	default:
		close(st.cleanupStop)
	}
}

// cleanupLoop 定期触发过期会话清理。
func (st *SessionStore) cleanupLoop() {
	ticker := time.NewTicker(sessionCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-st.cleanupStop:
			return
		case <-ticker.C:
			st.evictExpired()
		}
	}
}

// evictExpired 清理过期会话：
//   - 已完成（success/failed）且 FinishedAt 距今超过 sessionTTL
//   - pending/running 且 CreatedAt 距今超过 sessionStaleTimeout（僵死会话）
func (st *SessionStore) evictExpired() {
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, rec := range st.sessions {
		rec.mu.Lock()
		status := rec.Status
		finishedAt := rec.FinishedAt
		createdAt := rec.CreatedAt
		rec.mu.Unlock()
		switch status {
		case SessionSuccess, SessionFailed:
			if finishedAt != nil && now.Sub(*finishedAt) > sessionTTL {
				delete(st.sessions, id)
			}
		default:
			// pending/running：超过 staleTimeout 视为僵死，清理。
			if now.Sub(createdAt) > sessionStaleTimeout {
				delete(st.sessions, id)
			}
		}
	}
}

func newSessionID() (string, error) {
	return uidgen.RandomHexE(16)
}

// Create 登记 pending 会话并返回 ID。
func (st *SessionStore) Create(ip, question string) (*Session, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	rec := &sessionRecord{
		Session: Session{
			ID: id, IP: ip, Question: question,
			Status: SessionPending, CreatedAt: now,
		},
	}
	st.mu.Lock()
	st.sessions[id] = rec
	st.mu.Unlock()
	s := rec.Session
	return &s, nil
}

func (st *SessionStore) getRec(id string) (*sessionRecord, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	rec, ok := st.sessions[id]
	return rec, ok
}

// Get 返回会话快照。
func (st *SessionStore) Get(id string) (*Session, bool) {
	rec, ok := st.getRec(id)
	if !ok {
		return nil, false
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	s := rec.snapshot()
	return &s, true
}

func (rec *sessionRecord) snapshot() Session {
	s := rec.Session
	s.CitationReview = nil
	if s.Status == SessionSuccess {
		s.CitationReview = rec.CitationReview.Clone()
	}
	s.EvidenceIDs = append([]string(nil), rec.EvidenceIDs...)
	s.Trace = rec.traceBuf.String()
	return s
}

func (rec *sessionRecord) appendTrace(line string) {
	_, _ = rec.traceBuf.WriteString(line)
}

// MarkRunning 会话开始执行。
func (st *SessionStore) MarkRunning(id string) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.Status != SessionPending {
		return
	}
	now := time.Now().UTC()
	rec.Status = SessionRunning
	rec.StartedAt = &now
}

// FinishSuccess 写入报告并置 success。
func (st *SessionStore) FinishSuccess(id, report string) {
	st.finish(id, SessionSuccess, report, "")
}

// FinishFailed 写入错误并置 failed。
func (st *SessionStore) FinishFailed(id, errMsg string) {
	st.finish(id, SessionFailed, "", errMsg)
}

func (st *SessionStore) finish(id string, status SessionStatus, report, errMsg string) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	now := time.Now().UTC()
	rec.Status = status
	if status != SessionSuccess {
		rec.CitationReview = nil
	}
	rec.Report = report
	rec.Error = errMsg
	rec.Trace = rec.traceBuf.String()
	rec.FinishedAt = &now
}

// Trace 追加过程日志（线程安全）。
func (st *SessionStore) Trace(id, line string) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	rec.appendTrace(line)
	rec.mu.Unlock()
}

// SetArchiveMeta 写入归档元数据（evidence_id 集与关联任务 id）；会话导出
// （incident-case export-case）据此端到端携带证据编号。幂等覆盖。
func (st *SessionStore) SetArchiveMeta(id string, evidenceIDs, taskIDs []string) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.CitationReview = nil
	rec.EvidenceIDs = append([]string{}, evidenceIDs...)
	rec.TaskIDs = append([]string{}, taskIDs...)
}

// SetConclusion 写入结构化诊断结论（#8）：会话结果与 report 并列返回，
// 导出案例时作为权威块携带。幂等覆盖（仅终态前写入有意义）。
func (st *SessionStore) SetConclusion(id string, c *model.DiagnosisConclusion) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.CitationReview = nil
	rec.Conclusion = c
}

// SetCitationReview associates a detached copy with a single live session.
func (st *SessionStore) SetCitationReview(id string, review *evidence.CitationReview) {
	rec, ok := st.getRec(id)
	if !ok {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.Status == SessionRunning && review.Matches(rec.EvidenceIDs) && review.Known() && rec.Conclusion != nil &&
		review.Total == len(rec.Conclusion.EvidenceIDs) && review.Matches(rec.Conclusion.EvidenceIDs) {
		rec.CitationReview = review.Clone()
	}
}

// ListRecent 按 created_at 倒序返回最近会话（不含 trace 以减小体积）。
func (st *SessionStore) ListRecent(limit int) []Session {
	if limit <= 0 {
		limit = 50
	}
	st.mu.RLock()
	all := make([]*sessionRecord, 0, len(st.sessions))
	for _, rec := range st.sessions {
		all = append(all, rec)
	}
	st.mu.RUnlock()

	out := make([]Session, 0, len(all))
	for _, rec := range all {
		rec.mu.Lock()
		s := rec.Session
		s.CitationReview = nil
		rec.mu.Unlock()
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
