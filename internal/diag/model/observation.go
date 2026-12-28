package model

import (
	"errors"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// SealObservation validates a model reply against the records actually shown
// in this session. A model can suggest a cause or report missing evidence.
// Only a separate review or verification can confirm it. Keep the original
// status for auditing and reject it as authoritative when this rule fails.
func (c *DiagnosisConclusion) SealObservation(records []*evidence.Record) error {
	if c == nil {
		return errors.New("结论为空")
	}
	reject := func(reason string) error {
		c.Valid = false
		c.InvalidReason = reason
		return errors.New(reason)
	}
	available := make([]string, 0, len(records))
	usable := make(map[string]bool, len(records))
	for _, r := range records {
		if r == nil || strings.TrimSpace(r.EvidenceID) == "" {
			return reject("观测缺少 evidence_id")
		}
		id := strings.TrimSpace(r.EvidenceID)
		if _, seen := usable[id]; seen {
			return reject("观测的 evidence_id 重复")
		}
		available = append(available, id)
		usable[id] = r.Quality == evidence.QualityValid && r.Validate() == nil
	}
	if err := c.Seal(available); err != nil {
		return err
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
