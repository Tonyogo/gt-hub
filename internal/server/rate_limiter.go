package server

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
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

func ParseTrustProxy(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "false" || trimmed == "0" {
		return false
	}
	if strings.EqualFold(trimmed, "true") {
		return true
	}
	if n, err := strconv.Atoi(trimmed); err == nil {
		return n > 0
	}
	return true
}

func ExtractClientIP(r *http.Request, trustProxy bool) string {
	if r == nil {
		return "unknown"
	}
	if trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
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

type AuthRateLimiter struct {
	mu          sync.Mutex
	failures    map[string]*failureRecord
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
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.failures[ip]
	if rec == nil {
		return false, 0
	}
	now := time.Now()
	if !now.Before(rec.resetAt) {
		delete(rl.failures, ip)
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
}

func (rl *AuthRateLimiter) Clear(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.failures, ip)
}

func (rl *AuthRateLimiter) Reset() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.failures = make(map[string]*failureRecord)
}

func (rl *AuthRateLimiter) Len() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.failures)
}
