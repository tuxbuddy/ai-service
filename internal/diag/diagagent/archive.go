// archive.go 诊断会话结束自动归档（ai-service #7，归档判据）：
// 会话成功与失败都归档为案例草稿——现象来自 prompt、证据来自 EvidencePhase
// 的 evidence_id 集、执行记录含工具调用留痕与报告、verification 初值
// unverified（失败会话 = failed 并只记打通阶段，不静默丢弃失败案例）。
//
// 归档按 (source_type=diag_session, source_id=会话 id) 幂等 upsert：
// 案例库未配置 / 开关关闭 / 归档失败都只留痕，绝不影响会话本身。
package diagagent

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

// archiveTimeout 单次归档落库的预算（sqlite 本地写，5s 兜底防呆滞）。
const archiveTimeout = 5 * time.Second

// archiveRun 会话结束归档入口（RunSession / RunSessionByID 收尾统一调用）。
func (r *Root) archiveRun(sessionID, ip, question string, out *RunOutcome) {
	if r == nil || r.caseStore == nil || !r.autoArchiveEnabled() || out == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		log.Printf("WARN: 会话缺少稳定 id，跳过案例归档（下次带 id 的会话可正常归档）")
		return
	}
	failed := out.Err != nil || out.LLMFallback
	status := "success"
	errMsg := ""
	if failed {
		status = "failed"
		switch {
		case out.Err != nil:
			errMsg = out.Err.Error()
		case out.LLMFallback:
			errMsg = "LLM 不可用，诊断未完成（已返回降级提示）"
		}
	}
	view := incident.DiagSessionView{
		ID:          sessionID,
		IP:          ip,
		Q:           question,
		Status:      status,
		Report:      out.Report,
		Error:       errMsg,
		EvidenceIDs: out.EvidenceIDs,
		TaskIDs:     out.TaskIDs,
		ToolCalls:   out.ToolCalls,
		// 结构化结论（#8 权威块）：合格才允许其根因/建议动作进入案例字段，
		// 不合格结论仅随案留痕（InvalidReason 可见），不冒充已沉淀根因。
		Conclusion: out.Conclusion,
	}
	// tags 带来源标记，便于检索面按来源过滤（skill/runbook 互引由人工补全）。
	c, err := incident.NewFromDiagSession(view, incident.ExportInput{
		Tags: []string{"diagagent"},
	})
	if err != nil {
		log.Printf("WARN: 会话案例构建失败（跳过归档，会话不受影响）: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), archiveTimeout)
	defer cancel()
	if _, err := r.caseStore.UpsertBySource(ctx, c); err != nil {
		log.Printf("WARN: 会话案例归档失败（会话本身不受影响）: %v", err)
	}
}
