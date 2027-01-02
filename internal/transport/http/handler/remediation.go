package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/tuxbuddy/ai-service/internal/app/incident"
	authmw "github.com/tuxbuddy/ai-service/internal/transport/http/middleware"
)

var remediationID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:._-]{0,127}$`)

type remediationOutcome struct {
	ProjectID    uint64   `json:"project_id"`
	PlanID       uint64   `json:"plan_id"`
	RunID        uint64   `json:"run_id"`
	DiagnosisID  uint64   `json:"diagnosis_task_id,omitempty"`
	EvidenceIDs  []string `json:"evidence_ids"`
	Targets      int      `json:"targets"`
	Verified     int      `json:"verified"`
	Noncompliant int      `json:"noncompliant"`
	Unknown      int      `json:"unknown"`
	Status       string   `json:"status"`
}

func (out remediationOutcome) validate() bool {
	if out.ProjectID == 0 || out.PlanID == 0 || out.RunID == 0 || out.Targets <= 0 || out.Targets > 500 || out.Verified < 0 || out.Verified > out.Targets || out.Unknown < 0 || out.Noncompliant < 0 || out.Noncompliant > out.Targets || out.Unknown > out.Targets || out.Unknown+out.Noncompliant > out.Targets || len(out.EvidenceIDs) == 0 || len(out.EvidenceIDs) > 1100 {
		return false
	}
	switch out.Status {
	case "succeeded", "failed", "partial":
	default:
		return false
	}
	for _, id := range out.EvidenceIDs {
		if !remediationID.MatchString(id) {
			return false
		}
	}
	return true
}
func archiveRemediation(d *IncidentDeps) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if !authmw.RemediationAuthorized(c) {
			respError(ctx, c, http.StatusForbidden, "FORBIDDEN", "dedicated case ingestion credential required")
			return
		}
		if d.Cases == nil {
			respError(ctx, c, http.StatusServiceUnavailable, "CASE_DISABLED", "incident store unavailable")
			return
		}
		var out remediationOutcome
		if len(c.Request.Body()) > 192<<10 || json.Unmarshal(c.Request.Body(), &out) != nil || !out.validate() {
			respError(ctx, c, http.StatusBadRequest, "BAD_REQUEST", "invalid remediation outcome")
			return
		}
		verdict := incident.VerifyUnverified
		if out.Status == "succeeded" && out.Verified == out.Targets && out.Unknown == 0 && out.Noncompliant == 0 {
			verdict = incident.VerifyVerified
		} else if out.Status == "failed" || out.Status == "partial" || out.Noncompliant > 0 {
			verdict = incident.VerifyFailed
		}
		raw, _ := json.Marshal(out)
		row := &incident.Case{
			ProjectID: out.ProjectID, SourceType: incident.SourceRemediation, SourceID: fmt.Sprintf("%d:%d", out.ProjectID, out.PlanID),
			Title: fmt.Sprintf("补丁处置 #%d 复评", out.PlanID), Phenomenon: fmt.Sprintf("%d 台主机存在待修复软件包", out.Targets),
			Plan: fmt.Sprintf("补丁计划 #%d", out.PlanID), EvidenceIDs: out.EvidenceIDs, ExecutionRecord: string(raw), Tags: []string{"remediation", "patch"},
			Verification: incident.Verification{Status: verdict, Conclusion: fmt.Sprintf("复评 #%d，%d/%d 台版本已核验，%d 台未达标，%d 台证据不足。此结论仅覆盖软件包版本和基线，业务指标需单独复核。", out.RunID, out.Verified, out.Targets, out.Noncompliant, out.Unknown)},
		}
		if out.DiagnosisID > 0 {
			row.TaskIDs = []string{strconv.FormatUint(out.DiagnosisID, 10)}
		}
		saved, err := d.Cases.UpsertBySource(ctx, row)
		if err != nil {
			respError(ctx, c, http.StatusInternalServerError, "SAVE_FAILED", "case archive unavailable")
			return
		}
		respOK(c, map[string]string{"case_id": saved.ID})
	}
}

func canReadRemediation(ctx context.Context, c *app.RequestContext, d *IncidentDeps, project *uint64) bool {
	if project == nil || *project == 0 || d.Manager == nil {
		return false
	}
	identity := authmw.IdentityOf(c)
	return identity != nil && d.Manager.CanReadProject(ctx, *project, identity.RawToken)
}
