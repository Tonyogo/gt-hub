package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tonyogo/gt-hub/scripts"
)

const (
	DefaultClientRepo         = "Tonyogo/gt-hub"
	maxAssetBytes             = 100 * 1024 * 1024
	defaultHeaderTimeout      = 15 * time.Second
	defaultStreamIdleTimeout  = 30 * time.Second
	defaultMaxDownloadTimeout = 5 * time.Minute
	upstreamTimeout           = defaultStreamIdleTimeout
	defaultManifestTimeout    = 8 * time.Second
	maxUpstreamRedirects      = 5
	defaultManifestTTL        = 300 * time.Second
)

var SupportedReleasePlatforms = []string{
	"linux-x64",
	"linux-arm64",
	"darwin-arm64",
	"darwin-x64",
	"win32-x64",
	"win32-arm64",
}

var (
	repoRe        = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	versionTagRe  = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$`)
	assetFileRe   = regexp.MustCompile(`^gt-(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)-(linux-x64|linux-arm64|darwin-arm64|darwin-x64|win32-x64|win32-arm64)\.(tar\.gz|zip)$`)
	ipv6HostRe    = regexp.MustCompile(`^\[([0-9a-fA-F:]+)\](?::(\d{1,5}))?$`)
	stdHostRe     = regexp.MustCompile(`^([a-zA-Z0-9._-]+)(?::(\d{1,5}))?$`)
	prefixSafeRe  = regexp.MustCompile(`^[a-zA-Z0-9._~/-]+$`)
	urlSafeEnvRe  = regexp.MustCompile(`["'` + "`" + `\\$\s]`)
	shellUnsafeRe = regexp.MustCompile(`["'` + "`" + `\\$\r\n\s]`)
	shURLRe       = regexp.MustCompile(`(?m)^INJECTED_HUB_URL=.*$`)
	shRepoRe      = regexp.MustCompile(`(?m)^INJECTED_GT_REPO=.*$`)
	shVerRe       = regexp.MustCompile(`(?m)^INJECTED_GT_VERSION=.*$`)
	psURLRe       = regexp.MustCompile(`(?m)^\$InjectedHubUrl\s*=.*$`)
	psRepoRe      = regexp.MustCompile(`(?m)^\$InjectedGtRepo\s*=.*$`)
	psVerRe       = regexp.MustCompile(`(?m)^\$InjectedGtVersion\s*=.*$`)
)

type ReleaseError struct {
	StatusCode int
	Message    string
}

func (e *ReleaseError) Error() string { return e.Message }

type ReleaseManifest struct {
	Repo      string   `json:"repo"`
	Tag       string   `json:"tag"`
	Version   string   `json:"version"`
	Platforms []string `json:"platforms"`
	Cached    []string `json:"cached"`
}

type ReleaseAssetResult struct {
	FilePath    string
	Tag         string
	Asset       string
	ContentType string
	Immutable   bool
}

type ReleaseOptions struct {
	Repo               string
	PinnedVersion      string
	CacheDir           string
	ManifestTTL        time.Duration
	ManifestTimeout    time.Duration
	StreamIdleTimeout  time.Duration
	MaxDownloadTimeout time.Duration
	GitHubToken        string
	HTTPClient         *http.Client
}

type flightResult[T any] struct {
	done chan struct{}
	val  T
	err  error
}

type ReleaseService struct {
	repo               string
	configuredVer      string
	cacheDir           string
	manifestTTL        time.Duration
	manifestTimeout    time.Duration
	streamIdleTimeout  time.Duration
	maxDownloadTimeout time.Duration
	githubToken        string
	httpClient         *http.Client

	mu           sync.Mutex
	latestTag    string
	latestExpiry time.Time
	manifestWait *flightResult[string]
	downloads    map[string]*flightResult[string]
}

func NewReleaseService(opts ReleaseOptions) *ReleaseService {
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = strings.TrimSpace(os.Getenv("GT_CLIENT_REPO"))
	}
	if validated, err := validateClientRepo(repo); err == nil {
		repo = validated
	} else {
		repo = DefaultClientRepo
	}

	pinned := strings.TrimSpace(opts.PinnedVersion)
	if pinned == "" {
		pinned = strings.TrimSpace(os.Getenv("GT_CLIENT_VERSION"))
	}
	if pinned == "" {
		pinned = "latest"
	}
	if validated, err := validateReleaseVersion(pinned); err == nil {
		pinned = validated
	} else {
		pinned = "latest"
	}

	cacheDir := strings.TrimSpace(opts.CacheDir)
	if cacheDir == "" {
		cacheDir = strings.TrimSpace(os.Getenv("GT_CLIENT_CACHE_DIR"))
	}
	if cacheDir == "" {
		cwd, _ := os.Getwd()
		cacheDir = filepath.Join(cwd, "data", "gt-releases")
	}
	if abs, err := filepath.Abs(cacheDir); err == nil {
		cacheDir = abs
	}

	ttl := opts.ManifestTTL
	if ttl == 0 {
		ttl = defaultManifestTTL
		if raw := strings.TrimSpace(os.Getenv("GT_CLIENT_MANIFEST_TTL_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
				ttl = time.Duration(ms) * time.Millisecond
			}
		}
	}

	timeout := opts.ManifestTimeout
	if timeout <= 0 {
		if raw := strings.TrimSpace(os.Getenv("GT_CLIENT_MANIFEST_TIMEOUT_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if timeout <= 0 {
		timeout = defaultManifestTimeout
	}

	token := strings.TrimSpace(opts.GitHubToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GT_GITHUB_TOKEN"))
	}

	streamIdleTimeout := opts.StreamIdleTimeout
	if streamIdleTimeout <= 0 {
		streamIdleTimeout = defaultStreamIdleTimeout
	}
	maxDownloadTimeout := opts.MaxDownloadTimeout
	if maxDownloadTimeout <= 0 {
		maxDownloadTimeout = defaultMaxDownloadTimeout
	}

	client := opts.HTTPClient
	if client == nil {
		tr := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   defaultHeaderTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   defaultHeaderTimeout,
			ResponseHeaderTimeout: defaultHeaderTimeout,
			ExpectContinueTimeout: time.Second,
		}
		client = &http.Client{
			Transport: tr,
		}
	}

	return &ReleaseService{
		repo:               repo,
		configuredVer:      pinned,
		cacheDir:           cacheDir,
		manifestTTL:        ttl,
		manifestTimeout:    timeout,
		streamIdleTimeout:  streamIdleTimeout,
		maxDownloadTimeout: maxDownloadTimeout,
		githubToken:        token,
		httpClient:         client,
		downloads:          make(map[string]*flightResult[string]),
	}
}

func (s *ReleaseService) Repo() string              { return s.repo }
func (s *ReleaseService) ConfiguredVersion() string { return s.configuredVer }

func validateClientRepo(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultClientRepo, nil
	}
	if !repoRe.MatchString(trimmed) || strings.Contains(trimmed, "..") {
		return "", &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Invalid client repository specification"}
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "." || parts[1] == "." {
		return "", &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Invalid client repository specification"}
	}
	return trimmed, nil
}

func validateReleaseVersion(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "latest" {
		return "latest", nil
	}
	if trimmed == "" || strings.Contains(trimmed, "..") || !versionTagRe.MatchString(trimmed) {
		return "", &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Invalid release version tag"}
	}
	return trimmed, nil
}

func ValidateReleaseAsset(raw, expectedTag string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "SHA256SUMS.txt" {
		return nil
	}
	if trimmed == "" || strings.Contains(trimmed, "..") || strings.ContainsRune(trimmed, '/') || strings.ContainsRune(trimmed, '\\') {
		return &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Invalid release asset filename"}
	}
	m := assetFileRe.FindStringSubmatch(trimmed)
	if len(m) == 0 {
		return &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Unsupported release asset filename"}
	}
	if expectedTag != "" && expectedTag != "latest" {
		expectedVer := strings.TrimPrefix(expectedTag, "v")
		if m[1] != expectedVer {
			return &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Release asset version does not match tag"}
		}
	}
	return nil
}

func IsAllowedUpstreamURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "github.com" || host == "api.github.com" {
		return true
	}
	const suffix = ".githubusercontent.com"
	return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
}

func ParseChecksumForAsset(content, asset string) string {
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != 64 {
			continue
		}
		validHex := true
		for i := 0; i < len(digest); i++ {
			c := digest[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				validHex = false
				break
			}
		}
		if !validHex {
			continue
		}
		target := strings.TrimPrefix(strings.TrimPrefix(strings.Join(fields[1:], " "), "*"), "./")
		if target == asset || path.Base(target) == asset {
			return digest
		}
	}
	return ""
}

func contentTypeForAsset(asset string) string {
	if asset == "SHA256SUMS.txt" {
		return "text/plain; charset=utf-8"
	}
	if strings.HasSuffix(asset, ".zip") {
		return "application/zip"
	}
	return "application/gzip"
}

func (s *ReleaseService) safeCachePath(tag, asset string) (string, error) {
	root := filepath.Clean(s.cacheDir)
	tagDir := filepath.Clean(filepath.Join(root, tag))
	filePath := filepath.Clean(filepath.Join(tagDir, asset))
	if !strings.HasPrefix(tagDir, root+string(filepath.Separator)) || !strings.HasPrefix(filePath, tagDir+string(filepath.Separator)) {
		return "", &ReleaseError{StatusCode: http.StatusBadRequest, Message: "Invalid cache path"}
	}
	return filePath, nil
}

func (s *ReleaseService) listCachedAssets(tag string) []string {
	tagDir := filepath.Join(s.cacheDir, tag)
	entries, err := os.ReadDir(tagDir)
	if err != nil {
		return []string{}
	}
	valid := make([]string, 0)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") {
			continue
		}
		if ValidateReleaseAsset(name, tag) == nil {
			valid = append(valid, name)
		}
	}
	sort.Strings(valid)
	return valid
}

func compareSemverTagDesc(a, b string) int {
	ma := versionTagRe.FindStringSubmatch(a)
	mb := versionTagRe.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return strings.Compare(b, a)
	}
	for i := 1; i <= 3; i++ {
		na, _ := strconv.Atoi(ma[i])
		nb, _ := strconv.Atoi(mb[i])
		if nb != na {
			if nb > na {
				return 1
			}
			return -1
		}
	}
	preA, preB := ma[4], mb[4]
	if preA == "" && preB != "" {
		return -1
	}
	if preA != "" && preB == "" {
		return 1
	}
	return strings.Compare(preB, preA)
}

func (s *ReleaseService) findHighestCachedTag() string {
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return ""
	}
	var tags []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tag, err := validateReleaseVersion(e.Name())
		if err != nil || tag == "latest" {
			continue
		}
		for _, a := range s.listCachedAssets(tag) {
			if a != "SHA256SUMS.txt" {
				tags = append(tags, tag)
				break
			}
		}
	}
	if len(tags) == 0 {
		return ""
	}
	sort.Slice(tags, func(i, j int) bool {
		return compareSemverTagDesc(tags[i], tags[j]) < 0
	})
	return tags[0]
}

func (s *ReleaseService) buildRequest(ctx context.Context, rawURL, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gt-hub")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if s.githubToken != "" {
		if u, err := url.Parse(rawURL); err == nil {
			host := strings.ToLower(u.Hostname())
			if host == "github.com" || host == "api.github.com" {
				req.Header.Set("Authorization", "Bearer "+s.githubToken)
			}
		}
	}
	return req, nil
}

func (s *ReleaseService) doNoRedirect(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	client := *s.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := s.buildRequest(ctx, rawURL, accept)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (s *ReleaseService) fetchFollowingSafeRedirects(ctx context.Context, initialURL, accept string) (*http.Response, error) {
	current := initialURL
	for hop := 0; hop <= maxUpstreamRedirects; hop++ {
		if !IsAllowedUpstreamURL(current) {
			return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Disallowed upstream URL: %s", current)}
		}
		res, err := s.doNoRedirect(ctx, current, accept)
		if err != nil {
			return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Upstream fetch failed: %v", err)}
		}
		if res.StatusCode == 301 || res.StatusCode == 302 || res.StatusCode == 303 || res.StatusCode == 307 || res.StatusCode == 308 {
			loc := res.Header.Get("Location")
			_ = res.Body.Close()
			if loc == "" {
				return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Upstream redirect missing Location header"}
			}
			base, err := url.Parse(current)
			if err != nil {
				return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Invalid upstream redirect URL"}
			}
			nextURL, err := base.Parse(loc)
			if err != nil {
				return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Invalid upstream redirect URL"}
			}
			nextStr := nextURL.String()
			if !IsAllowedUpstreamURL(nextStr) {
				return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Upstream redirected to disallowed host"}
			}
			current = nextStr
			continue
		}
		return res, nil
	}
	return nil, &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Too many upstream redirects"}
}

var tagLocationRe = regexp.MustCompile(`/releases/tag/(v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?:[?#]|$)`)

func (s *ReleaseService) resolveLatestTagFromUpstream(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, s.manifestTimeout)
	defer cancel()

	// Strategy 1: GitHub /releases/latest 302 Location
	latestURL := fmt.Sprintf("https://github.com/%s/releases/latest", s.repo)
	if IsAllowedUpstreamURL(latestURL) {
		if res, err := s.doNoRedirect(reqCtx, latestURL, ""); err == nil {
			loc := res.Header.Get("Location")
			status := res.StatusCode
			_ = res.Body.Close()
			if status >= 300 && status < 400 {
				if m := tagLocationRe.FindStringSubmatch(loc); len(m) == 2 {
					if tag, err := validateReleaseVersion(m[1]); err == nil {
						return tag, nil
					}
				}
			}
		}
	}

	// Strategy 2: GitHub API /repos/:repo/releases/latest
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", s.repo)
	if IsAllowedUpstreamURL(apiURL) {
		if res, err := s.doNoRedirect(reqCtx, apiURL, "application/vnd.github+json"); err == nil {
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				var data struct {
					TagName string `json:"tag_name"`
				}
				decErr := json.NewDecoder(io.LimitReader(res.Body, 1024*1024)).Decode(&data)
				_ = res.Body.Close()
				if decErr == nil && data.TagName != "" {
					if tag, err := validateReleaseVersion(data.TagName); err == nil {
						return tag, nil
					}
				}
			} else {
				_ = res.Body.Close()
			}
		}
	}

	// Strategy 3: Offline local cache scan
	if offline := s.findHighestCachedTag(); offline != "" {
		return offline, nil
	}

	// Strategy 4: Stale in-memory cache
	s.mu.Lock()
	stale := s.latestTag
	s.mu.Unlock()
	if stale != "" {
		return stale, nil
	}

	return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: "Unable to resolve latest gt release"}
}

func (s *ReleaseService) resolveLatestTag(ctx context.Context) (string, error) {
	if s.configuredVer != "latest" {
		return s.configuredVer, nil
	}
	s.mu.Lock()
	if s.latestTag != "" && time.Now().Before(s.latestExpiry) {
		tag := s.latestTag
		s.mu.Unlock()
		return tag, nil
	}
	if s.manifestWait != nil {
		wait := s.manifestWait
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-wait.done:
		}
		if wait.err != nil {
			return "", wait.err
		}
		return wait.val, nil
	}

	wait := &flightResult[string]{done: make(chan struct{})}
	s.manifestWait = wait
	s.mu.Unlock()

	go func() {
		upCtx, cancel := context.WithTimeout(context.Background(), s.manifestTimeout)
		defer cancel()
		resolved, err := s.resolveLatestTagFromUpstream(upCtx)
		s.mu.Lock()
		if err == nil {
			s.latestTag = resolved
			s.latestExpiry = time.Now().Add(s.manifestTTL)
		}
		wait.val = resolved
		wait.err = err
		s.manifestWait = nil
		close(wait.done)
		s.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-wait.done:
	}
	if wait.err != nil {
		return "", wait.err
	}
	return wait.val, nil
}

func (s *ReleaseService) ResolveLatestManifest(ctx context.Context) (*ReleaseManifest, error) {
	tag, err := s.resolveLatestTag(ctx)
	if err != nil {
		return nil, err
	}

	return &ReleaseManifest{
		Repo:      s.repo,
		Tag:       tag,
		Version:   strings.TrimPrefix(tag, "v"),
		Platforms: append([]string(nil), SupportedReleasePlatforms...),
		Cached:    s.listCachedAssets(tag),
	}, nil
}

type idleTimeoutReader struct {
	r      io.Reader
	reset  func()
	errFn  func() error
}

func (itr *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := itr.r.Read(p)
	if n > 0 && itr.reset != nil {
		itr.reset()
	}
	if err == nil && itr.errFn != nil {
		if idleErr := itr.errFn(); idleErr != nil {
			return n, idleErr
		}
	}
	return n, err
}

func (s *ReleaseService) downloadAndVerifyAsset(
	ctx context.Context,
	tag, asset, filePath string,
	expectedSHA256 string,
	resolveExpected func(context.Context) (string, error),
) (string, error) {
	tagDir := filepath.Dir(filePath)
	if err := os.MkdirAll(tagDir, 0o755); err != nil {
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to create cache dir: %v", err)}
	}

	dlCtx, cancel := context.WithTimeout(ctx, s.maxDownloadTimeout)
	defer cancel()

	var timedOut atomic.Bool
	var timerMu sync.Mutex
	timerStopped := false
	var closeBodyMu sync.Mutex
	var closeBodyFn func()
	headerTimeout := defaultHeaderTimeout
	if s.manifestTimeout > headerTimeout {
		headerTimeout = s.manifestTimeout
	}
	idleTimer := time.AfterFunc(headerTimeout, func() {
		timerMu.Lock()
		alreadyStopped := timerStopped
		timerMu.Unlock()
		if !alreadyStopped {
			timedOut.Store(true)
			cancel()
			closeBodyMu.Lock()
			cb := closeBodyFn
			closeBodyMu.Unlock()
			if cb != nil {
				cb()
			}
		}
	})
	defer func() {
		timerMu.Lock()
		timerStopped = true
		idleTimer.Stop()
		timerMu.Unlock()
	}()
	resetIdle := func() {
		timerMu.Lock()
		if !timerStopped {
			idleTimer.Reset(s.streamIdleTimeout)
		}
		timerMu.Unlock()
	}

	dlURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", s.repo, tag, asset)
	res, err := s.fetchFollowingSafeRedirects(dlCtx, dlURL, "")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	closeBodyMu.Lock()
	closeBodyFn = func() { _ = res.Body.Close() }
	closeBodyMu.Unlock()
	if timedOut.Load() {
		return "", &ReleaseError{StatusCode: http.StatusGatewayTimeout, Message: fmt.Sprintf("Upstream response timeout for %s/%s", tag, asset)}
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Upstream returned HTTP %d for %s/%s", res.StatusCode, tag, asset)}
	}

	if res.ContentLength > maxAssetBytes {
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Upstream asset exceeds max size (%d bytes)", maxAssetBytes)}
	}

	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(tagDir, fmt.Sprintf(".%s.%d.%s.tmp", asset, os.Getpid(), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to open temp file: %v", err)}
	}

	cleanupTmp := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	resetIdle()
	bodyReader := &idleTimeoutReader{
		r:     io.LimitReader(res.Body, maxAssetBytes+1),
		reset: resetIdle,
		errFn: func() error {
			if timedOut.Load() {
				return context.DeadlineExceeded
			}
			return nil
		},
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), bodyReader)
	if err != nil {
		cleanupTmp()
		if timedOut.Load() {
			return "", &ReleaseError{StatusCode: http.StatusGatewayTimeout, Message: fmt.Sprintf("Stream idle timeout reading release asset %s/%s", tag, asset)}
		}
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to read release asset %s/%s: %v", tag, asset, err)}
	}
	if n > maxAssetBytes {
		cleanupTmp()
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Upstream asset exceeds max size (%d bytes)", maxAssetBytes)}
	}
	if n == 0 {
		cleanupTmp()
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Upstream returned empty asset for %s/%s", tag, asset)}
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to close release asset %s/%s: %v", tag, asset, err)}
	}

	if expectedSHA256 == "" && resolveExpected != nil {
		resolvedSHA, shaErr := resolveExpected(dlCtx)
		if shaErr != nil {
			_ = os.Remove(tmpPath)
			return "", shaErr
		}
		expectedSHA256 = resolvedSHA
	}

	if expectedSHA256 != "" {
		actual := strings.ToLower(hex.EncodeToString(h.Sum(nil)))
		if actual != strings.ToLower(expectedSHA256) {
			_ = os.Remove(tmpPath)
			return "", &ReleaseError{
				StatusCode: http.StatusBadGateway,
				Message:    fmt.Sprintf("SHA-256 checksum mismatch for %s/%s: expected %s, got %s", tag, asset, expectedSHA256, actual),
			}
		}
	}

	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return "", &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to rename asset %s/%s: %v", tag, asset, err)}
	}
	return filePath, nil
}

func (s *ReleaseService) EnsureReleaseAsset(ctx context.Context, versionParam, assetParam string) (*ReleaseAssetResult, error) {
	validatedVer, err := validateReleaseVersion(versionParam)
	if err != nil {
		return nil, err
	}

	tag, err := func() (string, error) {
		if validatedVer != "latest" {
			return validatedVer, nil
		}
		return s.resolveLatestTag(ctx)
	}()
	if err != nil {
		return nil, err
	}

	if err := ValidateReleaseAsset(assetParam, tag); err != nil {
		return nil, err
	}
	asset := strings.TrimSpace(assetParam)

	filePath, err := s.safeCachePath(tag, asset)
	if err != nil {
		return nil, err
	}
	ct := contentTypeForAsset(asset)
	immutable := validatedVer != "latest" && asset != "SHA256SUMS.txt"

	if st, err := os.Stat(filePath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		return &ReleaseAssetResult{
			FilePath:    filePath,
			Tag:         tag,
			Asset:       asset,
			ContentType: ct,
			Immutable:   immutable,
		}, nil
	}

	flightKey := tag + "/" + asset
	s.mu.Lock()
	if f, exists := s.downloads[flightKey]; exists {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
		}
		if f.err != nil {
			return nil, f.err
		}
	} else {
		f := &flightResult[string]{done: make(chan struct{})}
		s.downloads[flightKey] = f
		s.mu.Unlock()

		go func() {
			upCtx, cancel := context.WithTimeout(context.Background(), s.maxDownloadTimeout)
			defer cancel()

			// Concurrently resolve expected SHA-256 alongside streaming the asset on cold cache.
			var sumsWG sync.WaitGroup
			var expectedSHA256 string
			var sumsErr error
			var resolveExpected func(context.Context) (string, error)

			if asset != "SHA256SUMS.txt" {
				sumsWG.Add(1)
				go func() {
					defer sumsWG.Done()
					sumsRes, err := s.EnsureReleaseAsset(upCtx, tag, "SHA256SUMS.txt")
					if err != nil {
						sumsErr = err
						cancel()
						return
					}
					rawSums, err := os.ReadFile(sumsRes.FilePath)
					if err != nil {
						sumsErr = &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Failed to read checksum file: %v", err)}
						cancel()
						return
					}
					sha := ParseChecksumForAsset(string(rawSums), asset)
					if sha == "" {
						sumsErr = &ReleaseError{StatusCode: http.StatusBadGateway, Message: fmt.Sprintf("Missing SHA-256 checksum entry for %s in %s/SHA256SUMS.txt", asset, tag)}
						cancel()
						return
					}
					expectedSHA256 = sha
				}()

				resolveExpected = func(waitCtx context.Context) (string, error) {
					doneCh := make(chan struct{})
					go func() {
						sumsWG.Wait()
						close(doneCh)
					}()
					select {
					case <-doneCh:
					case <-waitCtx.Done():
						return "", waitCtx.Err()
					}
					if sumsErr != nil {
						return "", sumsErr
					}
					return expectedSHA256, nil
				}
			}

			downloadedPath, dlErr := s.downloadAndVerifyAsset(upCtx, tag, asset, filePath, "", resolveExpected)
			if dlErr != nil {
				cancel()
			}
			if resolveExpected != nil {
				sumsWG.Wait()
				if sumsErr != nil && dlErr != nil {
					dlErr = sumsErr
				}
			}

			s.mu.Lock()
			f.val = downloadedPath
			f.err = dlErr
			delete(s.downloads, flightKey)
			close(f.done)
			s.mu.Unlock()
		}()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
		}
		if f.err != nil {
			return nil, f.err
		}
	}

	return &ReleaseAssetResult{
		FilePath:    filePath,
		Tag:         tag,
		Asset:       asset,
		ContentType: ct,
		Immutable:   immutable,
	}, nil
}

type DownloadHandlerOptions struct {
	ReleaseService    *ReleaseService
	ResolveScriptPath func(filename string) string
}

type DownloadHandler struct {
	release           *ReleaseService
	resolveScriptPath func(filename string) string
	useEmbedded       bool
}

func NewDownloadHandler(opts DownloadHandlerOptions) *DownloadHandler {
	rel := opts.ReleaseService
	if rel == nil {
		rel = NewReleaseService(ReleaseOptions{})
	}
	scriptRes := opts.ResolveScriptPath
	useEmbedded := scriptRes == nil
	if scriptRes == nil {
		scriptRes = defaultResolveScriptPath
	}
	return &DownloadHandler{
		release:           rel,
		resolveScriptPath: scriptRes,
		useEmbedded:       useEmbedded,
	}
}

func (h *DownloadHandler) loadScript(filename string) ([]byte, error) {
	if p := h.resolveScriptPath(filename); p != "" {
		return os.ReadFile(p)
	}
	if h.useEmbedded {
		if raw, ok := scripts.ReadInstallerScript(filename); ok {
			return raw, nil
		}
	}
	return nil, os.ErrNotExist
}

func defaultResolveScriptPath(filename string) string {
	cwd, _ := os.Getwd()
	exe, _ := os.Executable()
	exeDir := filepath.Dir(exe)

	candidates := []string{
		filepath.Join(cwd, "dist", filename),
		filepath.Join(cwd, "scripts", filename),
		filepath.Join(exeDir, "dist", filename),
		filepath.Join(exeDir, "scripts", filename),
		filepath.Join(exeDir, "..", "dist", filename),
		filepath.Join(exeDir, "..", "scripts", filename),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
			return c
		}
	}
	return ""
}

func sanitizeProto(raw string) string {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	if cleaned == "https" || cleaned == "http" {
		return cleaned
	}
	return "http"
}

func sanitizeHost(raw string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(raw), "/")
	if cleaned == "" {
		return "localhost"
	}
	if m := ipv6HostRe.FindStringSubmatch(cleaned); m != nil {
		if m[2] != "" {
			if p, err := strconv.Atoi(m[2]); err != nil || p < 1 || p > 65535 {
				return "localhost"
			}
		}
		return cleaned
	}
	if m := stdHostRe.FindStringSubmatch(cleaned); m != nil {
		if m[2] != "" {
			if p, err := strconv.Atoi(m[2]); err != nil || p < 1 || p > 65535 {
				return "localhost"
			}
		}
		return cleaned
	}
	return "localhost"
}

func sanitizePrefix(raw string) string {
	first := strings.TrimSpace(strings.Split(raw, ",")[0])
	cleaned := strings.TrimRight(first, "/")
	if cleaned == "" || cleaned == "/" {
		return ""
	}
	if strings.Contains(cleaned, "..") || !prefixSafeRe.MatchString(cleaned) {
		return ""
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	if strings.Contains(cleaned, "//") {
		return ""
	}
	return cleaned
}

func resolveHubPublicURL(r *http.Request) (hubURL string, isPinned bool) {
	pubEnv := strings.TrimSpace(os.Getenv("GT_PUBLIC_URL"))
	if pubEnv != "" && !urlSafeEnvRe.MatchString(pubEnv) {
		if u, err := url.Parse(pubEnv); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return strings.TrimRight(pubEnv, "/"), true
		}
	}

	protoRaw := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	if protoRaw == "" && r.TLS != nil {
		protoRaw = "https"
	}
	proto := sanitizeProto(protoRaw)

	hostRaw := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	if hostRaw == "" {
		hostRaw = strings.TrimSpace(strings.Split(r.Host, ",")[0])
	}
	host := sanitizeHost(hostRaw)
	prefix := sanitizePrefix(r.Header.Get("X-Forwarded-Prefix"))
	return fmt.Sprintf("%s://%s%s", proto, host, prefix), false
}

func sanitizeShellDoubleQuoted(val, fallback string) string {
	if shellUnsafeRe.MatchString(val) {
		return fallback
	}
	return val
}

func escapePowerShellSingleQuoted(val string) string {
	noNL := strings.NewReplacer("\r", "", "\n", "").Replace(val)
	return strings.ReplaceAll(noNL, "'", "''")
}

func (h *DownloadHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /install.sh", h.handleInstallSh)
	mux.HandleFunc("GET /api/terminal/install", h.handleInstallSh)

	mux.HandleFunc("GET /install.ps1", h.handleInstallPs1)
	mux.HandleFunc("GET /api/terminal/install.ps1", h.handleInstallPs1)

	mux.HandleFunc("GET /gt/latest", h.handleLatest)
	mux.HandleFunc("GET /api/terminal/gt/latest", h.handleLatest)

	mux.HandleFunc("GET /gt/releases/{version}/{asset}", h.handleReleaseAsset)
	mux.HandleFunc("GET /api/terminal/gt/releases/{version}/{asset}", h.handleReleaseAsset)
}

func (h *DownloadHandler) handleInstallSh(w http.ResponseWriter, r *http.Request) {
	raw, err := h.loadScript("install-gt.sh")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "Installer script not found.", http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to read installer script.", http.StatusInternalServerError)
		return
	}

	hubURL, isPinned := resolveHubPublicURL(r)
	if !isPinned {
		w.Header().Set("Cache-Control", "no-store")
	}

	safeURL := sanitizeShellDoubleQuoted(hubURL, "http://localhost")
	safeRepo := sanitizeShellDoubleQuoted(h.release.Repo(), DefaultClientRepo)
	safeVer := sanitizeShellDoubleQuoted(h.release.ConfiguredVersion(), "latest")

	out := string(raw)
	out = shURLRe.ReplaceAllLiteralString(out, fmt.Sprintf(`INJECTED_HUB_URL="%s"`, safeURL))
	out = shRepoRe.ReplaceAllLiteralString(out, fmt.Sprintf(`INJECTED_GT_REPO="%s"`, safeRepo))
	out = shVerRe.ReplaceAllLiteralString(out, fmt.Sprintf(`INJECTED_GT_VERSION="%s"`, safeVer))

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, out)
}

func (h *DownloadHandler) handleInstallPs1(w http.ResponseWriter, r *http.Request) {
	raw, err := h.loadScript("install-gt.ps1")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "PowerShell installer script not found.", http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to read PowerShell installer script.", http.StatusInternalServerError)
		return
	}

	hubURL, isPinned := resolveHubPublicURL(r)
	if !isPinned {
		w.Header().Set("Cache-Control", "no-store")
	}

	out := string(raw)
	out = psURLRe.ReplaceAllLiteralString(out, fmt.Sprintf(`$InjectedHubUrl = '%s'`, escapePowerShellSingleQuoted(hubURL)))
	out = psRepoRe.ReplaceAllLiteralString(out, fmt.Sprintf(`$InjectedGtRepo = '%s'`, escapePowerShellSingleQuoted(h.release.Repo())))
	out = psVerRe.ReplaceAllLiteralString(out, fmt.Sprintf(`$InjectedGtVersion = '%s'`, escapePowerShellSingleQuoted(h.release.ConfiguredVersion())))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, out)
}

func (h *DownloadHandler) handleLatest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	manifest, err := h.release.ResolveLatestManifest(r.Context())
	if err != nil {
		status := http.StatusBadGateway
		var re *ReleaseError
		if errors.As(err, &re) {
			status = re.StatusCode
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, manifest)
}

func (h *DownloadHandler) handleReleaseAsset(w http.ResponseWriter, r *http.Request) {
	ver := r.PathValue("version")
	asset := r.PathValue("asset")
	res, err := h.release.EnsureReleaseAsset(r.Context(), ver, asset)
	if err != nil {
		status := http.StatusBadGateway
		var re *ReleaseError
		if errors.As(err, &re) {
			status = re.StatusCode
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", res.ContentType)
	if res.Immutable {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFile(w, r, res.FilePath)
}
