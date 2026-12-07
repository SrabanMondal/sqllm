package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RateLimiter allows at most limit questions per key (client IP) in any
// sliding window. Safe for concurrent use.
type RateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	hits   map[string][]time.Time
}

// NewRateLimiter returns a limiter; limit <= 0 disables it.
func NewRateLimiter(limit int, window time.Duration, now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{limit: limit, window: window, now: now, hits: map[string][]time.Time{}}
}

// Allow records one question for key and reports whether it is within the
// limit. When it is, the returned undo removes the record again (for a
// question refused later by another guard).
func (l *RateLimiter) Allow(key string) (ok bool, undo func()) {
	if l.limit <= 0 {
		return true, func() {}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cut := now.Add(-l.window)
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.limit {
		l.hits[key] = kept
		return false, nil
	}
	l.hits[key] = append(kept, now)
	if len(l.hits) > 10000 {
		l.prune(cut)
	}
	return true, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		h := l.hits[key]
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].Equal(now) {
				l.hits[key] = append(h[:i], h[i+1:]...)
				break
			}
		}
	}
}

// prune drops keys with no hit in the window. Caller holds mu.
func (l *RateLimiter) prune(cut time.Time) {
	for k, h := range l.hits {
		if len(h) == 0 || !h[len(h)-1].After(cut) {
			delete(l.hits, k)
		}
	}
}

// Gate limits how many questions run at once. TryAcquire never waits.
type Gate struct{ slots chan struct{} }

// NewGate returns a gate for n concurrent questions (n < 1 means 1).
func NewGate(n int) *Gate {
	if n < 1 {
		n = 1
	}
	return &Gate{slots: make(chan struct{}, n)}
}

// TryAcquire takes a slot, or reports false at once when all are taken.
func (g *Gate) TryAcquire() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release frees a slot taken by TryAcquire.
func (g *Gate) Release() { <-g.slots }

// clientIP is the request's peer address, or with trustProxy the address the
// proxy appended last to X-Forwarded-For (earlier entries come from the
// client and can be forged).
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := strings.TrimSpace(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
