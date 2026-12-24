package providerquota

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	defaultDirectFetchTimeout = 15 * time.Second
	maxDirectResponseBytes    = 2 << 20
)

var (
	// ErrSSRFBlocked 表示出站目标地址被 SSRF 策略拦截（回环、私网、云元数据、重定向或未授权域名）。
	ErrSSRFBlocked = errors.New("providerquota: outbound request blocked by SSRF policy")
	// ErrRedirectDisallowed 表示上游返回了 3xx 重定向，额度查询严禁自动跟随。
	ErrRedirectDisallowed = errors.New("providerquota: HTTP redirects are disallowed for quota reads")
)

// ValidateCustomEndpointURL 严格校验管理员登记的自定义中转/企业站点 URL（禁止 userinfo、query、fragment、路径穿越与控制字符）。
func ValidateCustomEndpointURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty URL", ErrSSRFBlocked)
	}
	if strings.ContainsAny(trimmed, "?#\\%") || strings.IndexFunc(trimmed, func(r rune) bool {
		return r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", fmt.Errorf("%w: URL contains forbidden characters", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid URL syntax", ErrSSRFBlocked)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		return "", fmt.Errorf("%w: only HTTPS endpoints are permitted", ErrSSRFBlocked)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return "", fmt.Errorf("%w: userinfo, query, and fragment are forbidden", ErrSSRFBlocked)
	}
	for _, seg := range strings.Split(strings.TrimPrefix(u.Path, "/"), "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: path traversal is forbidden", ErrSSRFBlocked)
		}
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// IsBlockedIP 判断解析出的 IP 是否属于禁止出站访问的回环、链路本地（含 169.254.169.254 云元数据）、私网或未指定网段。
func IsBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	// 额外拦截 CGNAT 100.64.0.0/10、保留地址 0.0.0.0/8、240.0.0.0/4 及 IPv4 广播。
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 || (b[0] == 100 && b[1] >= 64 && b[1] <= 127) || b[0] >= 240 {
			return true
		}
		// 显式双保险拦截云元数据 169.254.169.254。
		if b[0] == 169 && b[1] == 254 {
			return true
		}
	}
	return false
}

// NewSafeHTTPClient 构造禁止自动跟随重定向、且在拨号阶段校验全部解析 IP 的 SSRF 防护 HTTP 客户端。
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultDirectFetchTimeout
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         safeDialContext(dialer, net.DefaultResolver),
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectDisallowed
		},
	}
}

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

func safeDialContext(dialer *net.Dialer, resolver ipResolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address %q", ErrSSRFBlocked, addr)
		}
		host = strings.TrimSpace(host)
		if host == "" {
			return nil, fmt.Errorf("%w: empty host", ErrSSRFBlocked)
		}
		if ip := net.ParseIP(host); ip != nil {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("%w: blocked target IP %s", ErrSSRFBlocked, ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: host %q resolved to no IPs", ErrSSRFBlocked, host)
		}
		// 严格要求解析出的全部 IP 均非私网/回环/云元数据，再直接向首个已校验 IP 拨号防 DNS 重绑定。
		for _, ipAddr := range ips {
			if IsBlockedIP(ipAddr.IP) {
				return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrSSRFBlocked, host, ipAddr.IP.String())
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
}
