package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// requestStats counts real API requests, persisted in DATA_DIR so the
// cumulative total survives restarts. Average response and availability
// are measured from actual handler outcomes, never estimated.
type requestStats struct {
	mu        sync.Mutex
	loaded    bool
	Total     int64   `json:"total"`
	OK        int64   `json:"ok"`
	Errors    int64   `json:"errors"`
	TotalMS   float64 `json:"total_ms"`
	FirstSeen string  `json:"first_seen,omitempty"`
	lastSave  time.Time
	started   time.Time
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *server) stats() *requestStats {
	s.statsOnce.Do(func() {
		st := &requestStats{started: time.Now()}
		if s.dataDir != "" {
			if data, err := os.ReadFile(filepath.Join(s.dataDir, "request-stats.json")); err == nil {
				_ = json.Unmarshal(data, st)
			}
		}
		st.loaded = true
		s.reqStats = st
	})
	return s.reqStats
}

func isAPIPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || p == "/random" || p == "/pc" || p == "/mobile"
}

func (s *server) statsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAPIPath(r.URL.Path) || r.URL.Path == "/api/site-config" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		st := s.stats()
		st.mu.Lock()
		st.Total++
		st.TotalMS += float64(time.Since(start).Microseconds()) / 1000
		if rec.status >= 500 {
			st.Errors++
		} else {
			st.OK++
		}
		if st.FirstSeen == "" {
			st.FirstSeen = start.Format(time.RFC3339)
		}
		save := time.Since(st.lastSave) > 10*time.Second
		if save {
			st.lastSave = time.Now()
		}
		snapshot := map[string]any{"total": st.Total, "ok": st.OK, "errors": st.Errors, "total_ms": st.TotalMS, "first_seen": st.FirstSeen}
		st.mu.Unlock()
		if save && s.dataDir != "" {
			if data, err := json.Marshal(snapshot); err == nil {
				_ = os.MkdirAll(s.dataDir, 0o755)
				tmp := filepath.Join(s.dataDir, ".request-stats.tmp")
				if os.WriteFile(tmp, data, 0o644) == nil {
					_ = os.Rename(tmp, filepath.Join(s.dataDir, "request-stats.json"))
				}
			}
		}
	})
}

// summary returns measured stats for /api/site-config. Availability is
// the share of API requests that did not return 5xx; with no samples
// yet it is nil and the UI shows "running" instead of a made-up number.
func (s *server) statsSummary() map[string]any {
	st := s.stats()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]any{
		"requests":   st.Total,
		"uptime_sec": int64(time.Since(st.started).Seconds()),
		"status":     "running",
	}
	if st.Total > 0 {
		out["avg_ms"] = st.TotalMS / float64(st.Total)
		out["availability_pct"] = float64(st.OK) * 100 / float64(st.Total)
	}
	if st.FirstSeen != "" {
		out["since"] = st.FirstSeen
	}
	return out
}
