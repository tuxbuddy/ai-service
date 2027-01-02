// Package middleware HTTP 中间件：JWT 鉴权（旧系统控制面 claims 兼容）+ 路径白名单。
package middleware

import (
	"context"
	"crypto/rsa"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/golang-jwt/jwt/v5"

	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/pkg/errors"
	"github.com/tuxbuddy/ai-service/internal/pkg/resp"
)

// Identity 通过鉴权的用户身份。
type Identity struct {
	// UserID 旧系统控制面 login_name / id claim，或标准 sub。
	UserID string
	// FullName full_name / name claim。
	FullName string
	// UserType user_type claim（原样保留）。
	UserType string
	// RawToken 原始 JWT（转发上游时按 conf.Auth.JWTHeadKey 透传）。
	RawToken string
}

const identityKey = "ai_identity"

// IdentityOf 从请求上下文取身份；未鉴权返回 nil。
func IdentityOf(c *app.RequestContext) *Identity {
	if v, ok := c.Get(identityKey); ok {
		if ident, ok := v.(*Identity); ok {
			return ident
		}
	}
	return nil
}

// SetIdentity 写入已鉴权身份。RequireAuth / pass 与测试注入共用同一入口，
// 测试侧不必硬编码 identityKey 字符串（避免键名漂移导致归属校验静默失效）。
func SetIdentity(c *app.RequestContext, ident *Identity) {
	c.Set(identityKey, ident)
}

// Authenticator JWT 校验器。
type Authenticator struct {
	secret   []byte
	pubKey   *rsa.PublicKey
	audience string
	issuer   string
	leeway   time.Duration
	passSet  map[string]struct{}
}

// NewAuthenticator 构造；algorithm HS256（secret）或 RS256（secret 为 PEM 公钥）。
func NewAuthenticator(cfg conf.AuthConfig) (*Authenticator, error) {
	a := &Authenticator{
		audience: cfg.Audience,
		issuer:   cfg.Issuer,
		leeway:   time.Duration(cfg.LeewaySeconds) * time.Second,
		passSet:  map[string]struct{}{},
	}
	for _, p := range cfg.PassPaths {
		a.passSet[p] = struct{}{}
	}
	switch strings.ToUpper(cfg.JWTAlgorithm) {
	case "RS256":
		key, err := jwt.ParseRSAPublicKeyFromPEM([]byte(cfg.JWTSecret))
		if err != nil {
			return nil, fmt.Errorf("AUTH_JWT_SECRET is not a valid RSA public key for RS256: %w", err)
		}
		a.pubKey = key
	default:
		a.secret = []byte(cfg.JWTSecret)
	}
	return a, nil
}

// IsPassPath 精确匹配免鉴权路径。
func (a *Authenticator) IsPassPath(path string) bool {
	_, ok := a.passSet[path]
	return ok
}

// Verify 校验并解析 JWT；失败返回 BizError（401）。
func (a *Authenticator) Verify(tokenString string) (*Identity, error) {
	if tokenString == "" {
		return nil, errors.Unauthorized("missing token")
	}
	// jwt/v5：过期 / 生效时间 / aud / iss 校验都在 parser 完成（leeway 一并传入）。
	opts := []jwt.ParserOption{jwt.WithValidMethods([]string{"HS256", "RS256"}), jwt.WithLeeway(a.leeway)}
	if a.audience != "" {
		opts = append(opts, jwt.WithAudience(a.audience))
	}
	if a.issuer != "" {
		opts = append(opts, jwt.WithIssuer(a.issuer))
	}
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(opts...)
	keyFn := func(t *jwt.Token) (any, error) {
		if a.pubKey != nil {
			return a.pubKey, nil
		}
		return a.secret, nil
	}
	if _, err := parser.ParseWithClaims(tokenString, claims, keyFn); err != nil {
		return nil, errors.Wrap(errors.CodeUnauthorized, "invalid token", err)
	}
	return identityFromClaims(claims, tokenString), nil
}

// identityFromClaims 兼容 旧系统控制面 形态（login_name/full_name/user_type/id）
// 与标准形态（sub/name）。
func identityFromClaims(claims jwt.MapClaims, rawToken string) *Identity {
	ident := &Identity{RawToken: rawToken}
	if v, ok := claims["login_name"].(string); ok && v != "" {
		ident.UserID = v
	}
	if ident.UserID == "" {
		// id claim 可能是数字或字符串。
		switch v := claims["id"].(type) {
		case string:
			ident.UserID = v
		case float64:
			ident.UserID = fmt.Sprintf("%v", int64(v))
		}
	}
	if ident.UserID == "" {
		if v, ok := claims["sub"].(string); ok {
			ident.UserID = v
		}
	}
	if v, ok := claims["full_name"].(string); ok && v != "" {
		ident.FullName = v
	} else if v, ok := claims["name"].(string); ok {
		ident.FullName = v
	}
	if v, ok := claims["user_type"].(string); ok {
		ident.UserType = v
	}
	if ident.UserID == "" {
		// 全空 claims 的 token 也放行，但身份为空串（下游按匿名处理）。
		ident.UserID = ""
	}
	return ident
}

// extractToken 提取顺序（对齐上游 JWTFilter）：配置头 → Authorization → query token。
// Bearer/Token 前缀剥离。
func extractToken(c *app.RequestContext) string {
	if header := conf.GlobalConfig.Auth.JWTHeadKey; header != "" &&
		!strings.EqualFold(header, "Authorization") {
		if v := string(c.GetHeader(header)); v != "" {
			return stripBearer(v)
		}
	}
	if v := string(c.GetHeader("Authorization")); v != "" {
		return stripBearer(v)
	}
	return stripBearer(string(c.QueryArgs().Peek("token")))
}

func stripBearer(v string) string {
	v = strings.TrimSpace(v)
	for _, prefix := range []string{"Bearer ", "bearer ", "Token "} {
		if strings.HasPrefix(v, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(v, prefix))
		}
	}
	return v
}

// RequireAuth 鉴权中间件：白名单路径放行；AUTH_METHODS 启用 pass 时先尝试
// 信任网关 HMAC 头，否则要求有效 JWT。extraPass 供调用方注入额外放行判定，可为 nil。
func RequireAuth(a *Authenticator, passSecret string, passOn bool, extraPass func(ctx context.Context, method, path string) bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		if RemediationAuthorized(c) || a.IsPassPath(path) || (extraPass != nil && extraPass(ctx, string(c.Method()), path)) {
			c.Next(ctx)
			return
		}
		if passOn {
			if ident := passIdentity(c, passSecret); ident != nil {
				SetIdentity(c, ident)
				c.Next(ctx)
				return
			}
		}
		ident, err := a.Verify(extractToken(c))
		if err != nil {
			resp.Fail(ctx, c, err)
			c.Abort()
			return
		}
		SetIdentity(c, ident)
		c.Next(ctx)
	}
}
