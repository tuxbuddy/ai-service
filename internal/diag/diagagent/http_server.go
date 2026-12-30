package diagagent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
)

// HTTPServer 对外提供综合诊断会话 API。
type HTTPServer struct {
	cfg      *Root
	store    *SessionStore
	apiToken string // 从 DIAGAGENT_API_TOKEN 读取；为空时跳过认证（仅 dev/受信内部网络）

	// baseCtx 是所有会话 goroutine 的父 context，Shutdown 时取消以通知它们退出；
	// wg 跟踪在途会话，使关闭流程能等待其写完终态。
	baseCtx    context.Context
	cancelBase context.CancelFunc
	wg         sync.WaitGroup
	shutdownMu sync.Mutex
}

func NewHTTPServer(cfg *Root) *HTTPServer {
	token := strings.TrimSpace(os.Getenv("DIAGAGENT_API_TOKEN"))
	if token == "" {
		log.Printf("WARNING: DIAGAGENT_API_TOKEN 未设置，diagagent HTTP 服务将以无认证模式运行（仅适用于受信内部网络/开发环境；生产环境请务必设置该环境变量）")
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	return &HTTPServer{
		cfg: cfg, store: NewSessionStore(), apiToken: token,
		baseCtx: baseCtx, cancelBase: cancelBase,
	}
}

// trackSession 在服务未关闭时启动一个受跟踪的会话 goroutine，返回是否已启动。
// fn 收到的 ctx 会在 Shutdown 时被取消。
func (s *HTTPServer) trackSession(fn func(context.Context)) bool {
	// wg.Add 与关闭判定必须在同一临界区内完成，否则 Shutdown 可能在
	// 判定通过之后、Add 之前开始 Wait，导致该会话不被等待。
	s.shutdownMu.Lock()
	if s.baseCtx.Err() != nil {
		s.shutdownMu.Unlock()
		return false
	}
	s.wg.Add(1)
	s.shutdownMu.Unlock()

	async.GoSafe(func() {
		defer s.wg.Done()
		fn(s.baseCtx)
	})
	return true
}

// Shutdown 通知在途诊断会话取消，并等待它们写完终态。
//
// 若 ctx 在所有会话结束前到期，返回 ctx.Err()；多次调用是幂等的。
func (s *HTTPServer) Shutdown(ctx context.Context) error {
	s.shutdownMu.Lock()
	s.cancelBase()
	s.shutdownMu.Unlock()

	done := make(chan struct{})
	async.GoSafe(func() {
		s.wg.Wait()
		close(done)
	})

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		log.Printf("等待后台诊断会话退出超时: %v", ctx.Err())
		return ctx.Err()
	}
}

// authMiddleware 校验请求携带的 API token；apiToken 为空时（dev 模式）放行所有请求。
// token 通过 Authorization: Bearer <token> 或 X-API-Token 头提供。
func (s *HTTPServer) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.apiToken == "" || s.validateToken(r) {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
}

// validateToken 校验 Authorization: Bearer <token> 或 X-API-Token 头，使用常量时间比较避免计时侧信道。
func (s *HTTPServer) validateToken(r *http.Request) bool {
	token := strings.TrimSpace(r.Header.Get("X-API-Token"))
	if token == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	if token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.apiToken)) == 1
}

func (s *HTTPServer) Register(mux *http.ServeMux) {
	// 健康面同时暴露案例库状态（#16 D2）：不静默关闭，探针/看板可见。
	healthPayload := func() map[string]interface{} {
		body := map[string]interface{}{
			"status":       "ok",
			"cases_status": s.cfg.CasesStatus(),
		}
		if d := s.cfg.CasesDriver(); d != "" {
			body["cases_driver"] = d
		}
		if reason := s.cfg.CasesReason(); reason != "" {
			body["cases_reason"] = reason
		}
		return body
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, healthPayload())
	})
	mux.HandleFunc("GET /v1/agent/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, healthPayload())
	})
	mux.HandleFunc("POST /v1/agent/sessions", s.authMiddleware(s.handleCreateSession))
	mux.HandleFunc("GET /v1/agent/sessions/{id}", s.authMiddleware(s.handleGetSession))
	mux.HandleFunc("GET /v1/agent/sessions", s.authMiddleware(s.handleListSessions))
	// 结论可追溯率（#8 判据 2）：进程级计数快照，供报告/看板消费。
	mux.HandleFunc("GET /v1/agent/traceability", s.authMiddleware(handleTraceability))
	// 对齐 open 网关命名习惯
	mux.HandleFunc("POST /open/v1/agent/sessions", s.authMiddleware(s.handleCreateSession))
	mux.HandleFunc("GET /open/v1/agent/sessions/{id}", s.authMiddleware(s.handleGetSession))
}

type createSessionBody struct {
	IP       string `json:"ip"`
	Host     string `json:"host"`
	Q        string `json:"q"`
	Question string `json:"question"`
	Timeout  string `json:"timeout"`
}

func (s *HTTPServer) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req createSessionBody
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ip := strings.TrimSpace(req.IP)
	if ip == "" {
		ip = strings.TrimSpace(req.Host)
	}
	q := strings.TrimSpace(req.Q)
	if q == "" {
		q = strings.TrimSpace(req.Question)
	}
	if ip == "" {
		http.Error(w, "ip 或 host 必填", http.StatusBadRequest)
		return
	}
	if q == "" {
		http.Error(w, "q 或 question 必填", http.StatusBadRequest)
		return
	}
	sessionTimeout := s.cfg.Server.DefaultSessionTimeout
	if strings.TrimSpace(req.Timeout) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(req.Timeout))
		if err != nil {
			http.Error(w, "timeout 非法: "+err.Error(), http.StatusBadRequest)
			return
		}
		if d > sessionStaleTimeout {
			http.Error(w, "timeout 不能超过 "+sessionStaleTimeout.String(), http.StatusBadRequest)
			return
		}
		sessionTimeout = d
	}
	if sessionTimeout <= 0 {
		sessionTimeout = 30 * time.Minute
	}

	sess, err := s.store.Create(ip, q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	id := sess.ID
	if !s.trackSession(func(ctx context.Context) {
		s.runSession(ctx, id, ip, q, sessionTimeout)
	}) {
		s.store.FinishFailed(id, "服务正在关闭，不再接受新会话")
		http.Error(w, "服务正在关闭", http.StatusServiceUnavailable)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"id":           id,
		"status":       string(SessionPending),
		"ip":           ip,
		"q":            q,
		"cases_status": s.cfg.CasesStatus(),
	})
}

// runSession 执行一次诊断会话。ctx 由 trackSession 注入，服务关闭时会被取消，
// 使会话能提前退出并写入终态，而不是被进程退出直接打断。
func (s *HTTPServer) runSession(ctx context.Context, id, ip, q string, sessionTimeout time.Duration) {
	s.store.MarkRunning(id)
	onTrace := func(line string) {
		s.store.Trace(id, line)
	}
	runCtx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()

	// RunSessionByID：会话 id 透传给归档（source_id 幂等键同源），
	// outcome 回写 evidence/task 元数据供案例导出端到端携带；
	// 结构化结论（#8）随会话结果一并写入，GET 会话时与 report 并列返回。
	out, err := RunSessionByID(runCtx, s.cfg, id, ip, q, onTrace)
	if out != nil {
		s.store.SetArchiveMeta(id, out.EvidenceIDs, out.TaskIDs)
		if out.Conclusion != nil {
			s.store.SetConclusion(id, out.Conclusion)
			if err == nil {
				s.store.SetCitationReview(id, out.CitationReview)
			}
		}
	}
	if err != nil {
		s.store.FinishFailed(id, err.Error())
		return
	}
	// LLM 降级（out.LLMFallback）沿用既有会话语义：报告回给用户、会话记
	// success；案例归档侧按「诊断未完成」如实标 failed（archiveRun）。
	s.store.FinishSuccess(id, out.Report)
}

func (s *HTTPServer) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	sess, ok := s.store.Get(id)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	sess.CasesStatus = s.cfg.CasesStatus()
	// Existing dev endpoints can be anonymous. Never add operator readings
	// to that response, even if the evidence client has a service token.
	if s.apiToken == "" {
		sess.CitationReview = nil
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, sess)
}

func (s *HTTPServer) handleListSessions(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 200 {
		limit = 200
	}
	list := s.store.ListRecent(limit)
	casesStatus := s.cfg.CasesStatus()
	for i := range list {
		list[i].CasesStatus = casesStatus
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": list})
}

// handleTraceability GET /v1/agent/traceability：结论可追溯率快照（#8）。
func handleTraceability(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, TraceabilitySnapshot())
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
