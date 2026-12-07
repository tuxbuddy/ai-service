package executor

import "strings"

// NormalizeHosts 去重、去空白，保持首次出现顺序。
// 供 task.Service 与各 Executor 共用，避免 task 包为去重而反向依赖 ansible 包。
func NormalizeHosts(hosts []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}
