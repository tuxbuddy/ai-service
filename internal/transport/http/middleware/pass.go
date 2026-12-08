package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

// pass 网关信任头（对齐上游 PassFilter）：
//
//	User / UserID 头携带身份，X-Identity-Signature = HMAC-SHA256("{User}:{UserID}", secret) hex。
const (
	passHeaderUser      = "User"
	passHeaderUserID    = "UserID"
	passHeaderSignature = "X-Identity-Signature"
)

// passIdentity 从信任网关头解析身份并校验 HMAC 签名；失败返回 nil。
// 密钥为空时 fail-closed（拒绝 pass 方式）。
func passIdentity(c *app.RequestContext, secret string) *Identity {
	user := string(c.GetHeader(passHeaderUser))
	userID := string(c.GetHeader(passHeaderUserID))
	sig := string(c.GetHeader(passHeaderSignature))
	if user == "" || userID == "" || sig == "" || secret == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(user + ":" + userID))
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return nil
	}
	return &Identity{UserID: userID, FullName: user, UserType: "pass"}
}

// PassEnabled 判定 AUTH_METHODS 是否启用 pass（导出供 bootstrap 判定）。
func PassEnabled(methods []string) bool {
	return passEnabled(methods)
}

func passEnabled(methods []string) bool {
	for _, m := range methods {
		if strings.EqualFold(strings.TrimSpace(m), "pass") {
			return true
		}
	}
	return false
}
