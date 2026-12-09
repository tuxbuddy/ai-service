// Package netguard 出站 HTTP SSRF 防护门面：GuardedHTTPClient / CheckOutboundURL
// 的单一入口，供 MCP HTTP/SSE 传输与 LLM/manager/msg_etl/diag 出站客户端共用。
//
// 判定单源是 oagentkit/guardx/netguard（tier0 零依赖，本仓不再自研判定）：
//   - CheckURLWith 写面早失败；
//   - DialFunc 拨号层闭合（同名解析 + 建连后核对 RemoteAddr，防 DNS rebinding）。
//
// 本仓口径：默认 Allow{Loopback: true}（本地部署的 MCP/LLM/管控面常驻回环与
// 同机内网），allowPrivate 可经 SetAllowPrivate 显式放开；面向不可信输入的
// 出口应在调用点用零值档。
package netguard

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	gnetguard "github.com/oagentkit/guardx/netguard"
)

// 本服务出站面 = 可信目标（管控面/LLM 网关/本地 MCP/诊断端点，文档语义即
// guardx "自服务探测与内网管控面" 档），故门面默认回环+私网放行；
// 面向不可信输入的调用点请显式 SetAllow(false,false,nil) 收紧。
// 环境变量 NETGUARD_ALLOW_LOOPBACK / NETGUARD_ALLOW_PRIVATE 可覆盖（"0" 关闭）。
var (
	mu         sync.RWMutex
	allowPriv  = envFlag("NETGUARD_ALLOW_PRIVATE", true)
	allowLoop  = envFlag("NETGUARD_ALLOW_LOOPBACK", true)
	allowHosts []string
)

func envFlag(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		return v != "0" && !strings.EqualFold(v, "false")
	}
	return def
}

// SetAllow 安装进程级放行面（bootstrap 启动时调用一次）。
func SetAllow(loopback, private bool, extraHosts []string) {
	mu.Lock()
	defer mu.Unlock()
	allowLoop, allowPriv, allowHosts = loopback, private, normalizeHosts(extraHosts)
}

// SetAllowHosts 只更新放行主机名单（loopback/private 口径不变）。
//
// 名单里的主机在**拨号层**同样放行：K8s 服务 DNS 名恒为 *.svc.cluster.local，
// 命中 guardx 默认拦截后缀 .local，不放行则集群内集成（管控面 / 诊断端点 /
// 消息旁路）全部不可用——出站请求在拨号前就被名字层拒掉。
//
// 名单只能来自运维配置（集成基址），不得含任何用户输入面：放行等于跳过
// 名字层与端点核对，故须与"用户可影响的 URL"严格分开（MCP 的 postURL 等
// 仍走完整守卫）。
func SetAllowHosts(hosts []string) {
	mu.Lock()
	defer mu.Unlock()
	allowHosts = normalizeHosts(hosts)
}

// AllowHostsFromURLs 从若干基址 URL 提取主机名（去端口）用于登记放行名单。
func AllowHostsFromURLs(rawURLs ...string) []string {
	hosts := make([]string, 0, len(rawURLs))
	for _, raw := range rawURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		if h := u.Hostname(); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func currentAllow() (gnetguard.Allow, []string) {
	mu.RLock()
	defer mu.RUnlock()
	return gnetguard.Allow{Loopback: allowLoop, Private: allowPriv}, allowHosts
}

// CheckOutboundURL 出站 URL 预检（写面早失败）。
func CheckOutboundURL(rawURL string) error {
	allow, hosts := currentAllow()
	if err := gnetguard.CheckURLWith(rawURL, allow); err == nil {
		return nil
	} else if urlHostAllowed(rawURL, hosts) {
		return nil
	} else {
		return err
	}
}

// GuardedHTTPClient 构造拨号层闭合（防 DNS rebinding）的 HTTP 客户端。
// 放行名单内的主机走裸拨号，其余主机仍走 netguard 拨号守卫（名字层 + 解析
// 预检 + 端点核对三层）。
func GuardedHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			allow, hosts := currentAllow()
			if host, _, err := net.SplitHostPort(addr); err == nil && hostAllowed(host, hosts) {
				return defaultDialer(ctx, network, addr)
			}
			return gnetguard.DialFunc(defaultDialer, gnetguard.DialOptions{Allow: allow})(ctx, network, addr)
		},
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func defaultDialer(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// normalizeHosts 归一化放行名单：小写、去尾点、去重。
func normalizeHosts(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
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

// hostAllowed 命中放行名单（主机名精确匹配，或登记项是其父域）。
func hostAllowed(host string, hosts []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || len(hosts) == 0 {
		return false
	}
	for _, x := range hosts {
		if h == x {
			return true
		}
		// 登记父域即放行其子域：登记 manage-service.manage.svc.cluster.local
		// 时，同命名空间下的其它服务名一并放行。
		if strings.HasSuffix(h, "."+x) {
			return true
		}
	}
	return false
}

// urlHostAllowed URL 主机名是否命中放行名单。
func urlHostAllowed(rawURL string, hosts []string) bool {
	if len(hosts) == 0 {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	return hostAllowed(u.Hostname(), hosts)
}
