package session

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTitleFromUserText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空输入", "   ", ""},
		{"普通问题", "43集群里登记了哪些主机？", "43集群里登记了哪些主机？"},
		{"多行只取首行", "磁盘满了吗？\n/dev/vda1 100%", "磁盘满了吗？"},
		{"压平空白", "帮我   看下\t这台机器", "帮我 看下 这台机器"},
		{"去 Markdown", "**怎么**重启 nginx？", "怎么重启 nginx？"},
		{"去列表前缀", "- 查看审计事件", "查看审计事件"},
		{"去摘要前缀", "Summary: 1. Primary Request", "1. Primary Request"},
		{"超长截断", strings.Repeat("主机", 20), strings.Repeat("主机", 11) + "主…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := TitleFromUserText(c.in)
			if got != c.want {
				t.Fatalf("TitleFromUserText(%q) = %q, want %q", c.in, got, c.want)
			}
			if n := utf8.RuneCountInString(got); n > MaxTitleRunes {
				t.Fatalf("title too long: %d runes (%q)", n, got)
			}
		})
	}
}
