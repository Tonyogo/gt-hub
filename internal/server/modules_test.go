package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/security"
	"github.com/Tonyogo/gt-hub/scripts"
)

func TestRateLimiter(t *testing.T) {
	rl := NewAuthRateLimiter(AuthRateLimiterOptions{
		Window:      time.Minute,
		MaxFailures: 15,
		MaxEntries:  5,
	})

	ip := "198.51.100.10"
	for i := 0; i < 14; i++ {
		if limited, _ := rl.IsRateLimited(ip); limited {
			t.Fatalf("should not be limited after %d failures", i)
		}
		rl.RecordFailure(ip)
	}
	if limited, _ := rl.IsRateLimited(ip); limited {
		t.Fatal("should not be limited after 14 failures")
	}
	rl.RecordFailure(ip) // 15th
	limited, retryAfter := rl.IsRateLimited(ip)
	if !limited || retryAfter < 1 {
		t.Fatalf("expected limited=true retryAfter>=1 on 15th failure, got limited=%v retryAfter=%d", limited, retryAfter)
	}

	rl.Clear(ip)
	if limited, _ := rl.IsRateLimited(ip); limited {
		t.Fatal("expected Clear to unblock IP")
	}

	// Eviction beyond maxEntries (5)
	for i := 0; i < 8; i++ {
		rl.RecordFailure("10.0.0." + string(rune('1'+i)))
	}
	if rl.Len() > 5 {
		t.Fatalf("expected rate limiter entries capped at 5, got %d", rl.Len())
	}

	// Trust proxy & client IP extraction
	if !ParseTrustProxy("true") || !ParseTrustProxy("1") || ParseTrustProxy("false") || ParseTrustProxy("0") {
		t.Fatal("unexpected ParseTrustProxy behavior")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("X-Forwarded-For", "203.0.113.5, 10.0.0.1")
	if got := ExtractClientIP(req, true); got != "203.0.113.5" {
		t.Fatalf("ExtractClientIP(trust=true) = %q, want 203.0.113.5", got)
	}
	if got := ExtractClientIP(req, false); got != "127.0.0.1" {
		t.Fatalf("ExtractClientIP(trust=false) = %q, want 127.0.0.1", got)
	}
}

func TestTicketManager(t *testing.T) {
	tm := NewTicketManager(30*time.Second, 0)
	defer tm.Close()

	single := tm.CreateTicket(0, false)
	if single == "" {
		t.Fatal("expected non-empty ticket")
	}
	if !tm.ConsumeTicket(single) {
		t.Fatal("first consume of single-use ticket must succeed")
	}
	if tm.ConsumeTicket(single) {
		t.Fatal("second consume of single-use ticket must fail")
	}

	reusable := tm.CreateTicket(time.Second, true)
	if !tm.ConsumeTicket(reusable) || !tm.ConsumeTicket(reusable) {
		t.Fatal("reusable ticket must remain valid across multiple reads until expiry")
	}

	expired := tm.CreateTicket(10*time.Millisecond, false)
	time.Sleep(25 * time.Millisecond)
	if tm.ConsumeTicket(expired) {
		t.Fatal("expired ticket must not be consumed")
	}
}

func TestAuthModuleStatusLoginTicketAndProxyCookie(t *testing.T) {
	t.Setenv("GT_FRAME_ANCESTORS", "https://console.example.com 'self'")
	rl := NewAuthRateLimiter(AuthRateLimiterOptions{Window: time.Minute, MaxFailures: 3})
	tm := NewTicketManager(30*time.Second, 0)
	defer tm.Close()

	authMod := NewAuthModule(AuthConfig{
		SecretKey:   "super-secret",
		TrustProxy:  true,
		RateLimiter: rl,
		Tickets:     tm,
	})

	mux := http.NewServeMux()
	authMod.RegisterRoutes(mux)
	mux.Handle("/protected-admin", authMod.AdminAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("admin-ok"))
	})))
	mux.Handle("/api/proxy/test", authMod.ProxyAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxy-ok"))
	})))

	// GET /api/auth/status without key
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var statusBody struct {
		AuthRequired         bool     `json:"authRequired"`
		Authenticated        bool     `json:"authenticated"`
		AllowedParentOrigins []string `json:"allowedParentOrigins"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &statusBody)
	if !statusBody.AuthRequired || statusBody.Authenticated || len(statusBody.AllowedParentOrigins) != 1 || statusBody.AllowedParentOrigins[0] != "https://console.example.com" {
		t.Fatalf("unexpected auth status: %+v", statusBody)
	}

	// POST /api/auth/login wrong then good
	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"key":"wrong"}`))
	reqBad.RemoteAddr = "10.0.0.5:1234"
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != 401 {
		t.Fatalf("bad login = %d, want 401", recBad.Code)
	}

	recGood := httptest.NewRecorder()
	reqGood := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"key":"super-secret"}`))
	reqGood.RemoteAddr = "10.0.0.5:1234"
	mux.ServeHTTP(recGood, reqGood)
	if recGood.Code != 200 {
		t.Fatalf("good login = %d, want 200", recGood.Code)
	}

	// POST /api/auth/ticket requires admin auth
	recTktFail := httptest.NewRecorder()
	mux.ServeHTTP(recTktFail, httptest.NewRequest(http.MethodPost, "/api/auth/ticket", nil))
	if recTktFail.Code != 401 {
		t.Fatalf("unauthenticated ticket creation = %d, want 401", recTktFail.Code)
	}

	reqTkt := httptest.NewRequest(http.MethodPost, "/api/auth/ticket?reusable=true", nil)
	reqTkt.Header.Set("x-admin-key", "super-secret")
	recTkt := httptest.NewRecorder()
	mux.ServeHTTP(recTkt, reqTkt)
	if recTkt.Code != 200 {
		t.Fatalf("ticket creation = %d, want 200", recTkt.Code)
	}
	var tktResp struct {
		Success   bool   `json:"success"`
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expiresIn"`
	}
	_ = json.Unmarshal(recTkt.Body.Bytes(), &tktResp)
	if !tktResp.Success || tktResp.Ticket == "" || tktResp.ExpiresIn != 60 {
		t.Fatalf("unexpected ticket response: %+v", tktResp)
	}

	// ProxyAuthMiddleware with ticket + x-forwarded-proto: https -> sets gt_proxy_session cookie with Secure
	reqProxy := httptest.NewRequest(http.MethodGet, "/api/proxy/test?ticket="+tktResp.Ticket, nil)
	reqProxy.Header.Set("X-Forwarded-Proto", "https")
	recProxy := httptest.NewRecorder()
	mux.ServeHTTP(recProxy, reqProxy)
	if recProxy.Code != 200 {
		t.Fatalf("proxy auth with ticket = %d", recProxy.Code)
	}
	setCookie := recProxy.Header().Get("Set-Cookie")
	if !strings.Contains(setCookie, "gt_proxy_session=") ||
		!strings.Contains(setCookie, "HttpOnly") ||
		!strings.Contains(setCookie, "SameSite=Lax") ||
		!strings.Contains(setCookie, "Max-Age=43200") ||
		!strings.Contains(setCookie, "Secure") {
		t.Fatalf("unexpected Set-Cookie header: %q", setCookie)
	}

	// Extract cookie value and re-authenticate with cookie
	cookiePart := strings.Split(setCookie, ";")[0]
	reqCookie := httptest.NewRequest(http.MethodGet, "/api/proxy/test", nil)
	reqCookie.Header.Set("Cookie", cookiePart)
	recCookie := httptest.NewRecorder()
	mux.ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != 200 {
		t.Fatalf("proxy auth with cookie = %d, want 200", recCookie.Code)
	}

	// Direct security token check sanity
	tok := security.CreateProxySessionToken("super-secret", time.Hour)
	if !security.VerifyProxySessionToken(tok, "super-secret", time.Now()) {
		t.Fatal("expected valid token")
	}
}

func TestScriptServiceAndRoutes(t *testing.T) {
	dir := t.TempDir()
	svc := NewScriptService(dir)

	mux := http.NewServeMux()
	passthrough := func(h http.Handler) http.Handler { return h }
	RegisterScriptRoutes(mux, svc, passthrough)

	// Invalid name rejected
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/scripts", strings.NewReader(`{"name":"../evil.sh","content":"echo hi"}`)))
	if recBad.Code != 400 {
		t.Fatalf("expected 400 on traversal script name, got %d", recBad.Code)
	}

	// >1MB body rejected
	huge := strings.Repeat("a", 1024*1024+10)
	if _, err := svc.Save("huge.sh", huge); err == nil {
		t.Fatal("expected size limit error for >1MB script")
	}

	// Create
	body := `{"name":"hello.py","content":"# @title: Hello World\n# @description: Runs greeting\n# @interpreter: python3\nprint('hi')\n"}`
	recCreate := httptest.NewRecorder()
	mux.ServeHTTP(recCreate, httptest.NewRequest(http.MethodPost, "/api/scripts", strings.NewReader(body)))
	if recCreate.Code != 201 {
		t.Fatalf("create = %d body=%s", recCreate.Code, recCreate.Body.String())
	}

	// List
	recList := httptest.NewRecorder()
	mux.ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/api/scripts", nil))
	if recList.Code != 200 || !strings.Contains(recList.Body.String(), "Hello World") || !strings.Contains(recList.Body.String(), "Runs greeting") {
		t.Fatalf("list failed: code=%d body=%s", recList.Code, recList.Body.String())
	}

	// Get via alias /api/admin/scripts/hello.py
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/admin/scripts/hello.py", nil))
	if recGet.Code != 200 || !strings.Contains(recGet.Body.String(), "print('hi')") {
		t.Fatalf("get failed: code=%d body=%s", recGet.Code, recGet.Body.String())
	}

	// Update
	recPut := httptest.NewRecorder()
	mux.ServeHTTP(recPut, httptest.NewRequest(http.MethodPut, "/api/scripts/hello.py", strings.NewReader(`{"content":"print('v2')"}`)))
	if recPut.Code != 200 {
		t.Fatalf("put failed: %d", recPut.Code)
	}

	// Delete
	recDel := httptest.NewRecorder()
	mux.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/api/scripts/hello.py", nil))
	if recDel.Code != 200 {
		t.Fatalf("delete failed: %d", recDel.Code)
	}
}

func TestReleaseServiceAndDownloadHandler(t *testing.T) {
	// URL & asset validation
	allowURLs := []string{
		"https://github.com/Tonyogo/gt-hub/releases/latest",
		"https://api.github.com/repos/Tonyogo/gt-hub/releases/latest",
		"https://objects.githubusercontent.com/github-production-release-asset/123",
	}
	for _, u := range allowURLs {
		if !IsAllowedUpstreamURL(u) {
			t.Errorf("expected IsAllowedUpstreamURL(%q) = true", u)
		}
	}
	rejectURLs := []string{
		"http://github.com/a/b",
		"https://user:pass@github.com/a/b",
		"https://evil.com/payload",
		"https://githubusercontent.com/evil",
	}
	for _, u := range rejectURLs {
		if IsAllowedUpstreamURL(u) {
			t.Errorf("expected IsAllowedUpstreamURL(%q) = false", u)
		}
	}

	if err := ValidateReleaseAsset("gt-1.3.2-win32-arm64.zip", "v1.3.2"); err != nil {
		t.Errorf("unexpected error for win32-arm64.zip: %v", err)
	}
	if err := ValidateReleaseAsset("gt-1.3.2-linux-x64.tar.gz", "v1.3.2"); err != nil {
		t.Errorf("unexpected error for linux-x64.tar.gz: %v", err)
	}
	if err := ValidateReleaseAsset("SHA256SUMS.txt", "v1.3.2"); err != nil {
		t.Errorf("unexpected error for SHA256SUMS.txt: %v", err)
	}
	if err := ValidateReleaseAsset("gt-1.3.1-linux-x64.tar.gz", "v1.3.2"); err == nil {
		t.Error("expected error for version mismatch")
	}
	if err := ValidateReleaseAsset("../gt-1.3.2-linux-x64.tar.gz", "v1.3.2"); err == nil {
		t.Error("expected error for path traversal")
	}

	// EnsureReleaseAsset SHA-256 verification + corrupt rejection + atomic cache
	goodBytes := []byte("valid-binary-archive-content")
	sum := sha256.Sum256(goodBytes)
	goodHex := hex.EncodeToString(sum[:])
	sumsContent := goodHex + "  gt-1.3.2-linux-x64.tar.gz\n" + strings.Repeat("0", 64) + "  gt-1.3.2-darwin-arm64.tar.gz\n"

	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://github.com/Tonyogo/gt-hub/releases/latest":
				return &http.Response{
					StatusCode: 302,
					Header:     http.Header{"Location": []string{"https://github.com/Tonyogo/gt-hub/releases/tag/v1.3.2"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			case "https://github.com/Tonyogo/gt-hub/releases/download/v1.3.2/SHA256SUMS.txt":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(sumsContent)),
				}, nil
			case "https://github.com/Tonyogo/gt-hub/releases/download/v1.3.2/gt-1.3.2-linux-x64.tar.gz":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(goodBytes)),
				}, nil
			case "https://github.com/Tonyogo/gt-hub/releases/download/v1.3.2/gt-1.3.2-darwin-arm64.tar.gz":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader("corrupted-payload")),
				}, nil
			default:
				return &http.Response{
					StatusCode: 404,
					Body:       io.NopCloser(strings.NewReader("not found")),
				}, nil
			}
		}),
	}

	cacheDir := t.TempDir()
	rel := NewReleaseService(ReleaseOptions{
		CacheDir:   cacheDir,
		HTTPClient: mockClient,
	})

	manifest, err := rel.ResolveLatestManifest(t.Context())
	if err != nil || manifest.Tag != "v1.3.2" || manifest.Version != "1.3.2" {
		t.Fatalf("ResolveLatestManifest failed: manifest=%+v err=%v", manifest, err)
	}

	resGood, err := rel.EnsureReleaseAsset(t.Context(), "v1.3.2", "gt-1.3.2-linux-x64.tar.gz")
	if err != nil || !resGood.Immutable {
		t.Fatalf("EnsureReleaseAsset good failed: res=%+v err=%v", resGood, err)
	}
	if _, err := os.Stat(resGood.FilePath); err != nil {
		t.Fatalf("cached asset missing: %v", err)
	}

	if _, err := rel.EnsureReleaseAsset(t.Context(), "v1.3.2", "gt-1.3.2-darwin-arm64.tar.gz"); err == nil {
		t.Fatal("expected SHA-256 mismatch error for darwin-arm64")
	}
	// Ensure no corrupt file left on disk
	badPath := filepath.Join(cacheDir, "v1.3.2", "gt-1.3.2-darwin-arm64.tar.gz")
	if _, err := os.Stat(badPath); !os.IsNotExist(err) {
		t.Fatalf("corrupt file should not exist at %s", badPath)
	}

	// Installer injection & sanitization
	tmpScripts := t.TempDir()
	shFile := filepath.Join(tmpScripts, "install-gt.sh")
	psFile := filepath.Join(tmpScripts, "install-gt.ps1")
	_ = os.WriteFile(shFile, []byte("#!/bin/sh\nINJECTED_HUB_URL=\"default\"\nINJECTED_GT_REPO=\"default\"\nINJECTED_GT_VERSION=\"default\"\n"), 0o644)
	_ = os.WriteFile(psFile, []byte("$InjectedHubUrl = 'default'\n$InjectedGtRepo = 'default'\n$InjectedGtVersion = 'default'\n"), 0o644)

	dlHandler := NewDownloadHandler(DownloadHandlerOptions{
		ReleaseService: rel,
		ResolveScriptPath: func(name string) string {
			if name == "install-gt.sh" {
				return shFile
			}
			if name == "install-gt.ps1" {
				return psFile
			}
			return ""
		},
	})

	dlMux := http.NewServeMux()
	dlHandler.RegisterRoutes(dlMux)

	// Malicious Host header must be sanitized
	reqSh := httptest.NewRequest(http.MethodGet, "/install.sh", nil)
	reqSh.Host = "evil.com\";rm -rf /"
	recSh := httptest.NewRecorder()
	dlMux.ServeHTTP(recSh, reqSh)
	if recSh.Code != 200 {
		t.Fatalf("/install.sh code = %d", recSh.Code)
	}
	shOut := recSh.Body.String()
	if strings.Contains(shOut, "rm -rf") || !strings.Contains(shOut, `INJECTED_HUB_URL="http://localhost"`) {
		t.Fatalf("unexpected /install.sh output: %s", shOut)
	}

	reqPs := httptest.NewRequest(http.MethodGet, "/install.ps1", nil)
	reqPs.Header.Set("X-Forwarded-Proto", "https")
	reqPs.Header.Set("X-Forwarded-Host", "hub.example.com")
	recPs := httptest.NewRecorder()
	dlMux.ServeHTTP(recPs, reqPs)
	if recPs.Code != 200 {
		t.Fatalf("/install.ps1 code = %d", recPs.Code)
	}
	if !strings.Contains(recPs.Body.String(), `$InjectedHubUrl = 'https://hub.example.com'`) {
		t.Fatalf("unexpected /install.ps1 output: %s", recPs.Body.String())
	}

	// Legacy /gt bundle routes are removed -> 404
	for _, legacyPath := range []string{"/gt", "/api/terminal/gt"} {
		recGt := httptest.NewRecorder()
		dlMux.ServeHTTP(recGt, httptest.NewRequest(http.MethodGet, legacyPath, nil))
		if recGt.Code != http.StatusNotFound {
			t.Fatalf("%s code = %d, want 404", legacyPath, recGt.Code)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPortProxyStripsAdminKeyAndValidatesHost(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{"", "127.0.0.1", true},
		{"127.0.0.1", "127.0.0.1", true},
		{"::1", "[::1]", true},
		{"[::1]", "[::1]", true},
		{"example.com", "example.com", true},
		{"evil.com:80#", "", false},
		{"a/b", "", false},
		{"a@b", "", false},
		{"a?b", "", false},
		{"a b", "", false},
	} {
		got, err := validateProxyTargetHost(tc.raw)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("validateProxyTargetHost(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("validateProxyTargetHost(%q) expected error, got %q", tc.raw, got)
		}
	}
}

func TestScriptServiceRejectsEscapingSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.sh")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\necho keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "evil.sh")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	svc := NewScriptService(dir)
	if _, err := svc.Get("evil.sh"); err == nil {
		t.Fatal("expected Get to reject symlink")
	}
	if _, err := svc.Save("evil.sh", "overwritten"); err == nil {
		t.Fatal("expected Save to reject symlink")
	}
	if err := svc.Delete("evil.sh"); err == nil {
		t.Fatal("expected Delete to reject symlink")
	}
	got, err := os.ReadFile(outside)
	if err != nil || !strings.Contains(string(got), "echo keep") {
		t.Fatalf("outside file mutated: %q (%v)", string(got), err)
	}
}

func TestParseTrustProxyConfigAndHops(t *testing.T) {
	for _, raw := range []string{"", "false", "FALSE", "0", "no", "off", "none", "-1", "garbage"} {
		enabled, hops := ParseTrustProxyConfig(raw)
		if enabled || hops != 0 {
			t.Fatalf("ParseTrustProxyConfig(%q) = (%v, %d), want (false, 0)", raw, enabled, hops)
		}
	}
	if enabled, hops := ParseTrustProxyConfig("true"); !enabled || hops != 0 {
		t.Fatalf("ParseTrustProxyConfig(true) = (%v, %d), want (true, 0)", enabled, hops)
	}
	if enabled, hops := ParseTrustProxyConfig("1"); !enabled || hops != 1 {
		t.Fatalf("ParseTrustProxyConfig(1) = (%v, %d), want (true, 1)", enabled, hops)
	}
	if enabled, hops := ParseTrustProxyConfig("2"); !enabled || hops != 2 {
		t.Fatalf("ParseTrustProxyConfig(2) = (%v, %d), want (true, 2)", enabled, hops)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.99:1234"
	req.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2, 3.3.3.3")
	for _, tc := range []struct {
		hops int
		want string
	}{
		{1, "3.3.3.3"},
		{2, "2.2.2.2"},
		{5, "1.1.1.1"},
		{0, "1.1.1.1"},
	} {
		if got := ExtractClientIPWithHops(req, true, tc.hops); got != tc.want {
			t.Fatalf("hops=%d got %q, want %q", tc.hops, got, tc.want)
		}
	}
}

func TestReleaseServiceInvalidManifestTTLFallsBack(t *testing.T) {
	for _, raw := range []string{"abc", "-5"} {
		t.Setenv("GT_CLIENT_MANIFEST_TTL_MS", raw)
		rs := NewReleaseService(ReleaseOptions{CacheDir: t.TempDir()})
		if rs.manifestTTL != defaultManifestTTL {
			t.Fatalf("GT_CLIENT_MANIFEST_TTL_MS=%q got %v, want %v", raw, rs.manifestTTL, defaultManifestTTL)
		}
	}
}

func TestReleaseServiceSingleflightSurvivesCallerCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	rs := NewReleaseService(ReleaseOptions{
		CacheDir: t.TempDir(),
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return &http.Response{
					StatusCode: 302,
					Header:     http.Header{"Location": {"https://github.com/Tonyogo/gt-hub/releases/tag/v1.9.9"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}),
		},
	})

	ctxA, cancelA := context.WithCancel(context.Background())
	errACh := make(chan error, 1)
	go func() {
		_, err := rs.ResolveLatestManifest(ctxA)
		errACh <- err
	}()
	<-started

	resBCh := make(chan *ReleaseManifest, 1)
	errBCh := make(chan error, 1)
	go func() {
		m, err := rs.ResolveLatestManifest(context.Background())
		resBCh <- m
		errBCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancelA()

	if err := <-errACh; err != context.Canceled {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-errBCh; err != nil {
		t.Fatalf("caller B err = %v", err)
	}
	if m := <-resBCh; m == nil || m.Tag != "v1.9.9" {
		t.Fatalf("caller B manifest = %+v, want v1.9.9", m)
	}
}

func TestDownloadHandlerServesEmbeddedInstallers(t *testing.T) {
	// Whitelist enforcement in embedded scripts helper
	for _, disallowed := range []string{"build-go.sh", "../go.mod", "embed.go", ""} {
		if _, ok := scripts.ReadInstallerScript(disallowed); ok {
			t.Fatalf("ReadInstallerScript(%q) unexpectedly succeeded", disallowed)
		}
	}

	// Empty working dir ensures fallback to embedded scripts instead of repo files on disk
	t.Chdir(t.TempDir())

	dlHandler := NewDownloadHandler(DownloadHandlerOptions{
		ReleaseService: NewReleaseService(ReleaseOptions{CacheDir: t.TempDir()}),
	})
	mux := http.NewServeMux()
	dlHandler.RegisterRoutes(mux)

	for _, tc := range []struct {
		path        string
		contentType string
		wantLine    string
	}{
		{"/install.sh", "text/x-shellscript; charset=utf-8", `INJECTED_HUB_URL="https://hub.example.com"`},
		{"/api/terminal/install", "text/x-shellscript; charset=utf-8", `INJECTED_HUB_URL="https://hub.example.com"`},
		{"/install.ps1", "text/plain; charset=utf-8", `$InjectedHubUrl = 'https://hub.example.com'`},
		{"/api/terminal/install.ps1", "text/plain; charset=utf-8", `$InjectedHubUrl = 'https://hub.example.com'`},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "hub.example.com")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (body=%q)", tc.path, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != tc.contentType {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, got, tc.contentType)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s Cache-Control = %q, want no-store", tc.path, got)
		}
		if !strings.Contains(rec.Body.String(), tc.wantLine) {
			t.Fatalf("GET %s missing %q", tc.path, tc.wantLine)
		}
	}

	// Explicit ResolveScriptPath returning "" must not fall back to embedded scripts
	customHandler := NewDownloadHandler(DownloadHandlerOptions{
		ReleaseService:    NewReleaseService(ReleaseOptions{CacheDir: t.TempDir()}),
		ResolveScriptPath: func(string) string { return "" },
	})
	customMux := http.NewServeMux()
	customHandler.RegisterRoutes(customMux)
	recMiss := httptest.NewRecorder()
	customMux.ServeHTTP(recMiss, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("custom empty ResolveScriptPath /install.sh = %d, want 404", recMiss.Code)
	}
}

type trickleReader struct {
	chunks int
	delay  time.Duration
	sent   int
}

func (tr *trickleReader) Read(p []byte) (int, error) {
	if tr.sent >= tr.chunks {
		return 0, io.EOF
	}
	time.Sleep(tr.delay)
	tr.sent++
	msg := []byte("chunk-")
	n := copy(p, msg)
	return n, nil
}

func TestReleaseServiceSlowStreamingAssetNotCutByTotalTimeout(t *testing.T) {
	// Total transfer time = 5 * 50ms = 250ms, exceeding StreamIdleTimeout=120ms,
	// proving idle timeout resets on every chunk rather than cutting off streaming assets.
	payload := strings.Repeat("chunk-", 5)
	sum := sha256.Sum256([]byte(payload))
	sumHex := hex.EncodeToString(sum[:])

	rs := NewReleaseService(ReleaseOptions{
		CacheDir:           t.TempDir(),
		StreamIdleTimeout:  120 * time.Millisecond,
		MaxDownloadTimeout: 2 * time.Second,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case "https://github.com/Tonyogo/gt-hub/releases/download/v1.4.0/SHA256SUMS.txt":
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(sumHex + "  gt-1.4.0-linux-x64.tar.gz\n")),
					}, nil
				case "https://github.com/Tonyogo/gt-hub/releases/download/v1.4.0/gt-1.4.0-linux-x64.tar.gz":
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(&trickleReader{chunks: 5, delay: 50 * time.Millisecond}),
					}, nil
				default:
					return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
			}),
		},
	})

	res, err := rs.EnsureReleaseAsset(context.Background(), "v1.4.0", "gt-1.4.0-linux-x64.tar.gz")
	if err != nil {
		t.Fatalf("expected slow-but-steady streaming download to succeed, got: %v", err)
	}
	got, err := os.ReadFile(res.FilePath)
	if err != nil || string(got) != payload {
		t.Fatalf("downloaded payload mismatch: %q (err=%v)", string(got), err)
	}
}
