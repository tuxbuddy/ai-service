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
	allowLoop, allowPriv, allowHosts = loopback, private, extraHosts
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
	} else if isAllowedHostErr(rawURL, hosts) {
		return nil
	} else {
		return err
	}
}

// GuardedHTTPClient 构造拨号层闭合（防 DNS rebinding）的 HTTP 客户端。
func GuardedHTTPClient(timeout time.Duration) *http.Client {
	allow, hosts := currentAllow()
	transport := &http.Transport{
		DialContext:           gnetguard.DialFunc(defaultDialer, gnetguard.DialOptions{Allow: allow}),
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	_ = hosts // 显式名单当前仅作用于 CheckOutboundURL 写面；拨号层守卫恒开
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func defaultDialer(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, addr)
}

func isAllowedHostErr(rawURL string, hosts []string) bool {
	if len(hosts) == 0 {
		return false
	}
	for _, h := range hosts {
		if rawURL == h || (len(rawURL) > len(h) && rawURL[:len(h)] == h) {
			return true
		}
	}
	return false
}
