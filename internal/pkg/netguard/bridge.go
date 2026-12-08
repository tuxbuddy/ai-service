// Package netguard 出站 HTTP SSRF 防护桥：GuardedHTTPClient / CheckOutboundURL
// 的单一入口（对齐 ai-agent internal/config 的桥接语义），供 MCP HTTP/SSE
// 传输与 LLM 客户端共用。
package netguard

import (
	"net/http"
	"sync"
	"time"
)

var (
	mu        sync.RWMutex
	globalCfg Config
)

// SetGlobalSSRFConfig 安装进程级 SSRF 策略；未调用时使用默认策略
// （启用防护、允许 loopback —— 本地 MCP server 场景）。
func SetGlobalSSRFConfig(cfg Config) {
	mu.Lock()
	defer mu.Unlock()
	globalCfg = cfg
}

func currentCfg() Config {
	mu.RLock()
	defer mu.RUnlock()
	cfg := globalCfg
	if !cfg.Enabled {
		cfg = DefaultConfig()
		cfg.Enabled = true
		cfg.AllowLoopback = true
	}
	return cfg
}

// CheckOutboundURL 出站 URL 预检。
func CheckOutboundURL(rawURL string) error {
	return CheckURL(rawURL, currentCfg())
}

// GuardedHTTPClient 构造带 SSRF 防护拨号的 HTTP 客户端
// （DNS 重绑定免疫：拨号层预解析 + RemoteAddr 核对）。
func GuardedHTTPClient(timeout time.Duration) *http.Client {
	return WrapHTTPClient(&http.Client{Timeout: timeout}, currentCfg())
}
