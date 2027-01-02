package middleware

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

const RemediationPath = "/api/v1/incident-cases/remediation"

// The dedicated ingest secret is never an interactive or general API token.
// Restrict it to a single method and path even if user JWT auth is disabled.
func RemediationAuthorized(c *app.RequestContext) bool {
	if string(c.Method()) != http.MethodPost || string(c.Path()) != RemediationPath {
		return false
	}
	configured := strings.TrimSpace(os.Getenv("REMEDIATION_CASE_TOKEN"))
	if len(configured) < 32 {
		return false
	}
	return subtle.ConstantTimeCompare(c.Request.Header.Peek("Authorization"), []byte("Bearer "+configured)) == 1
}
