package session

import (
	"strings"
)

// MaxTitleRunes 列表标题最大字符数（含省略号）。
//
// 标题只服务"人找得到这段对话"，所以按字符截断、不追求完整；
// 与 Summary（9 段上下文压缩、给模型看）严格区分——把摘要塞进侧栏
// 就是 2026-12 那版"整列 Summary: 1. **Primary Request..." 的来历。
const MaxTitleRunes = 24

// TitleFromUserText 从用户首问生成短标题：取首个非空行、压平空白、
// 去掉 Markdown 噪音，超长按字符截断并加省略号。
//
// 纯函数、幂等：同一输入永远得到同一标题，回填与在线写入可以用同一套口径。
func TitleFromUserText(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	// 首问里常带"问题 + 粘贴的日志/配置"，标题只取第一行有效内容。
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			s = t
			break
		}
	}
	// Fields/Join 同时压掉 tab、全角空格与连续空白。
	s = strings.Join(strings.Fields(s), " ")
	s = stripTitleNoise(s)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= MaxTitleRunes {
		return s
	}
	// 截断后去掉悬空的标点，再补省略号，保证总长仍 ≤ MaxTitleRunes。
	head := strings.TrimRight(string(runes[:MaxTitleRunes-1]), " ,，.。;；:：、")
	if head == "" {
		return string(runes[:MaxTitleRunes-1]) + "…"
	}
	return head + "…"
}

// stripTitleNoise 去掉标题里读起来不像"人话"的 Markdown 标记与机器人前缀。
func stripTitleNoise(s string) string {
	s = strings.TrimLeft(s, "#>*-+ \t")
	for _, p := range []string{"Summary:", "Summary：", "摘要:", "摘要："} {
		s = strings.TrimPrefix(strings.TrimSpace(s), p)
	}
	s = strings.NewReplacer("**", "", "__", "", "`", "", "##", "").Replace(s)
	return strings.TrimSpace(s)
}
