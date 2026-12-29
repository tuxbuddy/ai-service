package tools

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
	"github.com/tuxbuddy/ai-service/internal/pkg/netguard"
)

const (
	// EnvDiagReadingsBaseURL enables a membership check for citation review
	// without enabling the separate on-demand probe tool group.
	EnvDiagReadingsBaseURL = "DIAG_READINGS_BASE_URL"
	readingCheckBudget     = 2 * time.Second
	maxReadingChecks       = 16
)

var readingClient = func() *http.Client {
	client := netguard.GuardedHTTPClient(readingCheckBudget)
	// The operator's credentials are valid only at the configured service.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}()

// ReadingAccess belongs to one HTTP response. Reuse it only in the serial
// message loop for that response. No decisions survive a return visit.
type ReadingAccess func(evidence.CitationSource) bool

// NewReadingAccess asks Manage to check current project membership AND
// instance ownership. A successful empty list also confirms authorization.
// Never substitute a diagnostic service token, even on a background turn.
func NewReadingAccess(ctx context.Context, jwt, project string) ReadingAccess {
	pid, err := strconv.ParseUint(strings.TrimSpace(project), 10, 64)
	jwt = strings.TrimSpace(jwt)
	base := strings.TrimSpace(os.Getenv(EnvDiagReadingsBaseURL))
	if base == "" {
		base = strings.TrimSpace(os.Getenv(EnvDiagEvidenceBaseURL))
	}
	if err != nil || pid == 0 || jwt == "" || base == "" {
		return func(evidence.CitationSource) bool { return false }
	}
	client := evidence.NewClient(base, jwt, readingClient)
	deadline := time.Now().Add(readingCheckBudget)
	checked := make(map[uint64]bool)
	return func(src evidence.CitationSource) bool {
		if !src.Known() || src.ProjectID != pid || ctx.Err() != nil {
			return false
		}
		if allowed, ok := checked[src.AgentID]; ok {
			return allowed
		}
		now := time.Now()
		if len(checked) >= maxReadingChecks || !now.Before(deadline) {
			return false
		}
		req, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		_, err := client.FetchKernelEvents(req, evidence.Scope{AgentID: src.AgentID, ProjectID: pid, Limit: 1}, now.Add(-time.Minute), now)
		allowed := err == nil && req.Err() == nil
		checked[src.AgentID] = allowed
		return allowed
	}
}
