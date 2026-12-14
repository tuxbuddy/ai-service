package model

import "time"

// IncidentCase 故障案例（incident_cases）：现象→证据→根因→计划→执行→验证
// 整链结构化沉淀（ai-service #7，闭环第 9 阶段「沉淀」）。
//
// 字段口径：
//   - EvidenceIDs JSON 数组字符串（evidence_id 集，ev_### 形态，对齐 Evidence Contract）；
//   - Verification 拆两列：status（verified/failed/unverified）+ conclusion（验证结论）；
//   - TaskIDs JSON 数组（关联诊断任务：manage 诊断任务 / diaglite 任务 id）；
//   - StagesCompleted JSON 数组：整链六阶段中实际打通的阶段
//     （phenomenon/evidence/root_cause/plan/execution/verification）——
//     失败案例如实标注未打通阶段，不伪装成完整链；
//   - Partial=true 表示未打通全链（与 StagesCompleted 互为校验面）；
//   - SourceType+SourceID 幂等键：同一诊断会话/任务自动归档是 upsert 而非重复行；
//   - RunbookRef 与 Runbook 互引（case→runbook 单向引用；runbook→case 反链见
//     incident.RenderSimilarBlock 与检索入口，反链文档化为后续计划）。
type IncidentCase struct {
	ID        string `gorm:"column:id;primaryKey;size:64"`
	ProjectID uint64 `gorm:"column:project_id;index:idx_case_project,priority:1"`
	Title     string `gorm:"column:title;size:255"`
	// Phenomenon 症状摘要（现象阶段的沉淀正文）。
	Phenomenon string `gorm:"column:phenomenon;type:text"`
	// EvidenceIDs JSON 数组字符串（["ev_001",...]）。
	EvidenceIDs string `gorm:"column:evidence_ids;type:text"`
	// RootCause 根因（沉淀阶段可为空：自动归档是草稿，人工/复盘补全）。
	RootCause string `gorm:"column:root_cause;type:text"`
	// Plan 处置计划。
	Plan string `gorm:"column:plan;type:text"`
	// ExecutionRecord 执行记录（JSON：工具调用摘要 + 报告 / 任务产物信息）。
	ExecutionRecord string `gorm:"column:execution_record;type:text"`
	// VerificationStatus verified/failed/unverified（缺省 unverified）。
	VerificationStatus string `gorm:"column:verification_status;size:16;default:unverified;index"`
	// VerificationConclusion 验证结论（verified/failed 时写明；unverified 可为空）。
	VerificationConclusion string `gorm:"column:verification_conclusion;type:text"`
	// TaskIDs JSON 数组字符串（关联诊断任务 id 集）。
	TaskIDs string `gorm:"column:task_ids;type:text"`
	// SessionID 诊断会话 id（diagagent 归档时写入；人工创建可空）。
	SessionID string `gorm:"column:session_id;size:64;index"`
	// SourceType 来源：manage_task / diag_session / diaglite_task / manual。
	SourceType string `gorm:"column:source_type;size:32;uniqueIndex:uniq_case_source,priority:1"`
	// SourceID 幂等键（来源侧 id；manual 来源取案例自身 id）。
	SourceID string `gorm:"column:source_id;size:64;uniqueIndex:uniq_case_source,priority:2"`
	// RunbookRef 关联 Runbook 引用（技能/手册标识，检索过滤用）。
	RunbookRef string `gorm:"column:runbook_ref;size:255;index"`
	// Tags JSON 数组字符串（含 skill:<name> 形态的技能互引标记）。
	Tags string `gorm:"column:tags;type:text"`
	// StagesCompleted JSON 数组字符串（已打通阶段，见包级 Stage* 常量）。
	StagesCompleted string `gorm:"column:stages_completed;type:text"`
	// Conclusion 结构化诊断结论 JSON（ai-service #8 权威块：现象/证据引用/
	// 根因/建议动作/状态 + Valid/InvalidReason）。空 = 该来源无结构化结论
	// （不编造）。AutoMigrate 增列，存量行读侧按空处理。
	Conclusion string `gorm:"column:conclusion_json;type:text"`
	// Partial 未打通全链的诚实标记（失败案例/草稿恒为 true）。
	Partial bool `gorm:"column:partial;default:false"`
	// CreatedAt 留存计龄基准：保留期清扫按 created_at 计龄（≥180 天，
	// 见 incident.MinRetentionDays）。UpdatedAt 随更新自动维护。
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime;index"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime"`
}

// TableName incident_cases。
func (IncidentCase) TableName() string { return "incident_cases" }
