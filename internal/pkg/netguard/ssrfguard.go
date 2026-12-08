// Package ssrfguard provides SSRF defenses for outbound HTTP calls.
//
// Implements standard SSRF guard semantics (block private/loopback/link-local
// ranges and cloud metadata endpoints) for outbound HTTP.
//
// Usage:
//
//	cfg := ssrfguard.DefaultConfig()   // loopback on, private/link-local off
//	transport := ssrfguard.HTTPTransport(cfg)
//	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
//
// The guard operates at two layers:
//  1. CheckURL — a cheap pre-flight check that rejects bad schemes and
//     literal private IPs in URLs without touching DNS.
//  2. Dialer   — DNS-aware enforcement applied inside http.Transport's
//     DialContext. This defeats DNS-rebinding: even if the hostname
//     looked public in CheckURL, the resolved address is re-checked at
//     connect time.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Config controls which address classes the guard allows.
//
// The zero value is "disabled" (Enabled=false) so unconfigured callers
// do not accidentally drop all traffic. Use DefaultConfig() for the
// recommended secure-by-default settings.
type Config struct {
	// Enabled gates the entire guard. When false, Dialer behaves like
	// a plain net.Dialer and CheckURL always returns nil.
	Enabled bool

	// AllowLoopback permits 127.0.0.0/8 and ::1. Required for local MCP
	// servers (http://127.0.0.1:xxxx). Default: true.
	AllowLoopback bool

	// AllowPrivate permits RFC1918 (10/8, 172.16/12, 192.168/16) and
	// IPv6 ULA (fc00::/7). Default: false.
	//
	// Note: CGNAT (100.64/10) is governed by AllowCGNAT, NOT AllowPrivate.
	// This is a deliberate split (Phase 8 / SPEC D1) so an operator can
	// permit RFC1918 corporate intranet access without simultaneously
	// opening up the Alibaba Cloud metadata endpoint at 100.100.100.200.
	AllowPrivate bool

	// AllowCGNAT permits 100.64.0.0/10 (RFC 6598 carrier-grade NAT).
	// Critical to leave OFF on cloud hosts because this range contains
	// the Alibaba Cloud instance-metadata service at 100.100.100.200.
	// Default: false. (Phase 8 / SPEC D1)
	AllowCGNAT bool

	// AllowLinkLocal permits 169.254.0.0/16 and fe80::/10. This is the
	// range containing cloud-metadata services (AWS / GCP / Azure IMDS),
	// so leaving this false is critical for SSRF defense. Default: false.
	AllowLinkLocal bool

	// ExtraAllowHosts is a whitelist of host names (case-insensitive,
	// exact match) that bypass the DNS-layer checks. Intended for
	// enterprise proxies on a private network that the operator has
	// explicitly decided to trust.
	ExtraAllowHosts []string
}

// DefaultConfig returns the recommended secure-by-default configuration:
// loopback on, everything else off, guard enabled.
func DefaultConfig() Config {
	return Config{
		Enabled:        true,
		AllowLoopback:  true,
		AllowPrivate:   false,
		AllowLinkLocal: false,
	}
}

// ErrBlockedByGuard is returned when a URL / address is rejected by the
// SSRF policy. Callers may use errors.Is to distinguish from transient
// network failures.
var ErrBlockedByGuard = errors.New("ssrfguard: blocked by SSRF policy")

// CheckURL performs a pre-flight check on the given URL string. It
// rejects:
//   - non-http(s) schemes (file://, gopher://, ftp://, …)
//   - literal private/link-local/loopback IP addresses (per cfg)
//   - URLs where parsing fails
//
// It does NOT resolve DNS. DNS-level enforcement is performed in Dialer
// for defense against DNS rebinding.
func CheckURL(raw string, cfg Config) error {
	if !cfg.Enabled {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid URL: %v", ErrBlockedByGuard, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: scheme %q is not allowed", ErrBlockedByGuard, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrBlockedByGuard)
	}

	// Explicit host whitelist wins over everything else.
	if isHostInAllowList(host, cfg.ExtraAllowHosts) {
		return nil
	}

	// If the host is a literal IP address, check it now. Otherwise defer
	// to the DNS-aware Dialer.
	if ip := parseHostIP(host); ip != nil {
		if err := checkIP(ip, cfg); err != nil {
			return err
		}
	}
	return nil
}

// Dialer returns a DialContext function suitable for http.Transport.
// It resolves the target host, re-checks every returned address against
// the policy, and only dials if all checks pass. This is the primary
// defense against DNS rebinding.
func Dialer(cfg Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	base := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !cfg.Enabled {
			return base.DialContext(ctx, network, addr)
		}

		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid addr %q: %v", ErrBlockedByGuard, addr, err)
		}

		// Host-level whitelist bypass (operator explicitly trusts this host).
		if isHostInAllowList(host, cfg.ExtraAllowHosts) {
			return base.DialContext(ctx, network, addr)
		}

		// Resolve the host. If the caller already passed a literal IP,
		// LookupIP returns it directly; otherwise we get the real set
		// the kernel would use — which is the one we need to validate.
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("dns lookup failed for %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: no addresses resolved for %q", ErrBlockedByGuard, host)
		}

		// Every resolved address must pass. One bad address is enough to
		// refuse the connection (defeats split-resolution attacks where
		// a host returns 127.0.0.1 *and* 169.254.169.254).
		for _, ip := range ips {
			if err := checkIP(ip, cfg); err != nil {
				return nil, err
			}
		}

		// Dial using the first address explicitly (so we don't repeat
		// the DNS lookup with different results).
		firstAddr := net.JoinHostPort(ips[0].String(), port)
		return base.DialContext(ctx, network, firstAddr)
	}
}

// HTTPTransport returns a pre-configured *http.Transport wired with
// Dialer(cfg). Callers should use this instead of constructing a bare
// http.Transport when making outbound requests.
func HTTPTransport(cfg Config) *http.Transport {
	return &http.Transport{
		DialContext:           Dialer(cfg),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// WrapHTTPClient replaces an existing *http.Client's Transport with one
// that enforces cfg, while preserving the client's Timeout and other
// settings. Returns the same client pointer for convenient chaining.
//
// If client is nil a new one is allocated. If client.Transport is
// non-nil, the caller's transport is wrapped: Dialer(cfg) is injected
// as DialContext on a best-effort basis (requires *http.Transport).
func WrapHTTPClient(client *http.Client, cfg Config) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	if existing, ok := client.Transport.(*http.Transport); ok && existing != nil {
		// Preserve user's TLS config, proxy settings, etc.; only replace
		// DialContext.
		cloned := existing.Clone()
		cloned.DialContext = Dialer(cfg)
		client.Transport = cloned
		return client
	}
	client.Transport = HTTPTransport(cfg)
	return client
}

// --- internal helpers ---

// parseHostIP returns a net.IP if host is a textual IP address (v4 or v6,
// with or without surrounding brackets). Returns nil otherwise.
func parseHostIP(host string) net.IP {
	h := host
	// url.Hostname() strips brackets already, but be robust if the caller
	// passed the raw form.
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return net.ParseIP(h)
}

func isHostInAllowList(host string, list []string) bool {
	if len(list) == 0 {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	for _, entry := range list {
		if strings.EqualFold(strings.TrimSpace(entry), h) {
			return true
		}
	}
	return false
}

// checkIP returns nil if ip is acceptable under cfg, otherwise an error
// wrapping ErrBlockedByGuard. The categorization covers blocked v4 / v6
// ranges with one addition: v4-mapped IPv6
// (::ffff:a.b.c.d) is unwrapped and re-checked as IPv4.
func checkIP(ip net.IP, cfg Config) error {
	if ip == nil {
		return fmt.Errorf("%w: nil IP", ErrBlockedByGuard)
	}

	// Unwrap IPv4-mapped IPv6 (::ffff:a.b.c.d) and check as v4.
	if v4 := ip.To4(); v4 != nil {
		return checkIPv4(v4, cfg)
	}

	// True IPv6.
	return checkIPv6(ip, cfg)
}

func checkIPv4(ip net.IP, cfg Config) error {
	// Unspecified (0.0.0.0/8) — always block.
	if ip[0] == 0 {
		return fmt.Errorf("%w: unspecified/reserved IPv4 %s", ErrBlockedByGuard, ip)
	}
	// Multicast (224.0.0.0/4) and reserved (240.0.0.0/4) — always block.
	if ip[0] >= 224 {
		return fmt.Errorf("%w: multicast/reserved IPv4 %s", ErrBlockedByGuard, ip)
	}
	// Loopback: 127.0.0.0/8.
	if ip[0] == 127 {
		if !cfg.AllowLoopback {
			return fmt.Errorf("%w: loopback IPv4 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}
	// Link-local: 169.254.0.0/16 (includes AWS/GCP IMDS 169.254.169.254).
	if ip[0] == 169 && ip[1] == 254 {
		if !cfg.AllowLinkLocal {
			return fmt.Errorf("%w: link-local/metadata IPv4 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}
	// RFC1918: 10/8, 172.16/12, 192.168/16. Governed by AllowPrivate.
	private := false
	switch {
	case ip[0] == 10:
		private = true
	case ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31:
		private = true
	case ip[0] == 192 && ip[1] == 168:
		private = true
	}
	if private {
		if !cfg.AllowPrivate {
			return fmt.Errorf("%w: private IPv4 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}

	// CGNAT: 100.64.0.0/10 (RFC 6598). Governed by AllowCGNAT separately
	// from AllowPrivate so operators can permit RFC1918 without exposing
	// the Alibaba Cloud metadata endpoint at 100.100.100.200.
	if ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 {
		if !cfg.AllowCGNAT {
			return fmt.Errorf("%w: CGNAT/metadata IPv4 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}

	// Public IPv4 — allowed.
	return nil
}

func checkIPv6(ip net.IP, cfg Config) error {
	// Unspecified ::
	if ip.IsUnspecified() {
		return fmt.Errorf("%w: unspecified IPv6 %s", ErrBlockedByGuard, ip)
	}
	// Loopback ::1
	if ip.IsLoopback() {
		if !cfg.AllowLoopback {
			return fmt.Errorf("%w: loopback IPv6 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}
	// Link-local fe80::/10
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		if !cfg.AllowLinkLocal {
			return fmt.Errorf("%w: link-local IPv6 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}
	// Multicast ff00::/8
	if ip.IsMulticast() {
		return fmt.Errorf("%w: multicast IPv6 %s", ErrBlockedByGuard, ip)
	}
	// Unique Local Address (ULA) fc00::/7
	if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
		if !cfg.AllowPrivate {
			return fmt.Errorf("%w: ULA IPv6 %s", ErrBlockedByGuard, ip)
		}
		return nil
	}
	return nil
}
