// Package incident 故障案例结构化沉淀（ai-service #7，闭环第 9 阶段「沉淀」）：
//
//	现象(phenomenon) → 证据(evidence_id 集) → 根因(root_cause) → 计划(plan)
//	→ 执行记录(execution) → 验证结论(verification: verified/failed/unverified)
//
// 整链可检索；与诊断任务/会话互引（task_ids/session_id/source_*）、与 Runbook
// 互引（runbook_ref + tags 中的 skill 标记）；失败案例如实标注未打通阶段
// （stages_completed + partial，绝不把半截链伪装成完整案例）。
//
// 检索为词法打分（rag.Tokenize 与知识库同口径）+ 可选 embedding 重排
// （Embedder 未配置/失败时保持词法序，不静默冒充语义检索）。
package incident

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"

	"github.com/oekit/authx/uidgen"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/diag/probes"
)

// 整链六阶段（沉淀完整性判据；StagesCompleted 记录实际打通的子集）。
const (
	StagePhenomenon   = "phenomenon"
	StageEvidence     = "evidence"
	StageRootCause    = "root_cause"
	StagePlan         = "plan"
	StageExecution    = "execution"
	StageVerification = "verification"
)

// Stages 整链阶段全集（顺序即链路顺序）。
var Stages = []string{
	StagePhenomenon, StageEvidence, StageRootCause,
	StagePlan, StageExecution, StageVerification,
}

// 验证状态取值（verification.status）。
const (
	VerifyVerified   = "verified"   // 结论经复核正确
	VerifyFailed     = "failed"     // 验证不通过 / 诊断链路未打通
	VerifyUnverified = "unverified" // 已有产出但未复核（自动归档初值）
)

// 来源类型取值（source_type，与 source_id 组成幂等键）。
const (
	SourceRemediation  = "remediation"
	SourceManageTask   = "manage_task"
	SourceDiagSession  = "diag_session"
	SourceDiagliteTask = "diaglite_task"
	SourceManual       = "manual"
)

// MinRetentionDays 诊断结论最短保留期（对齐 TuxBuddy#12 存储设计：≥180 天）。
const MinRetentionDays = 180

// ErrValidation 参数校验失败（API 层映射 400；其余错误按 500/502 处理）。
var ErrValidation = errors.New("incident: 参数校验失败")

// Verification 验证结论 + 状态。
type Verification struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
}

// Case 案例领域视图（API JSON 形态；与 model.IncidentCase 双向映射）。
type Case struct {
	ID              string       `json:"id"`
	ProjectID       uint64       `json:"project_id"`
	Title           string       `json:"title"`
	Phenomenon      string       `json:"phenomenon"`
	EvidenceIDs     []string     `json:"evidence_ids"`
	RootCause       string       `json:"root_cause,omitempty"`
	Plan            string       `json:"plan,omitempty"`
	ExecutionRecord string       `json:"execution_record,omitempty"`
	Verification    Verification `json:"verification"`
	TaskIDs         []string     `json:"task_ids,omitempty"`
	SessionID       string       `json:"session_id,omitempty"`
	SourceType      string       `json:"source_type"`
	SourceID        string       `json:"source_id"`
	RunbookRef      string       `json:"runbook_ref,omitempty"`
	Tags            []string     `json:"tags,omitempty"`
	// StagesCompleted 实际打通的阶段（失败案例如实只记打通的那几段）。
	StagesCompleted []string `json:"stages_completed"`
	// Partial 未打通全链（len(StagesCompleted) < 6 时为 true）。
	Partial bool `json:"partial"`
	// Conclusion 结构化诊断结论（#8 权威块；来源为 diagagent 会话时携带，
	// 合格结论的根因/建议动作已并入 RootCause/Plan 字段——此处原样留痕
	// 供审计与可追溯率计量，不合格结论的 InvalidReason 可见）。
	Conclusion *model.DiagnosisConclusion `json:"conclusion,omitempty"`
	// Score 检索排序分（仅检索结果携带，不落库）。
	Score     float64   `json:"score,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// IsValidVerificationStatus 判断验证状态是否为三态之一。
func IsValidVerificationStatus(s string) bool {
	switch s {
	case VerifyVerified, VerifyFailed, VerifyUnverified:
		return true
	}
	return false
}

// newCaseID 案例主键（case_ 前缀 + uuid，与附件 att_ 形态对齐）。
func newCaseID() string { return "case_" + uidgen.UUIDWithHyphen() }

// RefreshStages 按字段实际内容重算 StagesCompleted 与 Partial（单源：
// 创建/更新/导出/归档都走这里，阶段标注不会与字段内容脱节）。
//
// 阶段判定口径：
//   - phenomenon/plan/execution：对应字段非空即算打通；
//   - evidence：至少沉淀 1 条 evidence_id；
//   - root_cause：与 evidence_ids **强绑定**（#8）——根因文本非空且
//     至少引用 1 条证据才算打通；只有文本没有证据引用的根因不算数
//     （可追溯率 100% 的门槛在阶段侧的落点），如实保持 partial；
//   - verification：仅 verified 算打通——unverified 是「待复核」、failed 是
//     「没打通」，两者都不得计入完整链。
func (c *Case) RefreshStages() {
	done := make([]string, 0, len(Stages))
	add := func(cond bool, stage string) {
		if cond {
			done = append(done, stage)
		}
	}
	add(strings.TrimSpace(c.Phenomenon) != "", StagePhenomenon)
	add(len(c.EvidenceIDs) > 0, StageEvidence)
	add(strings.TrimSpace(c.RootCause) != "" && len(c.EvidenceIDs) > 0, StageRootCause)
	add(strings.TrimSpace(c.Plan) != "", StagePlan)
	add(strings.TrimSpace(c.ExecutionRecord) != "", StageExecution)
	add(c.Verification.Status == VerifyVerified, StageVerification)
	c.StagesCompleted = done
	c.Partial = len(done) < len(Stages)
}

// normalize 创建/归档前的规整：id、source 默认值、去空、验证状态缺省、阶段重算。
func (c *Case) normalize() error {
	c.ID = strings.TrimSpace(c.ID)
	if c.ID == "" {
		c.ID = newCaseID()
	}
	c.Title = strings.TrimSpace(c.Title)
	if c.Title == "" {
		return fmt.Errorf("%w: title 不能为空", ErrValidation)
	}
	if r := []rune(c.Title); len(r) > 200 {
		c.Title = string(r[:200])
	}
	c.EvidenceIDs = dedupNonEmpty(c.EvidenceIDs)
	c.TaskIDs = dedupNonEmpty(c.TaskIDs)
	c.Tags = dedupNonEmpty(c.Tags)
	if c.Verification.Status == "" {
		c.Verification.Status = VerifyUnverified
	}
	if !IsValidVerificationStatus(c.Verification.Status) {
		return fmt.Errorf("%w: verification.status 需为 verified/failed/unverified: %q",
			ErrValidation, c.Verification.Status)
	}
	if c.SourceType == "" {
		c.SourceType = SourceManual
	}
	if c.SourceID == "" {
		c.SourceID = c.ID
	}
	c.RefreshStages()
	return nil
}

func dedupNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// ---------- 导出/归档构建器 ----------

// ExportInput 导出/构建时的人工补充输入（全部可选；空 = 按来源推导）。
type ExportInput struct {
	Title                  string
	Tags                   []string
	RunbookRef             string
	RootCause              string
	Plan                   string
	VerificationStatus     string // 空 = 按来源状态推导
	VerificationConclusion string
	// ProjectID 非 nil 时覆盖来源任务的项目归属。
	ProjectID *uint64
}

// applyInput 把人工补充叠到案例上（非空才覆盖，保持来源推导为底）。
func applyInput(c *Case, in ExportInput) {
	if t := strings.TrimSpace(in.Title); t != "" {
		c.Title = t
	}
	if len(in.Tags) > 0 {
		c.Tags = dedupNonEmpty(append(c.Tags, in.Tags...))
	}
	if r := strings.TrimSpace(in.RunbookRef); r != "" {
		c.RunbookRef = r
	}
	if r := strings.TrimSpace(in.RootCause); r != "" {
		c.RootCause = r
	}
	if p := strings.TrimSpace(in.Plan); p != "" {
		c.Plan = p
	}
	if in.ProjectID != nil {
		c.ProjectID = *in.ProjectID
	}
	if in.VerificationStatus != "" {
		c.Verification.Status = in.VerificationStatus
	}
	if v := strings.TrimSpace(in.VerificationConclusion); v != "" {
		c.Verification.Conclusion = v
	}
}

// ToolCall 一次诊断工具调用留痕（归档执行记录 / 会话导出共用；diagagent
// RunOutcome 与会话 JSON 均按此形态携带）。
type ToolCall struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Preset string `json:"preset,omitempty"`
	TaskID string `json:"task_id,omitempty"`
	Error  string `json:"error,omitempty"`
}

// DiagSessionView diagagent 会话导出视图（JSON 键对齐 diagagent.Session，
// evidence_ids/task_ids 由会话归档元数据携带；tool_calls 仅归档路径填充——
// 会话 JSON 不落工具明细时导出侧为空，不编造）。
type DiagSessionView struct {
	ID          string     `json:"id"`
	IP          string     `json:"ip"`
	Q           string     `json:"q"`
	Status      string     `json:"status"`
	Report      string     `json:"report,omitempty"`
	Error       string     `json:"error,omitempty"`
	EvidenceIDs []string   `json:"evidence_ids,omitempty"`
	TaskIDs     []string   `json:"task_ids,omitempty"`
	ToolCalls   []ToolCall `json:"tool_calls,omitempty"`
	// Conclusion 结构化诊断结论（#8 权威块；会话 JSON 的 conclusion 字段
	// 原样映射——合格结论驱动案例根因/计划，不合格结论仅留痕）。
	Conclusion *model.DiagnosisConclusion `json:"conclusion,omitempty"`
}

// NewFromManageTask 由 manage-service 诊断任务导出案例（判据 1：整链 + 全部
// evidence_id）。任务内联证据按 Evidence Contract 形态递归抽取 evidence_id。
func NewFromManageTask(tv *probes.TaskView, in ExportInput) (*Case, error) {
	if tv == nil || tv.ID == 0 {
		return nil, fmt.Errorf("%w: 诊断任务为空", ErrValidation)
	}
	phenomenon := strings.TrimSpace(tv.Summary)
	if phenomenon == "" {
		phenomenon = fmt.Sprintf("诊断模板 %s（agent=%d resource=%s）",
			tv.Template, tv.AgentID, tv.ResourceID)
	}
	status, conclusion := verifyFromManageStatus(tv.Status, tv.Message)
	c := &Case{
		ProjectID:    tv.ProjectID,
		Title:        fmt.Sprintf("诊断任务 #%d %s", tv.ID, tv.Template),
		Phenomenon:   phenomenon,
		EvidenceIDs:  ExtractEvidenceIDs(tv.Evidence),
		Verification: Verification{Status: status, Conclusion: conclusion},
		TaskIDs:      []string{fmt.Sprintf("%d", tv.ID)},
		SourceType:   SourceManageTask,
		SourceID:     fmt.Sprintf("%d", tv.ID),
	}
	c.ExecutionRecord = mustJSON(map[string]any{
		"source":            "manage_service",
		"task_id":           tv.ID,
		"template":          tv.Template,
		"status":            tv.Status,
		"duration_sec":      tv.DurationSec,
		"actual_runtime_ms": tv.ActualRuntimeMs,
		"summary":           tv.Summary,
		"message":           tv.Message,
		"artifact":          tv.Artifact,
		"operator":          tv.OperatorName,
		"approved_by":       tv.ApprovedByName,
		"started_at":        tv.StartedAt,
		"finished_at":       tv.FinishedAt,
	})
	applyInput(c, in)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// verifyFromManageStatus 任务状态 → 验证状态推导：成功=待复核（unverified），
// 失败/取消/超时=failed 并带上 message（不把失败任务说成已验证）。
func verifyFromManageStatus(status, message string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "error", "canceled", "cancelled", "timeout", "dispatch_error":
		return VerifyFailed, strings.TrimSpace(message)
	default:
		return VerifyUnverified, ""
	}
}

// reviewedConclusion 在跨版本导出时重新检查旧会话标为有效的结论。
// 补充复核状态时只改副本，保留原会话供审计。
func (v DiagSessionView) reviewedConclusion() *model.DiagnosisConclusion {
	d := v.Conclusion
	if d == nil || !d.Valid {
		return d
	}
	code := d.HistoryConflict(v.Report)
	if code == "" {
		return d
	}
	reviewed := *d
	reviewed.Valid = false
	reviewed.ObservationConflict = code
	reviewed.InvalidReason = "观测冲突，请复核原始数据"
	return &reviewed
}

// NewFromDiagSession 由 ai-service 自有诊断会话（diagagent）导出/归档案例。
// failed 会话如实标 verification=failed 并只记打通阶段（RefreshStages 兜底）。
func NewFromDiagSession(v DiagSessionView, in ExportInput) (*Case, error) {
	if strings.TrimSpace(v.ID) == "" {
		return nil, fmt.Errorf("%w: 会话 id 为空", ErrValidation)
	}
	phenomenon := fmt.Sprintf("目标机 %s\n问题: %s", strings.TrimSpace(v.IP), strings.TrimSpace(v.Q))
	status := VerifyUnverified
	conclusion := ""
	if strings.EqualFold(v.Status, "failed") {
		status = VerifyFailed
		conclusion = strings.TrimSpace(v.Error)
	}
	title := fmt.Sprintf("诊断 %s：%s", strings.TrimSpace(v.IP), clip(v.Q, 60))
	c := &Case{
		Title:        title,
		Phenomenon:   phenomenon,
		EvidenceIDs:  v.EvidenceIDs,
		Verification: Verification{Status: status, Conclusion: conclusion},
		TaskIDs:      v.TaskIDs,
		SessionID:    v.ID,
		SourceType:   SourceDiagSession,
		SourceID:     v.ID,
		Conclusion:   v.reviewedConclusion(),
	}
	// 结构化结论并入案例字段（#8 导出接缝）：
	//   - 拒收的引用只留在原始结论里，不能扩大会话证据集。
	//   - 仅**合格**结论的根因/建议动作可写入 RootCause/Plan（人工入参优先），
	//     不合格结论（无 evidence_id 引用等）被拒收为权威块——只留痕不冒充。
	if d := c.Conclusion; d != nil && d.Valid && strings.EqualFold(v.Status, "success") {
		c.EvidenceIDs = append(append([]string{}, c.EvidenceIDs...), d.EvidenceIDs...)
		// An honest refusal may be structurally valid. It is not a diagnosis.
		if d.Status == model.ConclusionStatusUnverified {
			if r := strings.TrimSpace(in.RootCause); r == "" {
				if rc := strings.TrimSpace(d.RootCause); rc != "" {
					c.RootCause = rc
				}
			}
			if p := strings.TrimSpace(in.Plan); p == "" && len(d.SuggestedActions) > 0 {
				c.Plan = strings.Join(d.SuggestedActions, "\n")
			}
		}
	}
	// 执行记录：状态 + 报告（或错误）+ 工具调用留痕。报告截断防单行过大。
	exec := map[string]any{
		"source": "diagagent_session",
		"status": v.Status,
	}
	if r := strings.TrimSpace(v.Report); r != "" {
		exec["report"] = clip(r, 64*1024)
	}
	if e := strings.TrimSpace(v.Error); e != "" {
		exec["error"] = e
	}
	if len(v.ToolCalls) > 0 {
		exec["tools"] = v.ToolCalls
	}
	c.ExecutionRecord = mustJSON(exec)
	applyInput(c, in)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// NewFromDiagliteTask 由 ai-service 自有 diaglite 任务导出案例。diaglite 任务
// 无内联 evidence_id（证据在会话/管控面侧）——evidence 阶段如实留空不编造。
func NewFromDiagliteTask(t *model.Task, in ExportInput) (*Case, error) {
	if t == nil || strings.TrimSpace(t.ID) == "" {
		return nil, fmt.Errorf("%w: diaglite 任务为空", ErrValidation)
	}
	phenomenon := strings.TrimSpace(t.Title)
	if phenomenon == "" {
		phenomenon = fmt.Sprintf("diaglite 任务 %s（ip=%s preset=%s）", t.ID, t.IP, t.PresetID)
	}
	status, conclusion := verifyFromDiagliteStatus(t.Status, t.Msg)
	c := &Case{
		Title:        firstNonEmpty(t.Title, fmt.Sprintf("diaglite 任务 %s", t.ID)),
		Phenomenon:   phenomenon,
		Verification: Verification{Status: status, Conclusion: conclusion},
		TaskIDs:      []string{t.ID},
		SourceType:   SourceDiagliteTask,
		SourceID:     t.ID,
	}
	c.ExecutionRecord = mustJSON(map[string]any{
		"source":    "diaglite_task",
		"id":        t.ID,
		"ip":        t.IP,
		"targets":   t.Targets,
		"preset_id": t.PresetID,
		"command":   clip(t.Command, 2000),
		"status":    t.Status,
		"exit_code": t.ExitCode,
		"msg":       t.Msg,
		"output":    clip(t.Output, 64*1024),
	})
	applyInput(c, in)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

func verifyFromDiagliteStatus(status model.TaskStatus, msg string) (string, string) {
	switch status {
	case model.StatusFailed, model.StatusTimeout, model.StatusDispError:
		return VerifyFailed, strings.TrimSpace(msg)
	default:
		return VerifyUnverified, ""
	}
}

// ExtractEvidenceIDs 从任务内联证据 JSON 递归抽取 evidence_id 集（保序去重）。
//
// 兼容三种形态（manage-service 契约的演化面）：
//   - 对象里键 "evidence_id"（字符串）与 "evidence_ids"（字符串数组）；
//   - 数组元素为带 evidence_id 的对象（记录列表）；
//   - 根即字符串数组（直接的 id 列表）。
//
// map 键按字典序遍历，保证同输入同输出（map 随机序不外泄）。
func ExtractEvidenceIDs(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	// 根为字符串数组：视为直接的 id 列表。
	if arr, ok := v.([]any); ok && allStrings(arr) {
		out := make([]string, 0, len(arr))
		for _, e := range arr {
			if s := strings.TrimSpace(e.(string)); s != "" {
				out = append(out, s)
			}
		}
		return dedupNonEmpty(out)
	}
	var out []string
	walkEvidenceIDs(v, &out)
	return dedupNonEmpty(out)
}

func walkEvidenceIDs(v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := t[k]
			switch k {
			case "evidence_id":
				if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
					*out = append(*out, strings.TrimSpace(s))
				}
			case "evidence_ids":
				if arr, ok := val.([]any); ok {
					for _, e := range arr {
						if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
							*out = append(*out, strings.TrimSpace(s))
						}
					}
				}
			default:
				walkEvidenceIDs(val, out)
			}
		}
	case []any:
		for _, e := range t {
			walkEvidenceIDs(e, out)
		}
	}
}

func allStrings(arr []any) bool {
	if len(arr) == 0 {
		return false
	}
	for _, e := range arr {
		if _, ok := e.(string); !ok {
			return false
		}
	}
	return true
}

// ---------- 渲染 ----------

// similarCaseView 只影响下一次诊断的上下文。旧版本可能已经把
// 被拒绝的结论复制为根因和计划。只移除与原建议一致的字段，
// 保留人工补录的不同内容，且不回写存量案例。
func similarCaseView(c *Case) *Case {
	d := c.Conclusion
	if c.SourceType != SourceDiagSession || d == nil {
		return c
	}
	var record struct {
		Report string `json:"report"`
	}
	_ = json.Unmarshal([]byte(c.ExecutionRecord), &record)
	if d.Valid && d.Status == model.ConclusionStatusUnverified && d.HistoryConflict(record.Report) == "" {
		return c
	}
	view := *c
	if strings.TrimSpace(view.RootCause) == strings.TrimSpace(d.RootCause) {
		view.RootCause = ""
	}
	if strings.TrimSpace(view.Plan) == strings.TrimSpace(strings.Join(d.SuggestedActions, "\n")) {
		view.Plan = ""
	}
	view.RefreshStages()
	return &view
}

// RenderSimilarBlock 把相似历史案例渲染为诊断会话的分析上下文注入块（判据 2）。
// 只陈述案例库里的既有内容与阶段标注，不给「相似度百分比」——分数只用于排序。
func RenderSimilarBlock(cases []*Case, maxChars int) string {
	if len(cases) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【相似历史案例（案例库自动检索 %d 条，供分析参考——必须结合本次证据独立判断，不得直接套用结论）】\n",
		len(cases))
	for _, archived := range cases {
		c := similarCaseView(archived)
		partialNote := ""
		if c.Partial {
			partialNote = "，部分阶段未打通：" + strings.Join(missingStages(c), ",")
		}
		fmt.Fprintf(&b, "- [%s] %s（验证=%s，已打通阶段=%s%s）\n",
			c.ID, clip(c.Title, 80), c.Verification.Status,
			strings.Join(c.StagesCompleted, "/"), partialNote)
		fmt.Fprintf(&b, "  现象: %s\n", clip(c.Phenomenon, 240))
		if len(c.EvidenceIDs) > 0 {
			fmt.Fprintf(&b, "  证据: %s（共 %d 条）\n",
				strings.Join(c.EvidenceIDs, ","), len(c.EvidenceIDs))
		} else {
			b.WriteString("  证据: 无（该案未沉淀 evidence_id）\n")
		}
		if rc := strings.TrimSpace(c.RootCause); rc != "" {
			fmt.Fprintf(&b, "  根因: %s\n", clip(rc, 240))
		} else {
			b.WriteString("  根因: 未沉淀\n")
		}
		if p := strings.TrimSpace(c.Plan); p != "" {
			fmt.Fprintf(&b, "  计划: %s\n", clip(p, 240))
		}
		vline := "  验证: " + c.Verification.Status
		if c.Verification.Conclusion != "" {
			vline += " — " + clip(c.Verification.Conclusion, 200)
		}
		b.WriteString(vline + "\n")
		if c.RunbookRef != "" {
			fmt.Fprintf(&b, "  关联 Runbook: %s\n", c.RunbookRef)
		}
	}
	out := b.String()
	if maxChars > 0 && len([]rune(out)) > maxChars {
		runes := []rune(out)
		out = string(runes[:maxChars]) + "\n...（相似案例块截断）"
	}
	return out
}

// missingStages 整链中未打通的阶段（诚实标注用）。
func missingStages(c *Case) []string {
	done := map[string]bool{}
	for _, s := range c.StagesCompleted {
		done[s] = true
	}
	var out []string
	for _, s := range Stages {
		if !done[s] {
			out = append(out, s)
		}
	}
	return out
}

// ---------- 小工具 ----------

// clip 按 rune 截断（超长加省略号），空串原样返回。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if out, truncated := stringx.TruncRunes(s, n); truncated {
		return out + "…"
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// mustJSON 序列化（内部结构固定，失败不可能；兜底返回 "{}" 不断链）。
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
