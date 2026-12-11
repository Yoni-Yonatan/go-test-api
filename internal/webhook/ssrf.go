package webhook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	reservedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // "This" network (RFC 1122)
		netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT / shared address space
		netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
		netip.MustParsePrefix("192.88.99.0/24"),  // Deprecated 6to4 relay anycast
		netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
		netip.MustParsePrefix("224.0.0.0/4"),     // IPv4 multicast
		netip.MustParsePrefix("240.0.0.0/4"),     // Reserved / limited broadcast
		netip.MustParsePrefix("::/128"),          // Unspecified IPv6
		netip.MustParsePrefix("100::/64"),        // Discard-only
		netip.MustParsePrefix("2001:db8::/32"),   // Documentation IPv6
		netip.MustParsePrefix("64:ff9b::/96"),    // NAT64
	}

	ErrUnsafeCallbackURL = errors.New("unsafe or disallowed callback URL")
)

// SSRFConfig configures URL and network destination protections for outbound callbacks.
type SSRFConfig struct {
	AllowInsecureHTTP bool
	AllowPrivateIPs   bool
	LookupIP          func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Validator enforces scheme, hostname, host-allowlist, and IP-destination SSRF defenses.
type Validator struct {
	cfg SSRFConfig
}

// NewValidator builds a callback URL validator. Production defaults reject HTTP and all non-public IPs.
func NewValidator(cfg SSRFConfig) *Validator {
	if cfg.LookupIP == nil {
		cfg.LookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}
	return &Validator{cfg: cfg}
}

// ValidateCallbackURL implements payment.CallbackURLValidator.
func (v *Validator) ValidateCallbackURL(ctx context.Context, rawURL string, allowedHosts []string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || len(trimmed) > 2048 {
		return fmt.Errorf("%w: URL must be 1..2048 characters", ErrUnsafeCallbackURL)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: malformed URL", ErrUnsafeCallbackURL)
	}
	if u.User != nil {
		return fmt.Errorf("%w: embedded userinfo is not permitted", ErrUnsafeCallbackURL)
	}
	if u.Fragment != "" {
		return fmt.Errorf("%w: URL fragments are not permitted", ErrUnsafeCallbackURL)
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !v.cfg.AllowInsecureHTTP {
			return fmt.Errorf("%w: https is required", ErrUnsafeCallbackURL)
		}
	default:
		return fmt.Errorf("%w: unsupported URL scheme %q", ErrUnsafeCallbackURL, scheme)
	}

	hostname := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if hostname == "" {
		return fmt.Errorf("%w: missing hostname", ErrUnsafeCallbackURL)
	}
	if p := u.Port(); p != "" {
		portNum, portErr := strconv.Atoi(p)
		if portErr != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: invalid port", ErrUnsafeCallbackURL)
		}
	}

	if len(allowedHosts) > 0 && !hostInAllowlist(hostname, allowedHosts) {
		return fmt.Errorf("%w: host %q is not in client allowlist", ErrUnsafeCallbackURL, hostname)
	}

	if !v.cfg.AllowPrivateIPs && isDisallowedHostname(hostname) {
		return fmt.Errorf("%w: internal hostname %q is not permitted", ErrUnsafeCallbackURL, hostname)
	}

	if ipAddr, err := netip.ParseAddr(hostname); err == nil {
		if !v.cfg.AllowPrivateIPs && !IsPublicRoutableAddr(ipAddr) {
			return fmt.Errorf("%w: destination IP %s is non-public or reserved", ErrUnsafeCallbackURL, ipAddr)
		}
		return nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := v.cfg.LookupIP(lookupCtx, hostname)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("%w: failed to resolve callback host", ErrUnsafeCallbackURL)
	}

	for _, a := range addrs {
		parsed, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			return fmt.Errorf("%w: invalid resolved address", ErrUnsafeCallbackURL)
		}
		if a.Zone != "" {
			parsed = parsed.WithZone(a.Zone)
		}
		if !v.cfg.AllowPrivateIPs && !IsPublicRoutableAddr(parsed) {
			return fmt.Errorf("%w: resolved IP %s is non-public or reserved", ErrUnsafeCallbackURL, parsed.Unmap())
		}
	}
	return nil
}

// NewHTTPClient creates an outbound HTTP client that validates resolved IPs at dial time
// (defeating DNS rebinding), disables redirects, and enforces strict timeouts.
func (v *Validator) NewHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialTimeout := timeout
	if dialTimeout > 4*time.Second {
		dialTimeout = 4 * time.Second
	}
	baseDialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid dial target", ErrUnsafeCallbackURL)
			}
			host = strings.TrimSuffix(strings.ToLower(host), ".")
			if !v.cfg.AllowPrivateIPs && isDisallowedHostname(host) {
				return nil, fmt.Errorf("%w: internal hostname %q blocked at dial", ErrUnsafeCallbackURL, host)
			}

			var candidateIPs []netip.Addr
			if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
				candidateIPs = []netip.Addr{literal}
			} else {
				resolved, lookupErr := v.cfg.LookupIP(ctx, host)
				if lookupErr != nil || len(resolved) == 0 {
					return nil, fmt.Errorf("%w: DNS lookup failed at dial", ErrUnsafeCallbackURL)
				}
				for _, r := range resolved {
					a, ok := netip.AddrFromSlice(r.IP)
					if !ok {
						return nil, fmt.Errorf("%w: invalid resolved IP", ErrUnsafeCallbackURL)
					}
					if r.Zone != "" {
						a = a.WithZone(r.Zone)
					}
					candidateIPs = append(candidateIPs, a)
				}
			}

			var safeTargets []netip.Addr
			for _, ip := range candidateIPs {
				if !v.cfg.AllowPrivateIPs && !IsPublicRoutableAddr(ip) {
					return nil, fmt.Errorf("%w: destination IP %s blocked at dial", ErrUnsafeCallbackURL, ip.Unmap())
				}
				safeTargets = append(safeTargets, ip.Unmap())
			}

			var lastErr error
			for _, target := range safeTargets {
				conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(target.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = ErrUnsafeCallbackURL
			}
			return nil, lastErr
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// Disallow redirects so an attacker cannot bounce to internal metadata/services.
			return http.ErrUseLastResponse
		},
	}
}

// IsPublicRoutableAddr returns true only for globally routable unicast IPv4/IPv6 addresses.
func IsPublicRoutableAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	unmapped := addr.Unmap()
	if unmapped.IsLoopback() ||
		unmapped.IsPrivate() ||
		unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsInterfaceLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified() {
		return false
	}
	for _, prefix := range reservedPrefixes {
		if prefix.Contains(unmapped) {
			return false
		}
	}
	return unmapped.IsGlobalUnicast()
}

func isDisallowedHostname(host string) bool {
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".arpa") {
		return true
	}
	return false
}

func hostInAllowlist(host string, allowlist []string) bool {
	for _, allowed := range allowlist {
		if strings.EqualFold(strings.TrimSpace(allowed), host) {
			return true
		}
	}
	return false
}
