package web

import (
	"sync"
	"time"
)

// loginLimiter is a fixed-window per-IP limiter for POST /login. It mirrors
// internal/api/limiter.go rather than importing it, keeping the web package
// self-contained. Client IPs come from the handler's clientip.Trust
// (trusted-proxy aware); stale/empty buckets are evicted lazily.
type loginLimiter struct {
	mu       sync.Mutex
	max      int
	window   time.Duration
	attempts map[string][]time.Time
	sweepAt  time.Time
}

func newLoginLimiter(max int, window time.Duration) *loginLimiter {
	return &loginLimiter{max: max, window: window, attempts: map[string][]time.Time{}}
}

// allow records an attempt for ip and reports whether it is within limits.
func (l *loginLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.sweep(now)
	cutoff := now.Add(-l.window)
	kept := l.attempts[ip][:0]
	for _, t := range l.attempts[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.attempts[ip] = kept
		return false
	}
	l.attempts[ip] = append(kept, now)
	return true
}

// sweep evicts buckets with no in-window attempts. It runs at most once per
// window so its cost is amortized. The caller must hold l.mu.
func (l *loginLimiter) sweep(now time.Time) {
	if now.Before(l.sweepAt) {
		return
	}
	l.sweepAt = now.Add(l.window)
	cutoff := now.Add(-l.window)
	for ip, ts := range l.attempts {
		fresh := false
		for _, t := range ts {
			if t.After(cutoff) {
				fresh = true
				break
			}
		}
		if !fresh {
			delete(l.attempts, ip)
		}
	}
}
