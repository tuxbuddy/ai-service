package executor

import "regexp"

// 敏感字段脱敏：错误信息与日志中不得泄露 token / secret / user_id 等。
// 思路对齐 ai-service/ai/utils/redaction.py；Go RE2 不支持反向引用，
// 故对 key=value 整段匹配后整体替换为 key=***REDACTED***。
const Redacted = "***REDACTED***"

var (
	// bearer 模式：Bearer xxx
	bearerRe = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	// key=value 模式：authorization / cookie / credential / jwt / token / secret / api_key / user_id 等
	kvRe = regexp.MustCompile(`(?i)\b(authorization|cookie|credential|jwt|token|secret|api[_-]?key|apikey|password|passwd|pwd|user[_-]?id|x-user-name)\s*[=:]\s*[^\s,"]+`)
	// JWT 模式
	jwtRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]*\.eyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*\b`)
	// OpenAI 风格 sk-xxx
	skRe = regexp.MustCompile(`\bsk-[A-Za-z0-9]{16,}\b`)
)

// Redact 对文本做敏感字段脱敏，供各后端构造错误信息与日志时复用。
func Redact(s string) string {
	s = bearerRe.ReplaceAllString(s, "bearer "+Redacted)
	s = kvRe.ReplaceAllStringFunc(s, func(m string) string {
		// 保留 key 与分隔符，仅替换值部分。
		if idx := indexByte(m, '='); idx >= 0 {
			return m[:idx+1] + Redacted
		}
		if idx := indexByte(m, ':'); idx >= 0 {
			return m[:idx+1] + Redacted
		}
		return Redacted
	})
	s = jwtRe.ReplaceAllString(s, Redacted)
	s = skRe.ReplaceAllString(s, Redacted)
	return s
}

// indexByte 返回 c 在 s 中首次出现的下标，未找到返回 -1。
func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}
