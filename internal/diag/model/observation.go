package model

import (
	"errors"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// FinalizeModelReply applies the same check to the operator session and
// the evaluator. An absent structured reply must never inherit evidence
// IDs, or treat the operator's question as a claim made by the model.
func FinalizeModelReply(c *DiagnosisConclusion, records []*evidence.Record, question, report string) *DiagnosisConclusion {
	if c == nil {
		c = NewMissingConclusion(question, nil)
		if kind, reason := (observations{}).conflict(report); kind != "" {
			c.rejectConflict(kind, reason)
		}
	} else {
		_ = c.SealObservationWithReport(records, report)
	}
	return c
}

// SealObservation validates a model reply against the records actually shown
// in this session. A model can suggest a cause or report missing evidence.
// Only a separate review or verification can confirm it. Keep the original
// status for auditing and reject it as authoritative when this rule fails.
func (c *DiagnosisConclusion) SealObservation(records []*evidence.Record) error {
	return c.SealObservationWithReport(records, "")
}

// SealObservationWithReport also checks the narrative returned to the operator.
func (c *DiagnosisConclusion) SealObservationWithReport(records []*evidence.Record, report string) error {
	if c == nil {
		return errors.New("结论为空")
	}
	c.ObservationConflict = ""
	reject := func(reason string) error {
		c.Valid = false
		c.InvalidReason = reason
		return errors.New(reason)
	}
	badSnapshot := func(reason string) error {
		if kind, why := c.findConflict(observations{}, report); kind != "" {
			return c.rejectConflict(kind, why)
		}
		return reject(reason)
	}
	available := make([]string, 0, len(records))
	usable := make(map[string]bool, len(records))
	for _, r := range records {
		if r == nil || strings.TrimSpace(r.EvidenceID) == "" {
			return badSnapshot("观测缺少 evidence_id")
		}
		id := strings.TrimSpace(r.EvidenceID)
		if _, seen := usable[id]; seen {
			return badSnapshot("观测的 evidence_id 重复")
		}
		available = append(available, id)
		usable[id] = r.Quality == evidence.QualityValid && r.Validate() == nil
	}
	schemaErr := c.Seal(available)
	// A second error such as a missing citation cannot make contradictory
	// prose safe to display. Use only valid and explicitly cited records.
	obs := citedObservations(records, c.EvidenceIDs, usable)
	if kind, why := c.findConflict(obs, report); kind != "" {
		return c.rejectConflict(kind, why)
	}
	if schemaErr != nil {
		return schemaErr
	}
	if c.Status == ConclusionStatusVerified {
		return reject("尚无独立复核结果，模型不能标记 verified")
	}
	if len(available) == 0 && len(c.EvidenceIDs) > 0 {
		return reject("当前会话未提供可引用的 evidence_id")
	}
	if c.Status == ConclusionStatusBlocked {
		return nil
	}
	for _, id := range c.EvidenceIDs {
		if usable[id] {
			return nil
		}
	}
	return reject("诊断归因至少需要引用一条有效观测，缺少证据时应标记 blocked")
}

// HistoryConflict checks a historical reply without inventing record values
// or timestamps. The original verdict and the stored answer stay unchanged.
func (c *DiagnosisConclusion) HistoryConflict(report string) string {
	if c != nil && c.ObservationConflict != "" {
		return c.ObservationConflict
	}
	kind, _ := c.findConflict(observations{}, report)
	return kind
}

func (c *DiagnosisConclusion) findConflict(obs observations, report string) (string, string) {
	if c != nil {
		for _, claim := range []string{c.RootCause, c.Phenomenon} {
			if kind, why := obs.conflict(claim); kind != "" {
				return kind, why
			}
		}
		for _, claim := range c.SuggestedActions {
			if kind, why := obs.conflict(claim); kind != "" {
				return kind, why
			}
		}
	}
	return obs.conflict(report)
}

func (c *DiagnosisConclusion) rejectConflict(kind, why string) error {
	c.ObservationConflict = kind
	c.Valid = false
	c.InvalidReason = "观测冲突，" + why
	return errors.New(c.InvalidReason)
}
