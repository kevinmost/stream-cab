package cloudserver

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultRateLimitMaxKeys = 4096
	defaultRateLimitIdleTTL = 10 * time.Minute
)

type rateLimitBucket struct {
	tokens   float64
	lastSeen time.Time
}

// ipRateLimiter is a bounded per-IP token bucket limiter.
type ipRateLimiter struct {
	ratePerSec float64
	burst      float64
	maxEntries int
	idleTTL    time.Duration
	now        func() time.Time

	mu      sync.Mutex
	buckets map[string]rateLimitBucket
}

func newIPRateLimiter(perMinute, burst int) *ipRateLimiter {
	if perMinute <= 0 {
		perMinute = 1
	}
	if burst <= 0 {
		burst = 1
	}
	return &ipRateLimiter{
		ratePerSec: float64(perMinute) / 60.0,
		burst:      float64(burst),
		maxEntries: defaultRateLimitMaxKeys,
		idleTTL:    defaultRateLimitIdleTTL,
		now:        time.Now,
		buckets:    make(map[string]rateLimitBucket),
	}
}

func (l *ipRateLimiter) allow(ip string) bool {
	if l == nil {
		return true
	}
	key := strings.TrimSpace(ip)
	if key == "" {
		key = "unknown"
	}
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxEntries {
			for k, v := range l.buckets {
				if now.Sub(v.lastSeen) >= l.idleTTL {
					delete(l.buckets, k)
				}
			}
			if len(l.buckets) >= l.maxEntries {
				clear(l.buckets)
			}
		}
		b = rateLimitBucket{tokens: l.burst, lastSeen: now}
	} else {
		if elapsed := now.Sub(b.lastSeen).Seconds(); elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.ratePerSec)
		}
		b.lastSeen = now
	}

	if b.tokens < 1.0 {
		l.buckets[key] = b
		return false
	}
	b.tokens -= 1.0
	l.buckets[key] = b
	return true
}

// requestClientIP returns the caller IP, trusting the rightmost X-Forwarded-For entry only when
// the TCP peer is loopback (e.g. local Caddy reverse proxy).
func requestClientIP(r *http.Request) string {
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	remoteIP := net.ParseIP(host)
	if remoteIP != nil && remoteIP.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(candidate); ip != nil {
					return ip.String()
				}
			}
		}
	}
	if remoteIP != nil {
		return remoteIP.String()
	}
	if host != "" {
		return host
	}
	return "unknown"
}
