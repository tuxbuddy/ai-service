package tools

import (
	"context"
	"encoding/json"
	"regexp"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// OperatorReadings travel in tool metadata. They are deliberately absent from
// registry results, model messages, summaries and the contents of spill files.
type OperatorReadings struct {
	SessionID string                   `json:"session_id"`
	Review    *evidence.CitationReview `json:"review"`
}

type captureKey struct{}
type citationCapture struct{ observations *OperatorReadings }

var sessionRef = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)

func citationTool(name string) bool {
	switch RewriteLegacyNames(name) {
	case "manage_diagnose_machine", "manage_get_diagnosis_session":
		return true
	}
	return false
}

// ExecuteForChat creates a separate receiver per invocation, including on
// concurrent turns. The guarded registry is still the only execution path.
func (r *Registry) ExecuteForChat(ctx context.Context, name string, args json.RawMessage, tctx *ToolContext) (string, *OperatorReadings, error) {
	var capture citationCapture
	if citationTool(name) {
		ctx = context.WithValue(ctx, captureKey{}, &capture)
	}
	result, err := r.Execute(ctx, name, args, tctx)
	if err != nil {
		return result, nil, err
	}
	op := capture.observations
	if op == nil || tctx == nil || !NewReadingAccess(ctx, tctx.RawJWT, tctx.ProjectID)(op.Review.CitationSource) {
		return result, nil, nil
	}
	return result, op, nil
}

func captureReview(ctx context.Context, id string, raw map[string]any) {
	dst, _ := ctx.Value(captureKey{}).(*citationCapture)
	if dst == nil {
		return
	}
	dst.observations = nil
	if !sessionRef.MatchString(id) || raw["id"] != id || raw["status"] != "success" || raw["citation_review"] == nil {
		return
	}
	var src struct {
		EvidenceIDs []string                 `json:"evidence_ids"`
		Review      *evidence.CitationReview `json:"citation_review"`
		Conclusion  struct {
			IDs []string `json:"evidence_ids"`
		} `json:"conclusion"`
	}
	// Project into named fields at the HTTP boundary, rejecting extra IDs
	// and keeping unrecognized properties out of operator metadata.
	blob, err := json.Marshal(map[string]any{"evidence_ids": raw["evidence_ids"], "citation_review": raw["citation_review"], "conclusion": raw["conclusion"]})
	if err != nil || json.Unmarshal(blob, &src) != nil || !src.Review.Matches(src.EvidenceIDs) ||
		!src.Review.Known() || !src.Review.Matches(src.Conclusion.IDs) || src.Review.Total != len(src.Conclusion.IDs) {
		return
	}
	dst.observations = &OperatorReadings{SessionID: id, Review: src.Review}
}

// Display enriches the operator's copy of a successful tool response. A
// missing or incompatible extra must never change historical review state.
func (op *OperatorReadings) Display(name, content string) string {
	if op == nil || !citationTool(name) || !sessionRef.MatchString(op.SessionID) {
		return content
	}
	var row struct {
		ID     string   `json:"id"`
		Status string   `json:"status"`
		State  string   `json:"diagnosis_review"`
		IDs    []string `json:"evidence_ids"`
	}
	if json.Unmarshal([]byte(content), &row) != nil || row.ID != op.SessionID || row.Status != "success" || !op.Review.Matches(row.IDs) || !op.Review.Known() {
		return content
	}
	switch row.State {
	case "blocked", "unverified", "conflict", "invalid":
	default:
		return content
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &body); err != nil {
		return content
	}
	public := *op.Review
	public.CitationSource = evidence.CitationSource{}
	b, err := json.Marshal(public)
	if err != nil {
		return content
	}
	body["citation_review"] = b
	result, err := json.Marshal(body)
	if err != nil {
		return content
	}
	return string(result)
}
