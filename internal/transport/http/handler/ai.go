// Package handler /api/v2/ai 路由：会话、聊天 SSE、确认、偏好、健康与指标。
// 路由与响应形状对齐上游 ai/api/v2_route.py（信封 {"code":0,"msg":"","data":...}）。
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	hertzsse "github.com/oekit/hertz/sse"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/ai-service/internal/app/attachment"
	"github.com/tuxbuddy/ai-service/internal/app/chat"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/pref"
	"github.com/tuxbuddy/ai-service/internal/app/profile"
	"github.com/tuxbuddy/ai-service/internal/app/rag"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	authmw "github.com/tuxbuddy/ai-service/internal/transport/http/middleware"
)

// AiDeps AI 路由依赖。
type AiDeps struct {
	Sessions *session.Store
	Prefs    *pref.Store
	Logs     *logstore.Store
	Chat     *chat.Service
	// Attachments 附件仓储；nil = 附件接口返回 503（能力关闭，不伪装成功）。
	Attachments *attachment.Store
	// RAG 本地知识库索引；nil/空语料 = retrieval 关闭。
	RAG *rag.Index
	// Embedding 向量化客户端（nil = 只走 BM25）。
	Embedding interface {
		Enabled() bool
		Model() string
	}
	// Profiles Agent Profile 仓储（#4 配置化定义；nil/db 未装配 = 503）。
	Profiles           *profile.Store
	SuggestedQuestions []string
	Version            string
	// BuildCommit/BuildDate 来自 ldflags；发布守护用 commit 判断线上是否为期望版本。
	BuildVersion string
	BuildCommit  string
	BuildDate    string
	// HasManager / HasDiag 能力上报（health.dependencies）。
	HasManager bool
	HasDiag    bool
	HasMCP     bool
	// KeepAliveSec SSE keepalive 注释帧间隔；<=0 用默认 15s。
	KeepAliveSec int
}

// envelope 统一响应信封（对齐上游 {"code","msg","data"}）。
type envelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data,omitempty"`
}

func writeEnvelope(c *app.RequestContext, status int, data envelope) {
	c.JSON(status, data)
}

func respOK(c *app.RequestContext, data any) {
	writeEnvelope(c, consts.StatusOK, envelope{Code: 0, Msg: "", Data: data})
}

func respError(ctx context.Context, c *app.RequestContext, status int, bizMsg, detail string) {
	if detail == "" {
		detail = bizMsg
	}
	writeEnvelope(c, status, envelope{Code: status, Msg: bizMsg, Data: map[string]any{"detail": detail}})
}

// RegisterAI 挂载全部 /api/v2/ai 路由。
func RegisterAI(h *server.Hertz, deps *AiDeps) {
	g := h.Group("/api/v2/ai")

	// 会话域。
	g.GET("/sessions", listSessions(deps))
	g.GET("/sessions/search", searchSessions(deps))
	g.GET("/sessions/detail", sessionDetail(deps))
	g.GET("/sessions/summary", sessionSummary(deps))
	g.POST("/sessions/delete", sessionDelete(deps))
	g.POST("/sessions/rename", sessionRename(deps))
	g.POST("/sessions/pin", sessionPin(deps))

	// 聊天域。
	g.POST("/chat", chatStream(deps))
	g.POST("/chat/cancel", chatCancel(deps))
	g.POST("/chat/steer", chatSteer(deps))
	g.POST("/confirm", confirm(deps))

	// 偏好域。
	g.GET("/preferences", getPreferences(deps))
	g.POST("/preferences", setPreferences(deps))

	// 附件域（日志/配置文件上传，正文只进本轮输入）。
	g.POST("/attachments", uploadAttachment(deps))
	g.GET("/attachments", listAttachments(deps))
	g.DELETE("/attachments", deleteAttachment(deps))

	// 能力 / 健康 / 指标域。
	// Agent Profile 域（#4 配置化定义：增删不改二进制，审计可查看工具集/策略）。
	g.GET("/profiles", listProfiles(deps))
	g.GET("/profiles/:name", getProfile(deps))
	g.POST("/profiles", createProfile(deps))
	g.POST("/profiles/update", updateProfile(deps))
	g.POST("/profiles/delete", deleteProfile(deps))

	g.GET("/tools", aiTools(deps))
	g.GET("/rag/documents", ragDocuments(deps))
	g.GET("/rag/chunk", ragChunk(deps))
	g.GET("/health", aiHealth(deps))
	g.GET("/suggested-questions", suggestedQuestions(deps))
	g.GET("/models", aiModels(deps))
	g.GET("/metrics", aiMetrics(deps))
	g.GET("/metrics/recent", aiMetricsRecent(deps))
}

// ---------- 会话域 ----------

func listSessions(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		limit, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("limit")), "30"))
		offset, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("offset")), "0"))
		list, err := d.Sessions.ListSessions(ctx, currentUserID(c), limit, offset)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "LIST_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"sessions": list})
	}
}

func searchSessions(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		keyword := strings.TrimSpace(string(c.QueryArgs().Peek("keyword")))
		if keyword == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_KEYWORD", "keyword is required")
			return
		}
		limit, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("limit")), "30"))
		// 检索与列表同口径按用户隔离（issue #14：不能凭关键词旁读他人会话）。
		list, err := d.Sessions.SearchSessions(ctx, currentUserID(c), keyword, limit)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "SEARCH_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"sessions": list})
	}
}

func sessionDetail(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		sid := string(c.QueryArgs().Peek("session_id"))
		if sid == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_SESSION_ID", "session_id is required")
			return
		}
		sess, ok := requireSessionOwner(ctx, c, d, "detail", sid)
		if !ok {
			return
		}
		msgs, err := d.Sessions.ListMessages(ctx, sid)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "MESSAGES_FAILED", err.Error())
			return
		}
		// 待确认的会话消息补回 user_confirm 片段：历史回放要能重建设确认卡片，
		// 否则刷新后只剩「等待用户确认执行 X」一行文本、按钮消失。
		chat.BackfillUserConfirmParts(msgs)
		// 待确认项已过期（TTL 10 分钟）时同样要落到片段上，否则卡片看起来还能点。
		chat.MarkExpiredConfirmParts(msgs, d.Chat.PendingExists)
		// 工具汇总（issue #13 判据2）：一次提问花了几次工具调用、多少字节、
		// 最慢的是哪个——不用再按消息条数和字节反推。
		summary := chat.ToolSummaryMsgs(msgs)
		allowReadings := tools.NewReadingAccess(ctx, currentUser(c).RawJWT, c.Query("project_id"))
		c.Header("Cache-Control", "private, no-store")
		// ListMessages 每次创建独立消息，仅替换本次响应的诊断结果，保留审计原文。
		for _, m := range msgs {
			if m.Role == "tool" {
				chat.PrepareToolDisplay(m, allowReadings)
			}
		}
		respOK(c, map[string]any{
			"session": sess, "messages": msgs,
			"tool_summary": summary,
		})
	}
}

func sessionSummary(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		sid := string(c.QueryArgs().Peek("session_id"))
		if sid == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_SESSION_ID", "session_id is required")
			return
		}
		sess, ok := requireSessionOwner(ctx, c, d, "summary", sid)
		if !ok {
			return
		}
		// title 随摘要一起回传：前端流结束后的头部/侧栏直接换标题，不必再拉详情。
		respOK(c, map[string]any{"session_id": sess.SessionID, "title": sess.Title, "summary": sess.Summary})
	}
}

func sessionDelete(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || body.SessionID == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "session_id is required")
			return
		}
		// 删除前先过归属校验（issue #14）：不存在 / 非本人一律 404 同形——
		// 否则「随机 id 200、他人 id 404」会变成存在性探测 oracle。
		if _, ok := requireSessionOwner(ctx, c, d, "delete", body.SessionID); !ok {
			return
		}
		if err := d.Sessions.DeleteSession(ctx, body.SessionID); err != nil {
			respError(ctx, c, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"deleted": true})
	}
}

// ---------- 聊天域 ----------

func chatStream(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Chat == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "LLM_NOT_CONFIGURED", "chat service unavailable: no LLM registered (set LLM_BASE_URL or LLM_EXTRA_YAML)")
			return
		}
		var req chat.ChatRequest
		if err := json.Unmarshal(c.Request.Body(), &req); err != nil {
			// 空 body 允许（续跑场景）。
			req = chat.ChatRequest{}
		}
		uctx := currentUser(c)

		// stream=false 才走非流式 JSON；缺省/true 均 SSE（对齐上游 stream=True 默认）。
		if !req.StreamEnabled() {
			result, err := d.Chat.RunNonStream(ctx, &req, uctx)
			if err != nil {
				respError(ctx, c, http.StatusBadRequest, "CHAT_REJECTED", err.Error())
				return
			}
			respOK(c, result)
			return
		}

		// 断线续传（issue #47）：客户端重连携带 Last-Event-ID（SSE 规范头，
		// ai-agent 断线重连与浏览器 EventSource 均会带）→ 按 id 从续传日志
		// 重放缺失事件并接上在途流，不重复起轮。找不到轮（过期/跨实例/重启）
		// → 显式回落全新一轮，X-SSE-Resume: miss 让客户端可判定续传未生效
		//（头不再被静默吞噬）。
		var events <-chan chat.Event
		var replay []chat.Event
		sessionID := ""
		resume := ""
		if lastID := strings.TrimSpace(string(c.GetHeader("Last-Event-ID"))); lastID != "" {
			if missed, evCh, sid, ok := d.Chat.ResumeTurn(lastID); ok {
				events, sessionID, resume, replay = evCh, sid, "ok", missed
			} else {
				resume = "miss"
			}
		}
		if events == nil {
			evCh, sid, err := d.Chat.Stream(ctx, &req, uctx)
			if err != nil {
				respError(ctx, c, http.StatusBadRequest, "CHAT_REJECTED", err.Error())
				return
			}
			events, sessionID = evCh, sid
		}

		// SSE 头（对齐上游 chat_stream 头）。
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		if resume != "" {
			c.Header("X-SSE-Resume", resume)
		}
		if sessionID != "" {
			c.Header("X-Session-Id", sessionID)
		}
		c.SetStatusCode(consts.StatusOK)

		stream := hertzsse.NewStream(c)
		defer stream.Close()
		// 首个 data prelude：session_id（对齐上游首个事件；事件名单源 chat.EventData）。
		// 续传路径同样发（ai-agent 以 X-Session-Id 头为准，幂等）。
		prelude, _ := json.Marshal(map[string]any{"session_id": sessionID})
		if err := stream.SendRaw("", chat.EventData, prelude); err != nil {
			return
		}
		// sendEvent 事件写出（id 帧 = 续传锚点；SendRaw 空 id 不写 id 字段——
		// prelude/异常路径安全）。payload 自行序列化以走 SendRaw。
		sendEvent := func(ev chat.Event) bool {
			payload, err := json.Marshal(ev.Data)
			if err != nil {
				return false
			}
			return stream.SendRaw(ev.ID, ev.Type, payload) == nil
		}
		// 重放缺失历史（续传路径；全内存快照，无需 keepalive）。
		for _, ev := range replay {
			if !sendEvent(ev) {
				return
			}
		}
		// keepalive 注释帧（对齐上游 : keepalive）。
		ka := time.Duration(d.KeepAliveSec) * time.Second
		if ka <= 0 {
			ka = 15 * time.Second
		}
		keepalive := time.NewTicker(ka)
		defer keepalive.Stop()
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				if !sendEvent(ev) {
					return
				}
			case <-keepalive.C:
				if err := stream.KeepAlive(); err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}
}

func chatCancel(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || body.SessionID == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "session_id is required")
			return
		}
		// 取消同样按归属校验（issue #14）：不能凭 id 打断他人的在途轮。
		if _, ok := requireSessionOwner(ctx, c, d, "cancel", body.SessionID); !ok {
			return
		}
		requested, err := d.Chat.Cancel(ctx, body.SessionID)
		if err != nil {
			respError(ctx, c, http.StatusNotFound, "SESSION_NOT_FOUND", err.Error())
			return
		}
		// 无在途轮时 cancel_requested=false（此时没有可中断的轮次）。
		respOK(c, map[string]any{"cancel_requested": requested})
	}
}

// chatSteer 运行中接管（goagent-kernel/steer）：对在途轮注入新输入——
// 协作中止当前轮（保产摘要），新输入入队由下一轮 /chat 续跑。
func chatSteer(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Chat == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "LLM_NOT_CONFIGURED", "chat service unavailable")
			return
		}
		var body struct {
			SessionID string `json:"session_id"`
			Input     string `json:"input"`
			// Force 协作中止当前轮（kernel/steer 接管）；缺省 guide——
			// 下一模型请求边界注入，不打断当前工具执行。
			Force bool `json:"force,omitempty"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || body.SessionID == "" || body.Input == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "session_id and input are required")
			return
		}
		ok, err := d.Chat.Steer(ctx, body.SessionID, body.Input, body.Force)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "STEER_FAILED", err.Error())
			return
		}
		if !ok {
			respError(ctx, c, http.StatusNotFound, "NO_ACTIVE_TURN", "no active turn for session")
			return
		}
		respOK(c, map[string]any{"steered": true, "session_id": body.SessionID})
	}
}

func confirm(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		// 兼容两套契约：approved（现行）与 selected_values/input_text/cancelled（原版）。
		var body struct {
			ConfirmID      string   `json:"confirm_id"`
			Approved       *bool    `json:"approved"`
			SelectedValues []string `json:"selected_values"`
			InputText      *string  `json:"input_text"`
			Cancelled      bool     `json:"cancelled"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || body.ConfirmID == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "confirm_id is required")
			return
		}
		if body.Approved == nil && len(body.SelectedValues) == 0 && !body.Cancelled {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST",
				"approved, selected_values or cancelled is required")
			return
		}
		decision := chat.ConfirmDecision{Cancelled: body.Cancelled, Selected: body.SelectedValues}
		if body.Approved != nil {
			decision.Approved = *body.Approved
		}
		if body.InputText != nil {
			decision.Input = strings.TrimSpace(*body.InputText)
		}
		res, err := d.Chat.ResolveConfirm(ctx, body.ConfirmID, decision, currentUser(c))
		if err != nil {
			if err == chat.ErrConfirmExpired {
				respError(ctx, c, http.StatusGone, "CONFIRM_EXPIRED", err.Error())
				return
			}
			respError(ctx, c, http.StatusNotFound, "CONFIRM_NOT_FOUND", err.Error())
			return
		}
		respOK(c, res)
	}
}

// ---------- 偏好域 ----------

func getPreferences(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		tools, err := d.Prefs.GetEnabledMCPTools(ctx, currentUserID(c))
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "PREF_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"enabled_mcp_tools": tools})
	}
}

func setPreferences(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			EnabledMCPTools []string `json:"enabled_mcp_tools"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "invalid body")
			return
		}
		if err := d.Prefs.SetEnabledMCPTools(ctx, currentUserID(c), body.EnabledMCPTools); err != nil {
			respError(ctx, c, http.StatusInternalServerError, "PREF_SAVE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"enabled_mcp_tools": body.EnabledMCPTools})
	}
}

// ---------- 能力 / 健康 / 指标域 ----------

func aiHealth(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		respOK(c, map[string]any{
			"status":  "ok",
			"version": d.Version,
			"build": map[string]any{
				"version": d.BuildVersion,
				"commit":  d.BuildCommit,
				"date":    d.BuildDate,
			},
			"capabilities": []string{"chat", "stream", "tools", "memory", "sessions", "preferences", "diagnostics", "metrics", "rag", "attachments", "tools_catalog"},
			"dependencies": map[string]any{
				"oc_manager":  map[string]any{"enabled": d.HasManager},
				"msg_etl":     map[string]any{"enabled": false},
				"diag_agent":  map[string]any{"enabled": d.HasDiag},
				"mcp":         map[string]any{"enabled": d.HasMCP},
				"rag":         ragStats(d),
				"embedding":   embeddingStats(d),
				"attachments": map[string]any{"enabled": d.Attachments != nil},
			},
		})
	}
}

func suggestedQuestions(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		respOK(c, map[string]any{"questions": d.SuggestedQuestions})
	}
}

func aiModels(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Chat == nil {
			respOK(c, map[string]any{"models": []any{}})
			return
		}
		respOK(c, map[string]any{"models": d.Chat.Models()})
	}
}

func aiMetrics(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		lastN, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("last_n")), "50"))
		data, err := d.Logs.MetricsSummary(ctx, lastN)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "METRICS_FAILED", err.Error())
			return
		}
		respOK(c, data)
	}
}

func aiMetricsRecent(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		n, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("n")), "20"))
		data, err := d.Logs.Recent(ctx, n)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "METRICS_FAILED", err.Error())
			return
		}
		respOK(c, data)
	}
}

// ---------- 附件 / 工具 / 会话治理 ----------

// uploadAttachment 接收 multipart 单文件：文本类解析原文，图片/二进制只落盘标记。
func uploadAttachment(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Attachments == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "ATTACHMENT_DISABLED", "attachment store is not configured")
			return
		}
		fh, err := c.FormFile("file")
		if err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_UPLOAD", "multipart field \"file\" is required")
			return
		}
		src, err := fh.Open()
		if err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_UPLOAD", err.Error())
			return
		}
		defer func() { _ = src.Close() }()
		// 多读 1 字节用于判定超限，避免把超大文件整个读进内存。
		data, err := io.ReadAll(io.LimitReader(src, attachment.MaxFileBytes+1))
		if err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_UPLOAD", err.Error())
			return
		}
		if len(data) > attachment.MaxFileBytes {
			respError(ctx, c, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE",
				fmt.Sprintf("max %d bytes", attachment.MaxFileBytes))
			return
		}
		file, err := d.Attachments.Save(ctx, currentUserID(c), fh.Filename, fh.Header.Get("Content-Type"), data)
		if err != nil {
			respError(ctx, c, http.StatusBadRequest, "SAVE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"attachment": file, "preview": clipPreview(file.Text, 500)})
	}
}

func listAttachments(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Attachments == nil {
			respOK(c, map[string]any{"attachments": []any{}})
			return
		}
		limit, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("limit")), "20"))
		list, err := d.Attachments.List(ctx, currentUserID(c), limit)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "LIST_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"attachments": list})
	}
}

func deleteAttachment(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Attachments == nil {
			respOK(c, map[string]any{"deleted": false})
			return
		}
		id := strings.TrimSpace(string(c.QueryArgs().Peek("attachment_id")))
		if id == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_ATTACHMENT_ID", "attachment_id is required")
			return
		}
		if err := d.Attachments.Delete(ctx, id, currentUserID(c)); err != nil {
			respError(ctx, c, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"deleted": true})
	}
}

// aiTools 工具目录：控制台"工具"面板按 kind/server 分组、按 read_only 标注风险。
func aiTools(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Chat == nil {
			respOK(c, map[string]any{"tools": []any{}})
			return
		}
		respOK(c, map[string]any{"tools": d.Chat.ToolCatalog()})
	}
}

// sessionRename 会话重命名：标题为空/超长直接拒绝（不做静默截断，避免"改了没反应"）。
func sessionRename(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			SessionID string `json:"session_id"`
			Title     string `json:"title"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || strings.TrimSpace(body.SessionID) == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "session_id is required")
			return
		}
		title := strings.TrimSpace(body.Title)
		if title == "" {
			respError(ctx, c, http.StatusBadRequest, "EMPTY_TITLE", "title is required")
			return
		}
		if r := []rune(title); len(r) > 64 {
			title = string(r[:64])
		}
		// 重命名是同族写操作（issue #14 等同族统一）：非本人不能改他人会话标题。
		if _, ok := requireSessionOwner(ctx, c, d, "rename", body.SessionID); !ok {
			return
		}
		if err := d.Sessions.UpdateTitle(ctx, body.SessionID, title); err != nil {
			respError(ctx, c, http.StatusInternalServerError, "RENAME_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"session_id": body.SessionID, "title": title})
	}
}

// sessionPin 置顶/取消置顶：跨设备一致（前端本地置顶只作降级）。
// 归属校验与同族接口统一走 requireSessionOwner（issue #14：非本人 404——
// 此前的 403 会把「id 存在但不属于我」暴露给探测方，与 detail 的 404 不同形）。
func sessionPin(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			SessionID string `json:"session_id"`
			Pinned    bool   `json:"pinned"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || strings.TrimSpace(body.SessionID) == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "session_id is required")
			return
		}
		if _, ok := requireSessionOwner(ctx, c, d, "pin", body.SessionID); !ok {
			return
		}
		if err := d.Sessions.SetPinned(ctx, body.SessionID, body.Pinned); err != nil {
			respError(ctx, c, http.StatusInternalServerError, "PIN_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"session_id": body.SessionID, "pinned": body.Pinned})
	}
}

// ragDocuments 语料清单：知识库面板与"引用来自哪篇"的解释入口。
func ragDocuments(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.RAG == nil {
			respOK(c, map[string]any{"documents": []any{}, "stats": ragStats(d)})
			return
		}
		respOK(c, map[string]any{"documents": d.RAG.Documents(), "stats": ragStats(d)})
	}
}

// ragChunk 取某文档某块全文，用于引用溯源；找不到就 404，不返回近似内容。
func ragChunk(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		doc := strings.TrimSpace(string(c.QueryArgs().Peek("doc")))
		if doc == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_DOC", "doc is required")
			return
		}
		index, _ := strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("index")), "0"))
		if d.RAG == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "RAG_DISABLED", "knowledge base is not configured")
			return
		}
		chunk, ok := d.RAG.ChunkAt(doc, index)
		if !ok {
			respError(ctx, c, http.StatusNotFound, "CHUNK_NOT_FOUND", "chunk not found")
			return
		}
		respOK(c, map[string]any{"chunk": chunk})
	}
}

// embeddingStats 向量化能力状态：未配置时 enabled=false，配置后报模型与已建向量数。
func embeddingStats(d *AiDeps) map[string]any {
	enabled := d.Embedding != nil && d.Embedding.Enabled()
	model := ""
	if d.Embedding != nil {
		model = d.Embedding.Model()
	}
	vectors := 0
	if d.RAG != nil {
		vectors = d.RAG.VectorCount()
	}
	return map[string]any{"enabled": enabled, "model": model, "vectors": vectors}
}

func ragStats(d *AiDeps) map[string]any {
	if d.RAG == nil {
		return map[string]any{"enabled": false, "documents": 0, "chunks": 0}
	}
	return d.RAG.Stats()
}

func clipPreview(text string, n int) string {
	if out, truncated := stringx.TruncRunes(text, n); truncated {
		return out + "…"
	}
	return text
}

// ---------- helpers ----------

func currentUserID(c *app.RequestContext) string {
	if ident := authmw.IdentityOf(c); ident != nil {
		return ident.UserID
	}
	return ""
}

func currentUser(c *app.RequestContext) *chat.UserContext {
	uctx := &chat.UserContext{}
	if ident := authmw.IdentityOf(c); ident != nil {
		uctx.UserID, uctx.FullName, uctx.RawJWT = ident.UserID, ident.FullName, ident.RawToken
	}
	uctx.MachineIP = clientIP(c)
	return uctx
}

// clientIP 取来源 IP：X-Real-IP → X-Forwarded-For 首段 → RemoteAddr。
func clientIP(c *app.RequestContext) string {
	if v := string(c.GetHeader("X-Real-IP")); v != "" {
		return v
	}
	if v := string(c.GetHeader("X-Forwarded-For")); v != "" {
		if idx := strings.IndexByte(v, ','); idx > 0 {
			return strings.TrimSpace(v[:idx])
		}
		return strings.TrimSpace(v)
	}
	if addr := c.RemoteAddr(); addr != nil {
		return addr.String()
	}
	return ""
}

func defaultStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// requireSessionOwner 会话归属校验（issue #14）：detail / summary / delete /
// rename / pin / chat/cancel 同族接口共用的单一入口，避免各 handler 各写一遍
// 再次遗漏。口径：
//   - 会话不存在 → 404 SESSION_NOT_FOUND；
//   - 非本人 → 同样 404 SESSION_NOT_FOUND（响应与不存在逐字同形，不暴露存在性），
//     并额外落一条审计（auditSessionOwnerDenial）便于发现扫描行为；
//   - 归属判定与 chat 内建校验（service.go「会话按用户隔离」）一致：会话
//     user_id 或操作者任一为空 = 存量无绑定数据，放行。
//
// 返回 (sess, true) 表示可继续；(nil, false) 时错误响应已写完。
func requireSessionOwner(ctx context.Context, c *app.RequestContext, d *AiDeps, op, sid string) (*session.Session, bool) {
	sess, err := d.Sessions.GetSession(ctx, sid)
	if err != nil {
		respError(ctx, c, http.StatusNotFound, "SESSION_NOT_FOUND", err.Error())
		return nil, false
	}
	if uid := currentUserID(c); sess.UserID != "" && uid != "" && sess.UserID != uid {
		auditSessionOwnerDenial(ctx, d, c, op, sid, uid)
		respError(ctx, c, http.StatusNotFound, "SESSION_NOT_FOUND", "session not found")
		return nil, false
	}
	return sess, true
}

// auditSessionOwnerDenial 跨用户访问尝试审计（issue #14 期望4）：落 agent_logs
// （request_type=session_owner_denied，metrics/recent 可见），便于发现扫描行为。
// 审计写入失败只记告警，不影响 404 响应。
func auditSessionOwnerDenial(ctx context.Context, d *AiDeps, c *app.RequestContext, op, sid, uid string) {
	if d.Logs == nil {
		return
	}
	now := time.Now().UnixMilli()
	if err := d.Logs.SaveRequest(ctx, logstore.RequestLog{
		SessionID:   sid,
		UserID:      uid,
		RequestType: "session_owner_denied",
		Type:        "request",
		RequestTime: now,
		StartedAt:   now,
		EndedAt:     now,
		Payload: map[string]any{
			"op": op, "path": string(c.Path()), "client_ip": clientIP(c),
		},
	}); err != nil {
		logx.Default().Warn("session owner denial audit persist failed",
			logx.ErrKey, err, "session", sid, "user_id", uid)
	}
}

// ---------- Agent Profile 域（issue #4） ----------

// profileStoreErr 错误 → HTTP 信封（词表错误归一，方言错误兜底 500）。
func profileStoreErr(ctx context.Context, c *app.RequestContext, err error, op string) {
	switch {
	case errors.Is(err, profile.ErrNotFound):
		respError(ctx, c, http.StatusNotFound, "PROFILE_NOT_FOUND", err.Error())
	case errors.Is(err, profile.ErrInvalidName):
		respError(ctx, c, http.StatusBadRequest, "INVALID_PROFILE_NAME", err.Error())
	case errors.Is(err, profile.ErrDuplicate):
		respError(ctx, c, http.StatusConflict, "PROFILE_EXISTS", err.Error())
	case errors.Is(err, profile.ErrUnavailable):
		respError(ctx, c, http.StatusServiceUnavailable, "PROFILE_DISABLED", "profile store is not configured")
	default:
		respError(ctx, c, http.StatusInternalServerError, op+"_FAILED", err.Error())
	}
}

// listProfiles 全量 Profile（审计面：工具集/策略/预算声明可查看）。
func listProfiles(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		list, err := d.Profiles.List(ctx)
		if err != nil {
			profileStoreErr(ctx, c, err, "LIST")
			return
		}
		respOK(c, map[string]any{"profiles": list})
	}
}

// getProfile 单个 Profile（:name 路由）。
func getProfile(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		name := strings.TrimSpace(c.Param("name"))
		p, err := d.Profiles.Get(ctx, name)
		if err != nil {
			profileStoreErr(ctx, c, err, "GET")
			return
		}
		respOK(c, map[string]any{"profile": p})
	}
}

// createProfile 新建 Profile（词形/查重 fail-fast）。
func createProfile(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var p profile.Profile
		if err := json.Unmarshal(c.Request.Body(), &p); err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "invalid profile json: "+err.Error())
			return
		}
		if err := d.Profiles.Create(ctx, &p); err != nil {
			profileStoreErr(ctx, c, err, "CREATE")
			return
		}
		respOK(c, map[string]any{"profile": p})
	}
}

// updateProfile 更新 Profile（按 name 定位）。
func updateProfile(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var p profile.Profile
		if err := json.Unmarshal(c.Request.Body(), &p); err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "invalid profile json: "+err.Error())
			return
		}
		if err := d.Profiles.Update(ctx, &p); err != nil {
			profileStoreErr(ctx, c, err, "UPDATE")
			return
		}
		respOK(c, map[string]any{"profile": p})
	}
}

// deleteProfile 删除 Profile（绑定它的会话自动回落缺省行为——activeProfile
// 对 ErrNotFound 静默回落，不阻断对话）。
func deleteProfile(d *AiDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		var body struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil || strings.TrimSpace(body.Name) == "" {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "name is required")
			return
		}
		if err := d.Profiles.Delete(ctx, strings.TrimSpace(body.Name)); err != nil {
			profileStoreErr(ctx, c, err, "DELETE")
			return
		}
		respOK(c, map[string]any{"deleted": true})
	}
}
