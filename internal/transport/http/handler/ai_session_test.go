package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/app/chat"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
	authmw "github.com/tuxbuddy/ai-service/internal/transport/http/middleware"
)

// aiSessionEnv 会话域测试环境：sqlite 单测库 + 会话/审计存储 + 最小
// chat.Service（chat/cancel 归属校验后要走它的注册表），deps 被全部引擎共享。
type aiSessionEnv struct {
	deps     *AiDeps
	sessions *session.Store
	logs     *logstore.Store
}

func newAISessionEnv(t *testing.T) *aiSessionEnv {
	t.Helper()
	// 与 session 包测试同口径：生产 DSN 组装 + 全自动迁移。
	dsn := db.SQLiteDSN(filepath.Join(t.TempDir(), "ai.db"))
	g, err := sqlitedrv.Open(dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.DB = nil })

	sessions := session.NewStore()
	logs := logstore.NewStore()
	// 只装配不联网：BaseURL 非空即可过 llm.NewRegistry 的「no LLM registered」，
	// 本测试不发起任何模型调用（cancel 走内存注册表，detail 只做回放拼装）。
	chatCfg := &conf.Config{LLM: conf.LLMConfig{BaseURL: "http://127.0.0.1:1", Name: "test"}}
	chatSvc, err := chat.NewService(sessions, logs, nil, chatCfg, "")
	if err != nil {
		t.Fatalf("chat service: %v", err)
	}
	return &aiSessionEnv{
		deps:     &AiDeps{Sessions: sessions, Logs: logs, Chat: chatSvc},
		sessions: sessions,
		logs:     logs,
	}
}

// newEngine 构造挂载 /api/v2/ai 的引擎；uid 是该引擎上所有请求的操作者
// （生产由 RequireAuth 写入，这里经 middleware.SetIdentity 注入同键）。
func (e *aiSessionEnv) newEngine(t *testing.T, uid string) *server.Hertz {
	t.Helper()
	h := server.New()
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		authmw.SetIdentity(c, &authmw.Identity{UserID: uid, FullName: uid})
		c.Next(ctx)
	})
	RegisterAI(h, e.deps)
	return h
}

func (e *aiSessionEnv) seed(t *testing.T, id, owner, title string) {
	t.Helper()
	if err := e.sessions.CreateSession(t.Context(), &session.Session{
		SessionID: id, UserID: owner, UserFullName: owner, Title: title,
	}); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
}

func TestDiagnosisReviewSessionDetail(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-review", "alice", "回看旧版本的诊断")
	const old = `{"id":"ds_1","status":"success","trace":"只用于审计","report":"不应展示","conclusion":{"status":"unverified","valid":true,"root_cause":"耗时从99ms升至6ms"}}`
	const other = `{"status":"success","report":"普通工具的结果"}`
	if _, err := e.sessions.AppendMessages(t.Context(), "sess-review", []*session.Message{
		{Role: "tool", Content: old, Extra: json.RawMessage(`{"name":"get_diagnosis_session","duration_ms":8}`)},
		{Role: "tool", Content: other, Extra: json.RawMessage(`{"name":"manage_search"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	rec := ut.PerformRequest(e.newEngine(t, "alice").Engine, http.MethodGet,
		"/api/v2/ai/sessions/detail?session_id=sess-review", nil)
	var detail struct {
		Messages []*session.Message `json:"messages"`
		Summary  struct {
			Bytes int `json:"tool_bytes"`
			Calls int `json:"tool_calls"`
		} `json:"tool_summary"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(decodeEnv(t, rec.Body.Bytes()).Data, &detail) != nil || len(detail.Messages) != 2 {
		t.Fatalf("detail: %s", rec.Body.String())
	}
	got := detail.Messages[0].Content
	if !strings.Contains(got, `"diagnosis_review":"conflict"`) || !strings.Contains(got, "trend_direction") ||
		strings.Contains(got, "99ms") || strings.Contains(got, "只用于审计") || strings.Contains(got, "不应展示") {
		t.Errorf("legacy result was not reviewed: %s", got)
	}
	if detail.Messages[1].Content != other || detail.Summary.Bytes != len(old)+len(other) || detail.Summary.Calls != 2 {
		t.Error("projection changed tool accounting or unrelated messages")
	}
	msgs, err := e.sessions.ListMessages(t.Context(), "sess-review")
	if err != nil || len(msgs) != 2 || msgs[0].Content != old {
		t.Errorf("stored diagnosis changed: %v", err)
	}
}

// issue #14 判据：detail / summary 本人 200；他人访问与不存在必须逐字同形 404
// （SESSION_NOT_FOUND），不暴露存在性。
func TestSessionDetailSummaryOwnership(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-a", "alice", "alice 的会话")
	if _, err := e.sessions.AppendMessages(t.Context(), "sess-a", []*session.Message{
		{Role: "user", Content: "43集群里登记了哪些主机？"},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	alice := e.newEngine(t, "alice")
	bob := e.newEngine(t, "bob")

	// 本人：200，会话与消息都在。
	rec := ut.PerformRequest(alice.Engine, http.MethodGet,
		"/api/v2/ai/sessions/detail?session_id=sess-a", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	owner := decodeEnv(t, rec.Body.Bytes())
	if owner.Code != 0 {
		t.Fatalf("owner detail 业务码非 0: %+v", owner)
	}
	var detail struct {
		Session  *session.Session   `json:"session"`
		Messages []*session.Message `json:"messages"`
	}
	if err := json.Unmarshal(owner.Data, &detail); err != nil {
		t.Fatalf("parse detail: %v", err)
	}
	if detail.Session == nil || detail.Session.UserID != "alice" {
		t.Fatalf("owner detail 会话错误: %+v", detail.Session)
	}
	if len(detail.Messages) != 1 {
		t.Fatalf("owner detail 消息数=%d want 1", len(detail.Messages))
	}

	// 跨用户：404。
	cross := ut.PerformRequest(bob.Engine, http.MethodGet,
		"/api/v2/ai/sessions/detail?session_id=sess-a", nil)
	if cross.Code != http.StatusNotFound {
		t.Fatalf("cross-user detail status=%d want 404 body=%s", cross.Code, cross.Body.String())
	}
	if env := decodeEnv(t, cross.Body.Bytes()); env.Msg != "SESSION_NOT_FOUND" {
		t.Fatalf("cross-user detail msg=%q want SESSION_NOT_FOUND", env.Msg)
	}

	// 不存在：与跨用户逐字同形（否则可探测 id 是否存在）。
	missing := ut.PerformRequest(bob.Engine, http.MethodGet,
		"/api/v2/ai/sessions/detail?session_id=sess-none", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing detail status=%d want 404", missing.Code)
	}
	if cross.Body.String() != missing.Body.String() {
		t.Fatalf("跨用户与不存在必须同形:\n cross = %s\n missing= %s",
			cross.Body.String(), missing.Body.String())
	}

	// summary 同口径：他人 404，本人 200。
	rec = ut.PerformRequest(bob.Engine, http.MethodGet,
		"/api/v2/ai/sessions/summary?session_id=sess-a", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user summary status=%d want 404 body=%s", rec.Code, rec.Body.String())
	}
	rec = ut.PerformRequest(alice.Engine, http.MethodGet,
		"/api/v2/ai/sessions/summary?session_id=sess-a", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner summary status=%d body=%s", rec.Code, rec.Body.String())
	}
	sum := decodeEnv(t, rec.Body.Bytes())
	var sumData struct {
		SessionID string `json:"session_id"`
		Title     string `json:"title"`
	}
	if err := json.Unmarshal(sum.Data, &sumData); err != nil {
		t.Fatalf("parse summary: %v", err)
	}
	if sumData.SessionID != "sess-a" || sumData.Title != "alice 的会话" {
		t.Fatalf("owner summary 数据错误: %+v", sumData)
	}
}

// issue #14：delete 归属校验——他人 404 且数据原样保留，不存在同形 404，
// 本人删除成功。
func TestSessionDeleteOwnership(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-a", "alice", "a")
	e.seed(t, "sess-todel", "alice", "todel")
	alice := e.newEngine(t, "alice")
	bob := e.newEngine(t, "bob")

	// 跨用户删除被拒，且会话必须还在。
	cross := ut.PerformRequest(bob.Engine, http.MethodPost,
		"/api/v2/ai/sessions/delete", jsonBody(`{"session_id":"sess-a"}`))
	if cross.Code != http.StatusNotFound {
		t.Fatalf("cross-user delete status=%d want 404 body=%s", cross.Code, cross.Body.String())
	}
	if _, err := e.sessions.GetSession(t.Context(), "sess-a"); err != nil {
		t.Fatalf("跨用户删除不得落库: %v", err)
	}

	// 不存在：与跨用户逐字同形。
	missing := ut.PerformRequest(bob.Engine, http.MethodPost,
		"/api/v2/ai/sessions/delete", jsonBody(`{"session_id":"sess-none"}`))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing delete status=%d want 404", missing.Code)
	}
	if cross.Body.String() != missing.Body.String() {
		t.Fatalf("跨用户与不存在必须同形:\n cross = %s\n missing= %s",
			cross.Body.String(), missing.Body.String())
	}

	// 本人删除成功。
	rec := ut.PerformRequest(alice.Engine, http.MethodPost,
		"/api/v2/ai/sessions/delete", jsonBody(`{"session_id":"sess-todel"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	var delData struct {
		Deleted bool `json:"deleted"`
	}
	if err := json.Unmarshal(env.Data, &delData); err != nil || !delData.Deleted {
		t.Fatalf("owner delete 数据错误: %+v err=%v", delData, err)
	}
	if _, err := e.sessions.GetSession(t.Context(), "sess-todel"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("本人删除后应不存在: err=%v", err)
	}
}

// issue #14 等同族：cancel / rename / pin 的跨用户访问统一 404（pin 此前是
// 403，会把「id 存在但不属于我」暴露给探测方）；本人路径行为不变。
func TestSessionCancelRenamePinOwnership(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-a", "alice", "原标题")
	alice := e.newEngine(t, "alice")
	bob := e.newEngine(t, "bob")

	// cancel：他人 404（不能凭 id 打断他人在途轮）；本人无在途轮 → 200 false。
	rec := ut.PerformRequest(bob.Engine, http.MethodPost,
		"/api/v2/ai/chat/cancel", jsonBody(`{"session_id":"sess-a"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user cancel status=%d want 404 body=%s", rec.Code, rec.Body.String())
	}
	rec = ut.PerformRequest(alice.Engine, http.MethodPost,
		"/api/v2/ai/chat/cancel", jsonBody(`{"session_id":"sess-a"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnv(t, rec.Body.Bytes())
	var cancelData struct {
		CancelRequested bool `json:"cancel_requested"`
	}
	if err := json.Unmarshal(env.Data, &cancelData); err != nil || cancelData.CancelRequested {
		t.Fatalf("owner cancel 数据错误: %+v err=%v", cancelData, err)
	}

	// rename：他人 404 且标题不变；本人 200 生效。
	rec = ut.PerformRequest(bob.Engine, http.MethodPost,
		"/api/v2/ai/sessions/rename", jsonBody(`{"session_id":"sess-a","title":"篡改"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user rename status=%d want 404 body=%s", rec.Code, rec.Body.String())
	}
	got, err := e.sessions.GetSession(t.Context(), "sess-a")
	if err != nil {
		t.Fatalf("跨用户 rename 后会话应仍在: %v", err)
	}
	if got.Title != "原标题" {
		t.Fatalf("跨用户 rename 不得生效: title=%q", got.Title)
	}
	rec = ut.PerformRequest(alice.Engine, http.MethodPost,
		"/api/v2/ai/sessions/rename", jsonBody(`{"session_id":"sess-a","title":"新标题"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err = e.sessions.GetSession(t.Context(), "sess-a")
	if err != nil {
		t.Fatalf("owner rename 后会话应仍在: %v", err)
	}
	if got.Title != "新标题" {
		t.Fatalf("owner rename 未生效: title=%q", got.Title)
	}

	// pin：他人 404（issue #14 统一 404，不走 403）；本人 200。
	rec = ut.PerformRequest(bob.Engine, http.MethodPost,
		"/api/v2/ai/sessions/pin", jsonBody(`{"session_id":"sess-a","pinned":true}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user pin status=%d want 404 body=%s", rec.Code, rec.Body.String())
	}
	rec = ut.PerformRequest(alice.Engine, http.MethodPost,
		"/api/v2/ai/sessions/pin", jsonBody(`{"session_id":"sess-a","pinned":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner pin status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// issue #14 检索隔离：search 是列表族接口，必须与列表同口径只返回自己的——
// 他人会话的标题与消息内容都不能被关键词旁读。
func TestSessionSearchUserIsolation(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-alice", "alice", "普通工作记录")
	e.seed(t, "sess-bob", "bob", "机密巡检报告")
	if _, err := e.sessions.AppendMessages(t.Context(), "sess-bob", []*session.Message{
		{Role: "user", Content: "内部巡检内容"},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	alice := e.newEngine(t, "alice")
	bob := e.newEngine(t, "bob")

	search := func(h *server.Hertz, keyword string) []string {
		t.Helper()
		rec := ut.PerformRequest(h.Engine, http.MethodGet,
			"/api/v2/ai/sessions/search?keyword="+keyword, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("search %s status=%d body=%s", keyword, rec.Code, rec.Body.String())
		}
		env := decodeEnv(t, rec.Body.Bytes())
		var data struct {
			Sessions []*session.Session `json:"sessions"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatalf("parse search: %v", err)
		}
		ids := make([]string, 0, len(data.Sessions))
		for _, s := range data.Sessions {
			ids = append(ids, s.SessionID)
		}
		return ids
	}

	// 本人：标题与消息内容都可命中。
	if got := search(bob, "%E6%9C%BA%E5%AF%86"); len(got) != 1 || got[0] != "sess-bob" { // 机密
		t.Fatalf("bob 标题检索=%v want [sess-bob]", got)
	}
	if got := search(bob, "%E5%B7%A1%E6%A3%80"); len(got) != 1 || got[0] != "sess-bob" { // 巡检
		t.Fatalf("bob 内容检索=%v want [sess-bob]", got)
	}
	// 他人：标题与消息内容一律 0 条。
	if got := search(alice, "%E6%9C%BA%E5%AF%86"); len(got) != 0 {
		t.Fatalf("alice 不应搜到他人标题: %v", got)
	}
	if got := search(alice, "%E5%B7%A1%E6%A3%80"); len(got) != 0 {
		t.Fatalf("alice 不应搜到他人消息内容: %v", got)
	}
	// 自己的会话仍可搜到。
	if got := search(alice, "%E6%99%AE%E9%80%9A"); len(got) != 1 || got[0] != "sess-alice" { // 普通
		t.Fatalf("alice 自有检索=%v want [sess-alice]", got)
	}
}

// issue #14 期望4：同族接口的每次跨用户尝试都要落一条审计
// （agent_logs.request_type=session_owner_denied），便于发现扫描行为。
func TestSessionOwnerDenialAudit(t *testing.T) {
	e := newAISessionEnv(t)
	e.seed(t, "sess-a", "alice", "a")
	bob := e.newEngine(t, "bob")

	attempts := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v2/ai/sessions/detail?session_id=sess-a", ""},
		{http.MethodGet, "/api/v2/ai/sessions/summary?session_id=sess-a", ""},
		{http.MethodPost, "/api/v2/ai/sessions/delete", `{"session_id":"sess-a"}`},
		{http.MethodPost, "/api/v2/ai/sessions/rename", `{"session_id":"sess-a","title":"x"}`},
		{http.MethodPost, "/api/v2/ai/sessions/pin", `{"session_id":"sess-a","pinned":true}`},
		{http.MethodPost, "/api/v2/ai/chat/cancel", `{"session_id":"sess-a"}`},
	}
	for _, a := range attempts {
		rec := ut.PerformRequest(bob.Engine, a.method, a.path, jsonBody(a.body))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: status=%d want 404 body=%s", a.method, a.path, rec.Code, rec.Body.String())
		}
	}

	recent, err := e.logs.Recent(t.Context(), 100)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	denied := 0
	for _, row := range recent {
		if row["request_type"] != "session_owner_denied" {
			continue
		}
		denied++
		if row["user_id"] != "bob" {
			t.Fatalf("审计 user_id=%v want bob", row["user_id"])
		}
		if row["session_id"] != "sess-a" {
			t.Fatalf("审计 session_id=%v want sess-a", row["session_id"])
		}
	}
	if denied != len(attempts) {
		t.Fatalf("跨用户审计条数=%d want %d", denied, len(attempts))
	}
}
