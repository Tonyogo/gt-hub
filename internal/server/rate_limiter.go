package server

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type AuthRateLimiterOptions struct {
	Window      time.Duration
	MaxFailures int
	MaxEntries  int
}

type failureRecord struct {
	count   int
	resetAt time.Time
	seq     uint64
}

func ParseTrustProxyConfig(raw string) (bool, int) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, 0
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "false", "0", "no", "off", "none":
		return false, 0
	case "true":
		return true, 0
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n > 0 {
		return true, n
	}
	return false, 0
}

func ParseTrustProxy(raw string) bool {
	enabled, _ := ParseTrustProxyConfig(raw)
	return enabled
}

func ExtractClientIPWithHops(r *http.Request, enabled bool, hops int) string {
	if r == nil {
		return "unknown"
	}
	if enabled {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			rawParts := strings.Split(xff, ",")
			parts := make([]string, 0, len(rawParts))
			for _, p := range rawParts {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			if len(parts) > 0 {
				if hops > 0 {
					idx := len(parts) - hops
					if idx < 0 {
						idx = 0
					}
					return parts[idx]
				}
				return parts[0]
			}
		}
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if remote == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(remote); err == nil && host != "" {
		return host
	}
	return remote
}

func ExtractClientIP(r *http.Request, trustProxy bool) string {
	return ExtractClientIPWithHops(r, trustProxy, 0)
}

type AuthRateLimiter struct {
	mu          sync.Mutex
	failures    map[string]*failureRecord
	entryCount  atomic.Int64
	window      time.Duration
	maxFailures int
	maxEntries  int
	seq         uint64
}

func NewAuthRateLimiter(opts AuthRateLimiterOptions) *AuthRateLimiter {
	window := opts.Window
	if window <= 0 {
		window = time.Minute
	}
	maxFailures := opts.MaxFailures
	if maxFailures <= 0 {
		maxFailures = 15
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	return &AuthRateLimiter{
		failures:    make(map[string]*failureRecord),
		window:      window,
		maxFailures: maxFailures,
		maxEntries:  maxEntries,
	}
}

func (rl *AuthRateLimiter) IsRateLimited(ip string) (bool, int) {
	if rl.entryCount.Load() == 0 {
		return false, 0
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.failures[ip]
	if rec == nil {
		return false, 0
	}
	now := time.Now()
	if !now.Before(rec.resetAt) {
		delete(rl.failures, ip)
		rl.entryCount.Store(int64(len(rl.failures)))
		return false, 0
	}
	if rec.count >= rl.maxFailures {
		remSec := int(math.Ceil(rec.resetAt.Sub(now).Seconds()))
		if remSec < 1 {
			remSec = 1
		}
		return true, remSec
	}
	return false, 0
}

func (rl *AuthRateLimiter) RecordFailure(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	if existing := rl.failures[ip]; existing != nil {
		if !now.Before(existing.resetAt) {
			rl.seq++
			existing.count = 1
			existing.resetAt = now.Add(rl.window)
			existing.seq = rl.seq
		} else {
			existing.count++
		}
		return
	}

	if len(rl.failures) >= rl.maxEntries {
		for k, v := range rl.failures {
			if !now.Before(v.resetAt) {
				delete(rl.failures, k)
			}
		}
		for len(rl.failures) >= rl.maxEntries {
			var oldestKey string
			var oldestSeq uint64 = ^uint64(0)
			for k, v := range rl.failures {
				if v.seq < oldestSeq {
					oldestSeq = v.seq
					oldestKey = k
				}
			}
			if oldestKey == "" {
				break
			}
			delete(rl.failures, oldestKey)
		}
	}

	rl.seq++
	rl.failures[ip] = &failureRecord{
		count:   1,
		resetAt: now.Add(rl.window),
		seq:     rl.seq,
	}
	rl.entryCount.Store(int64(len(rl.failures)))
}

func (rl *AuthRateLimiter) Clear(ip string) {
	if rl.entryCount.Load() == 0 {
		return
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if _, exists := rl.failures[ip]; exists {
		delete(rl.failures, ip)
		rl.entryCount.Store(int64(len(rl.failures)))
	}
}

func (rl *AuthRateLimiter) Reset() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.failures = make(map[string]*failureRecord)
	rl.entryCount.Store(0)
}

func (rl *AuthRateLimiter) Len() int {
	return int(rl.entryCount.Load())
}
