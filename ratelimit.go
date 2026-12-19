package main

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type rateLimiter struct {
	limit  int
	window time.Duration
	mu     sync.Mutex
	hits   map[string][]time.Time
	now    func() time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	if limit <= 0 {
		limit = 100
	}
	if window <= 0 {
		window = 300 * time.Second
	}
	return &rateLimiter{limit: limit, window: window, hits: map[string][]time.Time{}, now: time.Now}
}

// parseRateLimit accepts "100", "100/300", "100/300s" or "100/5m".
// Default: 100 requests per 300 seconds.
func parseRateLimit(s string) (int, time.Duration) {
	limit, window := 100, 300*time.Second
	s = strings.TrimSpace(s)
	if s == "" {
		return limit, window
	}
	parts := strings.SplitN(s, "/", 2)
	if n, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil && n > 0 {
		limit = n
	}
	if len(parts) == 2 {
		w := strings.TrimSpace(parts[1])
		if d, err := time.ParseDuration(w); err == nil && d > 0 {
			window = d
		} else if n, err := strconv.Atoi(w); err == nil && n > 0 {
			window = time.Duration(n) * time.Second
		}
	}
	return limit, window
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if net.ParseIP(first) != nil {
			return first
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// setLimit updates the limit/window at runtime (admin settings save).
func (rl *rateLimiter) setLimit(limit int, window time.Duration) {
	if limit <= 0 {
		limit = 100
	}
	if window <= 0 {
		window = 300 * time.Second
	}
	rl.mu.Lock()
	rl.limit = limit
	rl.window = window
	rl.mu.Unlock()
}

func (rl *rateLimiter) allow(ip string) (bool, time.Duration) {
	now := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	cutoff := now.Add(-rl.window)
	kept := rl.hits[ip][:0]
	for _, t := range rl.hits[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rl.limit {
		rl.hits[ip] = kept
		return false, kept[0].Add(rl.window).Sub(now)
	}
	rl.hits[ip] = append(kept, now)
	if len(rl.hits) > 10000 { // opportunistic cleanup
		for k, v := range rl.hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(rl.hits, k)
			}
		}
	}
	return true, 0
}

func (rl *rateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ok, retry := rl.allow(clientIP(r)); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": "rate limit exceeded", "retry_after_sec": int(retry.Seconds()) + 1,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}
