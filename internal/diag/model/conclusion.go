package model

// conclusion.go 结构化诊断结论（ai-service #8）：
// 自由 Markdown 报告保留为叙述面，结构化结论是**权威块**——
// 现象 / 证据引用（evidence_id 强制）/ 根因（含置信度）/ 建议动作 /
// 状态（已验证 / 待验证 / 未打通阶段的诚实标注）。
//
// 强制口径（issue 判据）：
//   - 会话内存在注入证据（available 非空）时，结论必须引用 ≥1 个
//     evidence_id，且引用必须落在会话证据集内——否则 Seal 判不合格
//     （Valid=false + InvalidReason），不合格结论不得作为权威块消费；
//   - 可追溯率 = 引用了 evidence_id 的结论数 / 结论总数（diagagent
//     traceability 计数与 eval 评测均按此口径）。

import (
	"fmt"
	"strings"
)

// 结构化结论的状态取值（诚实三态）。
const (
	ConclusionStatusVerified   = "verified"   // 已验证：结论经复核确认
	ConclusionStatusUnverified = "unverified" // 待验证：有结论但未复核
	ConclusionStatusBlocked    = "blocked"    // 未打通：证据不足/链路中断，结论不完整
)

// 置信度取值（可选字段；空 = 模型未声明，不视为不合格）。
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
)

// DiagnosisConclusion 结构化诊断结论（会话结果与案例共用的权威块）。
type DiagnosisConclusion struct {
	// Phenomenon 现象（与用户问题对应，必填）。
	Phenomenon string `json:"phenomenon"`
	// EvidenceIDs 证据引用（强制）：会话内 [ev_###] 编号集，可引用多条。
	EvidenceIDs []string `json:"evidence_ids"`
	// RootCause 根因（必填；观测事实 + 推断假设需在正文中区分）。
	RootCause string `json:"root_cause"`
	// Confidence 置信度：high/medium/low（可选）。
	Confidence string `json:"confidence,omitempty"`
	// SuggestedActions 建议动作（有序）。
	SuggestedActions []string `json:"suggested_actions,omitempty"`
	// Status 状态：verified/unverified/blocked（缺省 unverified）。
	Status string `json:"status"`
	// MissingStages 未打通阶段（诚实标注，如 root_cause/verification）。
	MissingStages []string `json:"missing_stages,omitempty"`
	// Valid 结论是否通过强制校验（由 Seal 写入，模型输出不作数）。
	Valid bool `json:"valid"`
	// InvalidReason 不合格原因（Valid=false 时必填；合格时清空）。
	InvalidReason string `json:"invalid_reason,omitempty"`
	// ObservationConflict 仅由观测校验生成，原始结论留作核查。
	ObservationConflict string `json:"observation_conflict,omitempty"`
}

// IsValidConclusionStatus 判断状态是否为诚实三态之一。
func IsValidConclusionStatus(s string) bool {
	switch s {
	case ConclusionStatusVerified, ConclusionStatusUnverified, ConclusionStatusBlocked:
		return true
	}
	return false
}

// IsValidConfidence 判断置信度是否为三档之一（空串视为未声明）。
func IsValidConfidence(s string) bool {
	switch s {
	case "", ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
		return true
	}
	return false
}

// CitesEvidence 是否引用了至少 1 条 evidence_id（可追溯率分子口径）。
func (c *DiagnosisConclusion) CitesEvidence() bool {
	if c == nil {
		return false
	}
	for _, id := range c.EvidenceIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// Normalize 规整：字段去首尾空白、证据/动作/缺阶段集去空去重、状态缺省
// unverified。原地修改。
func (c *DiagnosisConclusion) Normalize() {
	if c == nil {
		return
	}
	c.Phenomenon = strings.TrimSpace(c.Phenomenon)
	c.RootCause = strings.TrimSpace(c.RootCause)
	c.Confidence = strings.ToLower(strings.TrimSpace(c.Confidence))
	c.EvidenceIDs = dedupIDs(c.EvidenceIDs)
	c.SuggestedActions = dedupStrs(c.SuggestedActions)
	c.MissingStages = dedupStrs(c.MissingStages)
	if strings.TrimSpace(c.Status) == "" {
		c.Status = ConclusionStatusUnverified
	} else {
		c.Status = strings.ToLower(strings.TrimSpace(c.Status))
	}
}

// Validate 按强制口径校验（调用前应先 Normalize）：
//
//  1. 现象、根因必填；
//  2. available（会话注入证据集）非空时：evidence_ids 必须非空，
//     且每条必须是 ev_### 形态并落在 available 内——拒绝幻觉编号；
//  3. available 为空（证据阶段关闭）时：evidence_ids 可空，但引用了
//     就必须是 ev_### 形态（不允许占位符/自由文本冒充证据）；
//  4. confidence/status 若声明必须取值合法。
func (c *DiagnosisConclusion) Validate(available []string) error {
	if c == nil {
		return fmt.Errorf("结论为空")
	}
	if c.Phenomenon == "" {
		return fmt.Errorf("phenomenon 不能为空")
	}
	if c.RootCause == "" {
		return fmt.Errorf("root_cause 不能为空：无根因不构成诊断结论")
	}
	if len(available) > 0 {
		if len(c.EvidenceIDs) == 0 {
			return fmt.Errorf("evidence_ids 不能为空：会话存在证据时结论必须引用 evidence_id")
		}
		inSet := make(map[string]bool, len(available))
		for _, id := range available {
			inSet[strings.TrimSpace(id)] = true
		}
		for _, id := range c.EvidenceIDs {
			if !strings.HasPrefix(id, "ev_") {
				return fmt.Errorf("evidence_id 需形如 ev_001: %q", id)
			}
			if !inSet[id] {
				return fmt.Errorf("引用了会话外的 evidence_id: %q（证据集内无此编号）", id)
			}
		}
	} else {
		for _, id := range c.EvidenceIDs {
			if !strings.HasPrefix(id, "ev_") {
				return fmt.Errorf("evidence_id 需形如 ev_001: %q", id)
			}
		}
	}
	if !IsValidConfidence(c.Confidence) {
		return fmt.Errorf("confidence 需为 high/medium/low: %q", c.Confidence)
	}
	if !IsValidConclusionStatus(c.Status) {
		return fmt.Errorf("status 需为 verified/unverified/blocked: %q", c.Status)
	}
	return nil
}

// Seal 规整、校验结构并写入 Valid/InvalidReason。模型会话与评测另经 SealObservation 核对实际观测。
// 返回校验错误（不合格时 err != nil，同时 Valid=false 已写入）。
func (c *DiagnosisConclusion) Seal(available []string) error {
	if c == nil {
		return fmt.Errorf("结论为空")
	}
	c.ObservationConflict = ""
	c.Normalize()
	err := c.Validate(available)
	if err != nil {
		c.Valid = false
		c.InvalidReason = err.Error()
		return err
	}
	c.Valid = true
	c.InvalidReason = ""
	return nil
}

// NewMissingConclusion 模型未输出结构化结论时的诚实占位：
// 不编造根因，直接标不合格 + 未打通 root_cause（可追溯率据此计量）。
func NewMissingConclusion(phenomenon string, evidenceIDs []string) *DiagnosisConclusion {
	return &DiagnosisConclusion{
		Phenomenon:    phenomenon,
		EvidenceIDs:   dedupIDs(evidenceIDs),
		Status:        ConclusionStatusBlocked,
		MissingStages: []string{"root_cause"},
		Valid:         false,
		InvalidReason: "模型未输出结构化 conclusion（仅有自由 Markdown 报告）",
	}
}

// dedupIDs 证据编号去空去重（保序）。
func dedupIDs(in []string) []string {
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
	if len(out) == 0 {
		return nil
	}
	return out
}

// dedupStrs 文本集去空去重（保序）。
func dedupStrs(in []string) []string {
	return dedupIDs(in)
}
