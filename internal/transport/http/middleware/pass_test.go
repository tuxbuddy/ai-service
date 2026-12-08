package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
)

func passCtx(headers map[string]string) *app.RequestContext {
	c := app.NewContext(16)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	return c
}

func signPass(secret, user, userID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(user + ":" + userID))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestPassIdentityValidSignature(t *testing.T) {
	ident := passIdentity(passCtx(map[string]string{
		"User":                 "Alice",
		"UserID":               "alice",
		"X-Identity-Signature": signPass("pass-secret", "Alice", "alice"),
	}), "pass-secret")
	if ident == nil {
		t.Fatal("valid pass signature should be accepted")
	}
	if ident.UserID != "alice" || ident.FullName != "Alice" {
		t.Fatalf("identity mismatch: %+v", ident)
	}
}

func TestPassIdentityRejectsBadSignature(t *testing.T) {
	ident := passIdentity(passCtx(map[string]string{
		"User":                 "Alice",
		"UserID":               "alice",
		"X-Identity-Signature": "deadbeef",
	}), "pass-secret")
	if ident != nil {
		t.Fatal("bad signature should be rejected")
	}
}

func TestPassIdentityFailClosedOnEmptySecret(t *testing.T) {
	ident := passIdentity(passCtx(map[string]string{
		"User":                 "Alice",
		"UserID":               "alice",
		"X-Identity-Signature": signPass("", "Alice", "alice"),
	}), "")
	if ident != nil {
		t.Fatal("empty secret must fail-closed")
	}
}

func TestPassIdentityRejectsMissingHeaders(t *testing.T) {
	if ident := passIdentity(passCtx(nil), "s"); ident != nil {
		t.Fatal("missing headers should be rejected")
	}
}

func TestPassEnabled(t *testing.T) {
	if !PassEnabled([]string{"jwt", "pass"}) {
		t.Fatal("pass should be enabled")
	}
	if PassEnabled([]string{"jwt"}) {
		t.Fatal("pass should be disabled")
	}
}
