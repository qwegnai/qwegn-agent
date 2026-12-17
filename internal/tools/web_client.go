package tools

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	defaultWebTimeout  = 30 * time.Second
	maxWebRedirects    = 5
	defaultUserAgent   = "qwg-agent/1.0"
	maxWebResponseCap  = 5 * 1024 * 1024
	defaultFetchChars  = 16_000
	minFetchChars      = 1_000
	maxFetchChars      = 32_000
	defaultDownloadCap = int64(50 * 1024 * 1024)
	hardMaxDownloadCap = int64(256 * 1024 * 1024)
)

func resolveWebClient(override *http.Client, timeout time.Duration, allowlist, denylist []string) *http.Client {
	if override != nil {
		return override
	}
	if timeout <= 0 {
		timeout = defaultWebTimeout
	}
	return newSSRFHTTPClient(timeout, allowlist, denylist)
}

func newSSRFHTTPClient(timeout time.Duration, allowlist, denylist []string) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   ssrfDialControl,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxWebRedirects {
				return fmt.Errorf("%w: stopped after %d redirects", ErrWebBlocked, maxWebRedirects)
			}
			if _, err := validatePublicURL(req.URL.String(), allowlist, denylist); err != nil {
				return err
			}
			if len(via) > 0 {
				prev := via[len(via)-1]
				if !strings.EqualFold(prev.URL.Host, req.URL.Host) {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
					req.Header.Del("X-Api-Key")
					req.Header.Del("X-Subscription-Token")
				}
			}
			if req.Header.Get("User-Agent") == "" {
				req.Header.Set("User-Agent", defaultUserAgent)
			}
			return nil
		},
	}
}

func ssrfDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid peer address %q: %w", ErrWebBlocked, address, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: unparseable peer ip %q", ErrWebBlocked, host)
	}
	if isBlockedAddr(addr) {
		return fmt.Errorf("%w: connection to private or reserved ip %s is forbidden", ErrWebBlocked, addr.Unmap().String())
	}
	return nil
}

func isBlockedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		return isBlockedIPv4(addr)
	}
	return isBlockedIPv6(addr)
}

func isBlockedIPv4(addr netip.Addr) bool {
	b := addr.As4()
	if b[0] == 0 {
		return true // 0.0.0.0/8 ("this network")
	}
	if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
		return true // 100.64.0.0/10 (CGNAT)
	}
	if b[0] == 169 && b[1] == 254 {
		return true // 169.254.0.0/16 (link-local / cloud metadata)
	}
	if b[0] == 192 && b[1] == 0 && b[2] == 0 {
		return true // 192.0.0.0/24 (IETF protocol assignments)
	}
	if b[0] == 198 && (b[1] == 18 || b[1] == 19) {
		return true // 198.18.0.0/15 (benchmarking)
	}
	return false
}

func isBlockedIPv6(addr netip.Addr) bool {
	if netip.MustParsePrefix("64:ff9b::/96").Contains(addr) {
		return true
	}
	if netip.MustParsePrefix("64:ff9b:1::/48").Contains(addr) {
		return true
	}
	if netip.MustParsePrefix("100::/64").Contains(addr) {
		return true
	}
	return netip.MustParsePrefix("fc00::/7").Contains(addr) || netip.MustParsePrefix("fe80::/10").Contains(addr)
}

func validatePublicURL(rawURL string, allowlist, denylist []string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: url must not be empty", ErrInvalidArgs)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid url %q: %w", ErrInvalidArgs, rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported url scheme %q (only http/https allowed)", ErrWebBlocked, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: embedded userinfo in url is not allowed", ErrWebBlocked)
	}
	host := normalizeURLHost(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: url missing host", ErrInvalidArgs)
	}
	if isBlockedHostname(host) {
		return nil, fmt.Errorf("%w: local or internal host %q is forbidden", ErrWebBlocked, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil && isBlockedAddr(addr) {
		return nil, fmt.Errorf("%w: ip host %q is private or reserved", ErrWebBlocked, host)
	}
	if err := checkDomainPolicy(host, allowlist, denylist); err != nil {
		return nil, err
	}
	return u, nil
}

func normalizeURLHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func isBlockedHostname(host string) bool {
	if host == "localhost" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func checkDomainPolicy(host string, allowlist, denylist []string) error {
	for _, rule := range denylist {
		if matchDomainRule(rule, host) {
			return fmt.Errorf("%w: host %q matched web_domain_denylist rule %q", ErrWebBlocked, host, rule)
		}
	}
	if len(allowlist) > 0 {
		for _, rule := range allowlist {
			if matchDomainRule(rule, host) {
				return nil
			}
		}
		return fmt.Errorf("%w: host %q is not in web_domain_allowlist", ErrWebBlocked, host)
	}
	return nil
}

func matchDomainRule(rule, host string) bool {
	r := normalizeURLHost(rule)
	if r == "" {
		return false
	}
	if base, ok := strings.CutPrefix(r, "*."); ok {
		return host == base || strings.HasSuffix(host, "."+base)
	}
	if base, ok := strings.CutPrefix(r, "."); ok {
		return host == base || strings.HasSuffix(host, "."+base)
	}
	return host == r
}

func validateDomainHint(domain string) (string, error) {
	d := normalizeURLHost(domain)
	if d == "" {
		return "", nil
	}
	if strings.Contains(d, "://") || strings.ContainsAny(d, " \t\r\n/") {
		return "", fmt.Errorf("%w: invalid domain %q", ErrInvalidArgs, domain)
	}
	if isBlockedHostname(d) {
		return "", fmt.Errorf("%w: local domain %q is forbidden", ErrWebBlocked, d)
	}
	if addr, err := netip.ParseAddr(d); err == nil && isBlockedAddr(addr) {
		return "", fmt.Errorf("%w: private ip domain %q is forbidden", ErrWebBlocked, d)
	}
	return d, nil
}

func doCheckedRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, ErrWebBlocked) {
			return nil, err
		}
		return nil, fmt.Errorf("http request failed: %w", err)
	}
	return resp, nil
}
