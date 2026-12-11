package middleware

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"payment-service/internal/metrics"
)

// RateLimitConfig configures unauthenticated per-IP and authenticated per-client rate limits.
type RateLimitConfig struct {
	UnauthRPS      float64
	UnauthBurst    int
	ClientRPS      float64
	ClientBurst    int
	TrustedProxies []netip.Prefix
	Metrics        *metrics.Registry
}

type tokenBucket struct {
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
}

type bucketLimiter struct {
	mu          sync.Mutex
	rps         float64
	burst       float64
	buckets     map[string]*tokenBucket
	lastCleanup time.Time
	nowFunc     func() time.Time
}

func newBucketLimiter(rps float64, burst int) *bucketLimiter {
	if rps <= 0 {
		rps = 20
	}
	if burst <= 0 {
		burst = 40
	}
	return &bucketLimiter{
		rps:         rps,
		burst:       float64(burst),
		buckets:     make(map[string]*tokenBucket),
		lastCleanup: time.Now(),
		nowFunc:     time.Now,
	}
}

func (l *bucketLimiter) allow(key string) (bool, time.Duration) {
	now := l.nowFunc()

	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastCleanup) > 5*time.Minute && len(l.buckets) > 1000 {
		cutoff := now.Add(-10 * time.Minute)
		for k, b := range l.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
		l.lastCleanup = now
	}

	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{
			tokens:     l.burst,
			lastRefill: now,
			lastSeen:   now,
		}
		l.buckets[key] = b
	}

	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rps
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.lastRefill = now
	}
	b.lastSeen = now

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	needed := (1.0 - b.tokens) / l.rps
	retryAfter := time.Duration(needed * float64(time.Second))
	if retryAfter < time.Second {
		retryAfter = time.Second
	}
	return false, retryAfter
}

// RateLimiter applies independent pre-authentication IP throttling and per-client throttling.
type RateLimiter struct {
	unauth         *bucketLimiter
	client         *bucketLimiter
	trustedProxies []netip.Prefix
	metrics        *metrics.Registry
}

// NewRateLimiter constructs a RateLimiter from RateLimitConfig.
func NewRateLimiter(cfg RateLimitConfig) *RateLimiter {
	return &RateLimiter{
		unauth:         newBucketLimiter(cfg.UnauthRPS, cfg.UnauthBurst),
		client:         newBucketLimiter(cfg.ClientRPS, cfg.ClientBurst),
		trustedProxies: cfg.TrustedProxies,
		metrics:        cfg.Metrics,
	}
}

// LimitUnauthenticated throttles inbound API requests per source IP before credential checks.
func (rl *RateLimiter) LimitUnauthenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := extractClientIP(r, rl.trustedProxies)
		if allowed, retryAfter := rl.unauth.allow(ip); !allowed {
			rl.metrics.IncRateLimitRejection("unauthenticated")
			writeRateLimited(w, RequestIDFromContext(r.Context()), retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// LimitClient throttles requests per authenticated client_id after AuthenticateClient succeeds.
func (rl *RateLimiter) LimitClient(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, ok := ClientFromContext(r.Context())
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if allowed, retryAfter := rl.client.allow(client.ID); !allowed {
			rl.metrics.IncRateLimitRejection("client")
			writeRateLimited(w, RequestIDFromContext(r.Context()), retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func extractClientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remoteAddr, parseErr := netip.ParseAddr(host)
	if parseErr != nil {
		return host
	}
	remoteAddr = remoteAddr.Unmap()

	if len(trusted) > 0 && isTrustedProxy(remoteAddr, trusted) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			// Walk XFF right-to-left skipping trusted proxies to find the originating peer.
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if addr, err := netip.ParseAddr(candidate); err == nil {
					addr = addr.Unmap()
					if !isTrustedProxy(addr, trusted) {
						return addr.String()
					}
				}
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if addr, err := netip.ParseAddr(xri); err == nil {
				return addr.Unmap().String()
			}
		}
	}
	return remoteAddr.String()
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func writeRateLimited(w http.ResponseWriter, reqID string, retryAfter time.Duration) {
	secs := int(retryAfter.Seconds())
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
	writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded; retry later", reqID)
}
