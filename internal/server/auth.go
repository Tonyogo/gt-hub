package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Tonyogo/gt-hub/internal/security"
)

type AuthConfig struct {
	SecretKey      string
	TrustProxy     bool
	TrustProxyHops int
	RateLimiter    *AuthRateLimiter
	Tickets        *TicketManager
}

type AuthModule struct {
	secretKey      string
	trustProxy     bool
	trustProxyHops int
	rateLimiter    *AuthRateLimiter
	tickets        *TicketManager
}

func NewAuthModule(cfg AuthConfig) *AuthModule {
	rl := cfg.RateLimiter
	if rl == nil {
		rl = NewAuthRateLimiter(AuthRateLimiterOptions{})
	}
	tm := cfg.Tickets
	if tm == nil {
		tm = NewTicketManager(30*time.Second, time.Minute)
	}
	return &AuthModule{
		secretKey:      cfg.SecretKey,
		trustProxy:     cfg.TrustProxy,
		trustProxyHops: cfg.TrustProxyHops,
		rateLimiter:    rl,
		tickets:        tm,
	}
}

func ResolveAllowedParentOrigins() []string {
	result := make([]string, 0)
	seen := make(map[string]bool)
	sources := []string{
		os.Getenv("GT_FRAME_ANCESTORS"),
		os.Getenv("GT_ALLOWED_PARENT_ORIGINS"),
	}
	for _, src := range sources {
		if strings.TrimSpace(src) == "" {
			continue
		}
		tokens := strings.FieldsFunc(src, func(r rune) bool {
			return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == ','
		})
		for _, tok := range tokens {
			tok = strings.TrimSpace(tok)
			if tok == "" || tok == "'self'" || tok == "'none'" {
				continue
			}
			u, err := url.Parse(tok)
			if err != nil || u.Scheme == "" || u.Host == "" {
				continue
			}
			origin := strings.ToLower(u.Scheme) + "://" + u.Host
			if origin != "null" && !seen[origin] {
				seen[origin] = true
				result = append(result, origin)
			}
		}
	}
	return result
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (a *AuthModule) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/status", a.handleStatus)
	mux.HandleFunc("POST /api/auth/login", a.handleLogin)
	mux.Handle("POST /api/auth/ticket", a.AdminAuthMiddleware(http.HandlerFunc(a.handleCreateTicket)))
}

func (a *AuthModule) handleStatus(w http.ResponseWriter, r *http.Request) {
	allowedOrigins := ResolveAllowedParentOrigins()
	if a.secretKey == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"authRequired":         false,
			"authenticated":        true,
			"allowedParentOrigins": allowedOrigins,
		})
		return
	}

	providedKey := security.ExtractAdminKeyFromRequest(r)
	if providedKey != "" {
		clientIP := ExtractClientIPWithHops(r, a.trustProxy, a.trustProxyHops)
		if limited, retryAfter := a.rateLimiter.IsRateLimited(clientIP); limited {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": fmt.Sprintf("Too many failed attempts. Please try again in %d seconds.", retryAfter),
			})
			return
		}
		authenticated := security.SafeCompareSecret(providedKey, a.secretKey)
		if authenticated {
			a.rateLimiter.Clear(clientIP)
		} else {
			a.rateLimiter.RecordFailure(clientIP)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"authRequired":         true,
			"authenticated":        authenticated,
			"allowedParentOrigins": allowedOrigins,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authRequired":         true,
		"authenticated":        false,
		"allowedParentOrigins": allowedOrigins,
	})
}

func (a *AuthModule) handleLogin(w http.ResponseWriter, r *http.Request) {
	if a.secretKey == "" {
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}

	clientIP := ExtractClientIPWithHops(r, a.trustProxy, a.trustProxyHops)
	if limited, retryAfter := a.rateLimiter.IsRateLimited(clientIP); limited {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": fmt.Sprintf("Too many failed login attempts. Please try again in %d seconds.", retryAfter),
		})
		return
	}

	var body struct {
		Key string `json:"key"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&body)
	}
	key := body.Key
	if key == "" {
		key = security.ExtractAdminKeyFromRequest(r)
	}

	if security.SafeCompareSecret(key, a.secretKey) {
		a.rateLimiter.Clear(clientIP)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	a.rateLimiter.RecordFailure(clientIP)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized: Invalid secret key"})
}

func (a *AuthModule) handleCreateTicket(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	reusable := q.Get("reusable") == "1" || q.Get("reusable") == "true"
	if !reusable && r.Body != nil {
		var body struct {
			Reusable bool `json:"reusable"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err == nil && body.Reusable {
			reusable = true
		}
	}

	ttl := 30 * time.Second
	expiresIn := 30
	if reusable {
		ttl = 60 * time.Second
		expiresIn = 60
	}
	ticket := a.tickets.CreateTicket(ttl, reusable)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"ticket":    ticket,
		"expiresIn": expiresIn,
	})
}

func (a *AuthModule) AdminAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.secretKey == "" {
			next.ServeHTTP(w, r)
			return
		}

		clientIP := ExtractClientIPWithHops(r, a.trustProxy, a.trustProxyHops)
		if limited, retryAfter := a.rateLimiter.IsRateLimited(clientIP); limited {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": fmt.Sprintf("Too many failed attempts. Please try again in %d seconds.", retryAfter),
			})
			return
		}

		if ticketParam := strings.TrimSpace(r.URL.Query().Get("ticket")); ticketParam != "" {
			if a.tickets.ConsumeTicket(ticketParam) {
				a.rateLimiter.Clear(clientIP)
				next.ServeHTTP(w, r)
				return
			}
		}

		providedKey := security.ExtractAdminKeyFromRequest(r)
		if providedKey == "" || !security.SafeCompareSecret(providedKey, a.secretKey) {
			a.rateLimiter.RecordFailure(clientIP)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized: Invalid x-admin-key"})
			return
		}

		a.rateLimiter.Clear(clientIP)
		next.ServeHTTP(w, r)
	})
}

func proxyCookiePath(reqPath string) string {
	if strings.HasPrefix(reqPath, "/api/admin/proxy") {
		return "/api/admin/proxy"
	}
	return "/api/proxy"
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	xfp := r.Header.Get("X-Forwarded-Proto")
	if xfp != "" {
		first := strings.TrimSpace(strings.Split(xfp, ",")[0])
		if strings.EqualFold(first, "https") {
			return true
		}
	}
	return false
}

func (a *AuthModule) ProxyAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.secretKey == "" {
			next.ServeHTTP(w, r)
			return
		}

		clientIP := ExtractClientIPWithHops(r, a.trustProxy, a.trustProxyHops)
		if limited, retryAfter := a.rateLimiter.IsRateLimited(clientIP); limited {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success": false,
				"error":   fmt.Sprintf("Too many failed attempts. Please try again in %d seconds.", retryAfter),
			})
			return
		}

		cookiePath := proxyCookiePath(r.URL.Path)
		secureFlag := ""
		if isHTTPSRequest(r) {
			secureFlag = "; Secure"
		}

		// 1. Check direct admin key (header, Bearer, or query params)
		candidateKey := security.ExtractAdminKeyFromRequest(r)
		if candidateKey != "" && security.SafeCompareSecret(candidateKey, a.secretKey) {
			a.rateLimiter.Clear(clientIP)
			q := r.URL.Query()
			if q.Get("admin_key") != "" || q.Get("x-admin-key") != "" || q.Get("key") != "" {
				tok := security.CreateProxySessionToken(a.secretKey, 12*time.Hour)
				w.Header().Add("Set-Cookie", fmt.Sprintf("gt_proxy_session=%s; Path=%s; HttpOnly; SameSite=Lax; Max-Age=43200%s", tok, cookiePath, secureFlag))
			}
			next.ServeHTTP(w, r)
			return
		}

		// 2. Check query ticket
		if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" {
			if a.tickets.ConsumeTicket(ticket) {
				a.rateLimiter.Clear(clientIP)
				tok := security.CreateProxySessionToken(a.secretKey, 12*time.Hour)
				w.Header().Add("Set-Cookie", fmt.Sprintf("gt_proxy_session=%s; Path=%s; HttpOnly; SameSite=Lax; Max-Age=43200%s", tok, cookiePath, secureFlag))
				next.ServeHTTP(w, r)
				return
			}
		}

		// 3. Check gt_proxy_session cookie
		if c, err := r.Cookie("gt_proxy_session"); err == nil && c.Value != "" {
			if security.VerifyProxySessionToken(c.Value, a.secretKey, time.Now()) {
				a.rateLimiter.Clear(clientIP)
				next.ServeHTTP(w, r)
				return
			}
		}

		a.rateLimiter.RecordFailure(clientIP)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"success": false,
			"error":   "Unauthorized: Invalid x-admin-key or proxy session",
		})
	})
}

func (a *AuthModule) AuthenticateWS(r *http.Request) (ok bool, status int, retryAfter int, reason string) {
	if a.secretKey == "" {
		return true, http.StatusOK, 0, ""
	}
	clientIP := ExtractClientIPWithHops(r, a.trustProxy, a.trustProxyHops)
	if limited, ra := a.rateLimiter.IsRateLimited(clientIP); limited {
		return false, http.StatusTooManyRequests, ra, "Rate limited"
	}
	if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" {
		if a.tickets.ConsumeTicket(ticket) {
			a.rateLimiter.Clear(clientIP)
			return true, http.StatusOK, 0, ""
		}
	}
	providedKey := security.ExtractAdminKeyFromRequest(r)
	if providedKey != "" && security.SafeCompareSecret(providedKey, a.secretKey) {
		a.rateLimiter.Clear(clientIP)
		return true, http.StatusOK, 0, ""
	}
	a.rateLimiter.RecordFailure(clientIP)
	return false, http.StatusUnauthorized, 0, "Unauthorized"
}
