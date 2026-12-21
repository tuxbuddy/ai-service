package executor

import (
	"regexp"

	"github.com/oagentkit/guardx/logredact"
)

// 敏感字段脱敏：错误信息与日志中不得泄露 token / secret / user_id 等。
// 凭据类形态（Bearer / JWT / sk- / key=value 等）委托 guardx/logredact
// 内置规则表（单源，覆盖连接串、URL userinfo、常见凭据键），这里只补
// 本服务错误消息里额外出现的非凭据类标识键。
const Redacted = "***REDACTED***"

var redact = logredact.NewRedactor([]logredact.Rule{
	{
		Name: "user-identity",
		Re:   regexp.MustCompile(`(?i)\b(user[_-]?id|x-user-name)\s*[=:]\s*[^\s,"]+`),
		Repl: "$1=" + Redacted,
	},
})

// Redact 对文本做敏感字段脱敏，供各后端构造错误信息与日志时复用。
func Redact(s string) string {
	return redact(s)
}
