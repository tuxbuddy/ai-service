// incident.go 故障案例路由（ai-service #7，闭环第 9 阶段「沉淀」）：
//
//	POST /api/v1/diagnosis-tasks/:id/export-case  端到端诊断 → 完整案例（判据 1）
//	POST /api/v1/incident-cases                   手工创建（CRUD-lite）
//	GET  /api/v1/incident-cases                   列表（项目/标签/Runbook 过滤）
//	GET  /api/v1/incident-cases/search            检索（判据 2：q+tags+limit）
//	GET  /api/v1/incident-cases/:id               详情（项目作用域校验）
//	PUT  /api/v1/incident-cases/:id               局部更新（复核后标 verified 等）
//
// 作用域：项目过滤按 project_id 严格匹配（携带 project_id 时仅见本项目案例，
// 不静默混入他项目/未归属案例）；鉴权走全局 JWT 中间件（bootstrap 注册序）。
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/gormx"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	diagmodel "github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// IncidentDeps 故障案例路由依赖。
type IncidentDeps struct {
	Manager *tools.ManagerClient
	// Cases 案例仓储；nil = 案例接口返回 503（能力关闭，不伪装成功）。
	Cases *incident.Store
	// Probes manage-service 诊断任务客户端；nil = 从管控面任务导出不可用。
	Probes *probes.Client
	// Diag diaglite/diagagent HTTP 客户端；nil = 从自有诊断会话/任务导出不可用。
	Diag *tools.DiagClient
}

// 导出来源取值。
const (
	srcAuto      = "auto"
	srcManage    = "manage"
	srcDiagAgent = "diagagent"
	srcDiaglite  = "diaglite"
)

// 导出/查询的哨兵错误：区分「来源不存在」与「来源未到终态」（auto 回退用）。
var (
	errSourceNotFound = errors.New("来源不存在")
	errSourceBusy     = errors.New("来源未到终态")
)

// RegisterIncident 挂载 /api/v1 故障案例路由。
func RegisterIncident(h *server.Hertz, deps *IncidentDeps) {
	g := h.Group("/api/v1")
	g.POST("/diagnosis-tasks/:id/export-case", exportCase(deps))
	g.POST("/incident-cases", createCase(deps))
	g.POST("/incident-cases/remediation", archiveRemediation(deps))
	g.GET("/incident-cases", listCases(deps))
	g.GET("/incident-cases/search", searchCases(deps))
	g.GET("/incident-cases/:id", getCase(deps))
	g.PUT("/incident-cases/:id", updateCase(deps))
}

// ---------- 导出（判据 1） ----------

// exportCaseBody 导出请求体（全部可选；空体 = 纯按来源推导）。
type exportCaseBody struct {
	Source                 string   `json:"source"` // auto|manage|diagagent|diaglite
	Title                  string   `json:"title"`
	Tags                   []string `json:"tags"`
	RunbookRef             string   `json:"runbook_ref"`
	RootCause              string   `json:"root_cause"`
	Plan                   string   `json:"plan"`
	VerificationStatus     string   `json:"verification_status"`
	VerificationConclusion string   `json:"verification_conclusion"`
	ProjectID              *uint64  `json:"project_id"`
}

func exportCase(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		id := strings.TrimSpace(c.Param("id"))
		if id == "" {
			respError(ctx, c, http.StatusBadRequest, "MISSING_ID", "task id is required")
			return
		}
		var body exportCaseBody
		if raw := c.Request.Body(); len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
				return
			}
		}
		if body.VerificationStatus != "" && !incident.IsValidVerificationStatus(body.VerificationStatus) {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST",
				"verification_status 需为 verified/failed/unverified")
			return
		}
		in := incident.ExportInput{
			Title: body.Title, Tags: body.Tags, RunbookRef: body.RunbookRef,
			RootCause: body.RootCause, Plan: body.Plan,
			VerificationStatus:     body.VerificationStatus,
			VerificationConclusion: body.VerificationConclusion,
			ProjectID:              body.ProjectID,
		}
		cse, source, err := resolveExport(ctx, d, id, strings.ToLower(strings.TrimSpace(body.Source)), in)
		if err != nil {
			writeExportError(ctx, c, err)
			return
		}
		saved, err := d.Cases.UpsertBySource(ctx, cse)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "EXPORT_SAVE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"case": saved, "source": source})
	}
}

// resolveExport 按 source（或 auto 探测）从来源构建案例。
func resolveExport(ctx context.Context, d *IncidentDeps, id, source string, in incident.ExportInput) (*incident.Case, string, error) {
	switch source {
	case "", srcAuto:
		// 纯数字 id → 管控面诊断任务；否则先 diagagent 会话、再 diaglite 任务
		//（两者 id 同为 32 位十六进制，按「会话优先、任务兜底」探测）。
		if _, err := strconv.ParseUint(id, 10, 64); err == nil && d.Probes != nil {
			c, err := exportManage(ctx, d, id, in)
			return c, srcManage, err
		}
		if d.Diag != nil {
			c, err := exportDiagSession(ctx, d, id, in)
			if err == nil {
				return c, srcDiagAgent, nil
			}
			if !errors.Is(err, errSourceNotFound) {
				return nil, "", err
			}
			c2, err2 := exportDiagliteTask(ctx, d, id, in)
			if err2 == nil {
				return c2, srcDiaglite, nil
			}
			if !errors.Is(err2, errSourceNotFound) {
				return nil, "", err2
			}
			return nil, "", fmt.Errorf("%w: 未找到 id %s 对应的诊断会话/任务", errSourceNotFound, id)
		}
		if d.Probes != nil {
			// 仅配置了管控面：非数字 id 无法解析。
			return nil, "", fmt.Errorf("%w: 非数字 id 需要 diagagent/diaglite 配置", errSourceNotFound)
		}
		return nil, "", fmt.Errorf("%w: 未配置任何诊断来源（DIAG_EVIDENCE_BASE_URL / DIAGAGENT_BASE_URL）", errSourceNotFound)
	case srcManage:
		if d.Probes == nil {
			return nil, "", fmt.Errorf("%w: 未配置 DIAG_EVIDENCE_BASE_URL（管控面导出不可用）", errSourceNotFound)
		}
		c, err := exportManage(ctx, d, id, in)
		return c, srcManage, err
	case srcDiagAgent:
		if d.Diag == nil {
			return nil, "", fmt.Errorf("%w: 未配置 DIAGAGENT_BASE_URL（会话导出不可用）", errSourceNotFound)
		}
		c, err := exportDiagSession(ctx, d, id, in)
		return c, srcDiagAgent, err
	case srcDiaglite:
		if d.Diag == nil {
			return nil, "", fmt.Errorf("%w: 未配置 DIAGLITE_BASE_URL（任务导出不可用）", errSourceNotFound)
		}
		c, err := exportDiagliteTask(ctx, d, id, in)
		return c, srcDiaglite, err
	default:
		return nil, "", fmt.Errorf("%w: 未知 source %q（auto|manage|diagagent|diaglite）", incident.ErrValidation, source)
	}
}

func exportManage(ctx context.Context, d *IncidentDeps, id string, in incident.ExportInput) (*incident.Case, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 {
		return nil, fmt.Errorf("%w: 管控面任务 id 需为数字: %q", incident.ErrValidation, id)
	}
	tv, err := d.Probes.GetTask(ctx, n)
	if err != nil {
		return nil, fmt.Errorf("拉取诊断任务失败: %w", err)
	}
	if tv == nil || tv.ID == 0 {
		return nil, fmt.Errorf("%w: 管控面未返回任务", errSourceNotFound)
	}
	if isManageBusy(tv.Status) {
		return nil, fmt.Errorf("%w: 任务状态 %s（pending/running 不可导出）", errSourceBusy, tv.Status)
	}
	return incident.NewFromManageTask(tv, in)
}

func exportDiagSession(ctx context.Context, d *IncidentDeps, id string, in incident.ExportInput) (*incident.Case, error) {
	raw, err := d.Diag.SessionJSON(ctx, id)
	if errors.Is(err, tools.ErrDiagnosticSourceMissing) {
		return nil, errSourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("拉取诊断会话失败: %w", err)
	}
	var v incident.DiagSessionView
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("解析诊断会话失败: %w", err)
	}
	if strings.TrimSpace(v.ID) == "" {
		return nil, fmt.Errorf("%w: diagagent 未返回会话", errSourceNotFound)
	}
	if st := strings.ToLower(v.Status); st == "pending" || st == "running" {
		return nil, fmt.Errorf("%w: 会话状态 %s", errSourceBusy, v.Status)
	}
	return incident.NewFromDiagSession(v, in)
}

func exportDiagliteTask(ctx context.Context, d *IncidentDeps, id string, in incident.ExportInput) (*incident.Case, error) {
	raw, err := d.Diag.TaskJSON(ctx, id)
	if errors.Is(err, tools.ErrDiagnosticSourceMissing) {
		return nil, errSourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("拉取 diaglite 任务失败: %w", err)
	}
	var t diagmodel.Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("解析 diaglite 任务失败: %w", err)
	}
	if strings.TrimSpace(t.ID) == "" {
		return nil, fmt.Errorf("%w: diaglite 未返回任务", errSourceNotFound)
	}
	if t.Status == diagmodel.StatusPending || t.Status == diagmodel.StatusRunning {
		return nil, fmt.Errorf("%w: 任务状态 %s", errSourceBusy, t.Status)
	}
	return incident.NewFromDiagliteTask(&t, in)
}

func isManageBusy(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "running", "leased", "created":
		return true
	}
	return false
}

func writeExportError(ctx context.Context, c *app.RequestContext, err error) {
	switch {
	case errors.Is(err, incident.ErrValidation):
		respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
	case errors.Is(err, errSourceBusy):
		respError(ctx, c, http.StatusConflict, "SOURCE_NOT_FINISHED", err.Error())
	case errors.Is(err, errSourceNotFound):
		respError(ctx, c, http.StatusNotFound, "SOURCE_NOT_FOUND", err.Error())
	default:
		respError(ctx, c, http.StatusBadGateway, "SOURCE_FETCH_FAILED", err.Error())
	}
}

// ---------- CRUD-lite ----------

// createCaseBody 手工创建入参。
type createCaseBody struct {
	Title                  string   `json:"title"`
	ProjectID              uint64   `json:"project_id"`
	Phenomenon             string   `json:"phenomenon"`
	EvidenceIDs            []string `json:"evidence_ids"`
	RootCause              string   `json:"root_cause"`
	Plan                   string   `json:"plan"`
	ExecutionRecord        string   `json:"execution_record"`
	VerificationStatus     string   `json:"verification_status"`
	VerificationConclusion string   `json:"verification_conclusion"`
	TaskIDs                []string `json:"task_ids"`
	SessionID              string   `json:"session_id"`
	RunbookRef             string   `json:"runbook_ref"`
	Tags                   []string `json:"tags"`
}

func createCase(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		var body createCaseBody
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		cse := &incident.Case{
			ProjectID:       body.ProjectID,
			Title:           body.Title,
			Phenomenon:      body.Phenomenon,
			EvidenceIDs:     body.EvidenceIDs,
			RootCause:       body.RootCause,
			Plan:            body.Plan,
			ExecutionRecord: body.ExecutionRecord,
			Verification: incident.Verification{
				Status:     body.VerificationStatus,
				Conclusion: body.VerificationConclusion,
			},
			TaskIDs:    body.TaskIDs,
			SessionID:  body.SessionID,
			SourceType: incident.SourceManual,
			RunbookRef: body.RunbookRef,
			Tags:       body.Tags,
		}
		if err := d.Cases.Create(ctx, cse); err != nil {
			if errors.Is(err, incident.ErrValidation) {
				respError(ctx, c, http.StatusBadRequest, "VALIDATION_FAILED", err.Error())
				return
			}
			respError(ctx, c, http.StatusInternalServerError, "CREATE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"case": cse})
	}
}

// listCases 列表：?project_id=&tags=a,b&runbook_ref=&limit=&offset=
func listCases(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		filter := incident.ListFilter{
			Tags:       splitCSV(string(c.QueryArgs().Peek("tags"))),
			RunbookRef: strings.TrimSpace(string(c.QueryArgs().Peek("runbook_ref"))),
		}
		if _, ok := parseProjectScope(ctx, c, &filter.ProjectID); !ok {
			return
		}
		filter.IncludeRemediation = canReadRemediation(ctx, c, d, filter.ProjectID)
		filter.Limit, _ = strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("limit")), "50"))
		filter.Offset, _ = strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("offset")), "0"))
		list, total, err := d.Cases.List(ctx, filter)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "LIST_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"cases": list, "total": total})
	}
}

// searchCases 检索（判据 2）：?q=&tags=&limit=&project_id=&runbook_ref=
func searchCases(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		in := incident.SearchInput{
			Q:          string(c.QueryArgs().Peek("q")),
			Tags:       splitCSV(string(c.QueryArgs().Peek("tags"))),
			RunbookRef: strings.TrimSpace(string(c.QueryArgs().Peek("runbook_ref"))),
		}
		if _, ok := parseProjectScope(ctx, c, &in.ProjectID); !ok {
			return
		}
		in.IncludeRemediation = canReadRemediation(ctx, c, d, in.ProjectID)
		in.Limit, _ = strconv.Atoi(defaultStr(string(c.QueryArgs().Peek("limit")), "20"))
		list, err := d.Cases.Search(ctx, in)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "SEARCH_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"cases": list, "count": len(list), "query": in.Q})
	}
}

// getCase 详情（?project_id= 携带时做项目作用域校验，越权按 404）。
func getCase(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		id := strings.TrimSpace(c.Param("id"))
		var scope *uint64
		if _, ok := parseProjectScope(ctx, c, &scope); !ok {
			return
		}
		cse, err := d.Cases.GetScoped(ctx, id, scope)
		if err != nil {
			if gormx.IsNotFound(err) {
				respError(ctx, c, http.StatusNotFound, "CASE_NOT_FOUND", "case not found")
				return
			}
			respError(ctx, c, http.StatusInternalServerError, "GET_FAILED", err.Error())
			return
		}
		if cse.SourceType == incident.SourceRemediation && !canReadRemediation(ctx, c, d, scope) {
			respError(ctx, c, http.StatusNotFound, "CASE_NOT_FOUND", "case not found")
			return
		}
		respOK(c, map[string]any{"case": cse})
	}
}

// updateCase 局部更新：只覆盖请求体里出现的字段（阶段标注按单源重算）。
func updateCase(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident case store is not configured")
			return
		}
		id := strings.TrimSpace(c.Param("id"))
		var scope *uint64
		if _, ok := parseProjectScope(ctx, c, &scope); !ok {
			return
		}
		// 先做作用域校验（越权按 404，不暴露存在性），再应用补丁。
		current, err := d.Cases.GetScoped(ctx, id, scope)
		if err == nil && current.SourceType == incident.SourceRemediation {
			respError(ctx, c, http.StatusNotFound, "CASE_NOT_FOUND", "case not found")
			return
		}
		if err != nil {
			if gormx.IsNotFound(err) {
				respError(ctx, c, http.StatusNotFound, "CASE_NOT_FOUND", "case not found")
				return
			}
			respError(ctx, c, http.StatusInternalServerError, "GET_FAILED", err.Error())
			return
		}
		var body struct {
			Title                  *string   `json:"title"`
			Phenomenon             *string   `json:"phenomenon"`
			RootCause              *string   `json:"root_cause"`
			Plan                   *string   `json:"plan"`
			ExecutionRecord        *string   `json:"execution_record"`
			VerificationStatus     *string   `json:"verification_status"`
			VerificationConclusion *string   `json:"verification_conclusion"`
			RunbookRef             *string   `json:"runbook_ref"`
			EvidenceIDs            *[]string `json:"evidence_ids"`
			TaskIDs                *[]string `json:"task_ids"`
			Tags                   *[]string `json:"tags"`
			ProjectID              *uint64   `json:"project_id"`
		}
		if err := json.Unmarshal(c.Request.Body(), &body); err != nil {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		if body.VerificationStatus != nil && !incident.IsValidVerificationStatus(*body.VerificationStatus) {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST",
				"verification_status 需为 verified/failed/unverified")
			return
		}
		patch := incident.Patch{
			Title: body.Title, Phenomenon: body.Phenomenon,
			RootCause: body.RootCause, Plan: body.Plan,
			ExecutionRecord:        body.ExecutionRecord,
			VerificationStatus:     body.VerificationStatus,
			VerificationConclusion: body.VerificationConclusion,
			RunbookRef:             body.RunbookRef,
			EvidenceIDs:            body.EvidenceIDs,
			TaskIDs:                body.TaskIDs,
			Tags:                   body.Tags,
			ProjectID:              body.ProjectID,
		}
		cse, err := d.Cases.Update(ctx, id, patch)
		if err != nil {
			if errors.Is(err, incident.ErrValidation) {
				respError(ctx, c, http.StatusBadRequest, "VALIDATION_FAILED", err.Error())
				return
			}
			if gormx.IsNotFound(err) {
				respError(ctx, c, http.StatusNotFound, "CASE_NOT_FOUND", "case not found")
				return
			}
			respError(ctx, c, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
			return
		}
		respOK(c, map[string]any{"case": cse})
	}
}

// ---------- helpers ----------

// parseProjectScope 解析 project_id 查询参数：缺省 = 不过滤（nil）；非法值 400。
// 返回 (解析结果, ok)——ok=false 表示已写 400 响应，调用方直接 return。
func parseProjectScope(ctx context.Context, c *app.RequestContext, dst **uint64) (*uint64, bool) {
	raw := strings.TrimSpace(string(c.QueryArgs().Peek("project_id")))
	if raw == "" {
		return nil, true
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "project_id 需为非负整数")
		return nil, false
	}
	*dst = &n
	return &n, true
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
