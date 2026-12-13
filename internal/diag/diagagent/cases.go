// cases.go 故障案例上下文（ai-service #7，判据 2）：
// 会话开始时按「目标 IP + 用户问题」检索案例库相似历史案例，渲染为分析
// 上下文注入 prompt（与 #5 证据块并列）——新告警可检索到相似历史案例并
// 作为分析上下文。检索失败只降级为不注入，不拖垮诊断会话。
package diagagent

import (
	"context"
	"log"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
)

// CasesConfig 故障案例配置（yaml cases 段 + env 覆盖）。
type CasesConfig struct {
	// DBPath 案例库 sqlite 路径（指向与 ai-service 主库同一文件时，
	// 两侧读写同一份案例；WAL 跨进程并发）。空 = 案例能力关闭。
	// env DIAG_CASE_DB_PATH 覆盖。
	DBPath string `yaml:"db_path"`
	// AutoArchive 会话结束自动归档草稿；缺省 true（env DIAG_CASE_AUTO_ARCHIVE 覆盖）。
	AutoArchive *bool `yaml:"auto_archive"`
	// TopK 会话开始注入的相似案例条数；缺省 3，显式 0 = 关闭注入。
	TopK *int `yaml:"top_k"`
	// MaxChars 注入块字符上限；缺省 3000（Load 时夹紧）。
	MaxChars int `yaml:"max_chars"`
}

// autoArchiveEnabled 自动归档开关（缺省开；配置/env 显式 false 才关）。
func (r *Root) autoArchiveEnabled() bool {
	return r == nil || r.Cases.AutoArchive == nil || *r.Cases.AutoArchive
}

// similarCasesBlock 检索相似历史案例并渲染注入块。
// 无案例库 / 关闭注入 / 检索失败 / 无命中 → 返回空串（调用方不注入）。
func (r *Root) similarCasesBlock(ctx context.Context, ip, question string) string {
	if r == nil || r.caseStore == nil {
		return ""
	}
	topK := 3
	if r.Cases.TopK != nil {
		topK = *r.Cases.TopK
	}
	if topK <= 0 {
		return ""
	}
	q := strings.TrimSpace(strings.Join([]string{ip, question}, " "))
	cases, err := r.caseStore.Search(ctx, incident.SearchInput{Q: q, Limit: topK})
	if err != nil {
		log.Printf("WARN: 相似案例检索失败（本次不注入，不阻塞会话）: %v", err)
		return ""
	}
	// MaxChars<=0 由 RenderSimilarBlock 视为不截断（测试直构 Root 的兜底）。
	return incident.RenderSimilarBlock(cases, r.Cases.MaxChars)
}
