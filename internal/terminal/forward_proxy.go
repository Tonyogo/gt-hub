package terminal

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
)

type ForwardProxyRateLimiter interface {
	IsRateLimited(ip string) (limited bool, retryAfterSec int)
	RecordFailure(ip string)
	Clear(ip string)
}

func stripIPv6Zone(addr string) string {
	if idx := strings.IndexByte(addr, '%'); idx != -1 {
		return addr[:idx]
	}
	return addr
}

func normalizeRemoteAddress(remoteAddr string) string {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return ""
	}
	// Strip host:port if present (both ipv4:port and [ipv6]:port)
	if strings.HasPrefix(trimmed, "[") {
		if h, _, err := net.SplitHostPort(trimmed); err == nil {
			trimmed = h
		} else if end := strings.IndexByte(trimmed, ']'); end != -1 {
			trimmed = trimmed[1:end]
		}
	} else {
		// Distinguish bare IPv6 (multiple colons) from ipv4:port (single colon)
		firstColon := strings.IndexByte(trimmed, ':')
		lastColon := strings.LastIndexByte(trimmed, ':')
		if firstColon != -1 && firstColon == lastColon {
			trimmed = trimmed[:firstColon]
		}
	}

	addr := stripIPv6Zone(strings.TrimSpace(trimmed))
	if len(addr) >= 7 && strings.EqualFold(addr[:7], "::ffff:") {
		addr = addr[7:]
	}
	return strings.ToLower(addr)
}

func IsLanClientAddress(remoteAddr string) bool {
	addr := normalizeRemoteAddress(remoteAddr)
	if addr == "" {
		return false
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		a, b := v4[0], v4[1]
		if a == 127 {
			return true // 127.0.0.0/8 loopback
		}
		if a == 10 {
			return true // 10.0.0.0/8 RFC 1918
		}
		if a == 172 && b >= 16 && b <= 31 {
			return true // 172.16.0.0/12 RFC 1918
		}
		if a == 192 && b == 168 {
			return true // 192.168.0.0/16 RFC 1918
		}
		if a == 169 && b == 254 {
			return true // 169.254.0.0/16 link-local
		}
		if a == 100 && b >= 64 && b <= 127 {
			return true // 100.64.0.0/10 CGNAT / Tailscale
		}
		return false
	}

	ip16 := ip.To16()
	if ip16 == nil {
		return false
	}
	if ip16.IsLoopback() {
		return true
	}
	// fc00::/7 Unique Local Address (first byte 0xfc or 0xfd)
	if ip16[0] == 0xfc || ip16[0] == 0xfd {
		return true
	}
	// fe80::/10 Link-Local (first 10 bits = 1111 1110 10xx xxxx)
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0x80 {
		return true
	}
	return false
}

func ParseProxyAuthorization(headerValue string) (username, password string, ok bool) {
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) < 6 || !strings.EqualFold(trimmed[:5], "Basic") {
		return "", "", false
	}
	rest := strings.TrimSpace(trimmed[5:])
	if rest == "" || strings.ContainsAny(rest, " \t\r\n") {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(rest)
	if err != nil || len(decoded) == 0 {
		return "", "", false
	}
	text := string(decoded)
	colonIdx := strings.IndexByte(text, ':')
	var rawUser string
	if colonIdx == -1 {
		rawUser = text
	} else {
		rawUser = text[:colonIdx]
		password = text[colonIdx+1:]
	}
	username = strings.TrimSpace(rawUser)
	if username == "" {
		return "", "", false
	}
	return username, password, true
}

func ParseConnectTarget(rawTarget string) (host string, port int, ok bool) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", 0, false
	}
	port = 443
	if strings.HasPrefix(trimmed, "[") {
		end := strings.IndexByte(trimmed, ']')
		if end == -1 {
			return "", 0, false
		}
		host = strings.TrimSpace(trimmed[1:end])
		if host == "" || net.ParseIP(stripIPv6Zone(host)) == nil {
			return "", 0, false
		}
		rem := trimmed[end+1:]
		if rem != "" {
			if !strings.HasPrefix(rem, ":") {
				return "", 0, false
			}
			p, err := strconv.Atoi(rem[1:])
			if err != nil || p < 1 || p > 65535 {
				return "", 0, false
			}
			port = p
		}
		return host, port, true
	}

	firstColon := strings.IndexByte(trimmed, ':')
	if firstColon != -1 {
		lastColon := strings.LastIndexByte(trimmed, ':')
		if firstColon != lastColon {
			return "", 0, false
		}
		host = trimmed[:firstColon]
		portStr := trimmed[firstColon+1:]
		if portStr == "" {
			return "", 0, false
		}
		for i := 0; i < len(portStr); i++ {
			if portStr[i] < '0' || portStr[i] > '9' {
				return "", 0, false
			}
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", 0, false
		}
		port = p
	} else {
		host = trimmed
	}

	if host == "" || strings.ContainsAny(host, "/?#@[]\\:\t\r\n ") {
		return "", 0, false
	}
	return host, port, true
}

func isForwardHTTPRequest(r *http.Request) bool {
	if r == nil || r.Method == http.MethodConnect {
		return false
	}
	if r.URL != nil {
		s := strings.ToLower(r.URL.Scheme)
		if s == "http" || s == "https" {
			return true
		}
	}
	uri := strings.ToLower(r.RequestURI)
	return strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")
}

type forwardProxyAuthOutcome struct {
	ok                  bool
	canonicalHostID     string
	status              int
	errMsg              string
	retryAfterSec       int
	sendProxyAuthHeader bool
}

type HTTPForwardProxy struct {
	enabled        bool
	lanNoAuth      bool
	secretKey      string
	hm             *HostManager
	pb             *ProxyBridge
	rateLimiter    ForwardProxyRateLimiter
	connectTimeout time.Duration

	mu          sync.Mutex
	connectConn map[net.Conn]struct{}
}

func NewHTTPForwardProxy(enabled, lanNoAuth bool, secretKey string, hm *HostManager, pb *ProxyBridge) *HTTPForwardProxy {
	return &HTTPForwardProxy{
		enabled:        enabled,
		lanNoAuth:      lanNoAuth,
		secretKey:      secretKey,
		hm:             hm,
		pb:             pb,
		connectTimeout: 15 * time.Second,
		connectConn:    make(map[net.Conn]struct{}),
	}
}

func (fp *HTTPForwardProxy) SetRateLimiter(rl ForwardProxyRateLimiter) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	fp.rateLimiter = rl
}

func (fp *HTTPForwardProxy) ActiveConnectCount() int {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return len(fp.connectConn)
}

func (fp *HTTPForwardProxy) CloseAll() {
	fp.mu.Lock()
	conns := make([]net.Conn, 0, len(fp.connectConn))
	for c := range fp.connectConn {
		conns = append(conns, c)
	}
	fp.connectConn = make(map[net.Conn]struct{})
	fp.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

func (fp *HTTPForwardProxy) authenticate(r *http.Request) forwardProxyAuthOutcome {
	username, password, ok := ParseProxyAuthorization(r.Header.Get("Proxy-Authorization"))
	if !ok {
		return forwardProxyAuthOutcome{
			status:              http.StatusProxyAuthRequired,
			errMsg:              "Proxy authentication required",
			sendProxyAuthHeader: true,
		}
	}

	isLan := IsLanClientAddress(r.RemoteAddr)
	clientIP := normalizeRemoteAddress(r.RemoteAddr)
	if clientIP == "" {
		clientIP = "unknown"
	}

	fp.mu.Lock()
	rl := fp.rateLimiter
	fp.mu.Unlock()

	skipPassword := fp.lanNoAuth && isLan
	if !skipPassword {
		if rl != nil {
			if limited, retryAfter := rl.IsRateLimited(clientIP); limited {
				return forwardProxyAuthOutcome{
					status:        http.StatusTooManyRequests,
					errMsg:        fmt.Sprintf("Too many failed proxy authentication attempts. Retry after %ds.", retryAfter),
					retryAfterSec: retryAfter,
				}
			}
		}
		if fp.secretKey != "" && !security.SafeCompareSecret(password, fp.secretKey) {
			if rl != nil {
				rl.RecordFailure(clientIP)
			}
			return forwardProxyAuthOutcome{
				status:              http.StatusProxyAuthRequired,
				errMsg:              "Invalid proxy credentials",
				sendProxyAuthHeader: true,
			}
		}
		if rl != nil {
			rl.Clear(clientIP)
		}
	}

	canonicalHostID := fp.hm.ResolveCanonicalHostID(username)
	if canonicalHostID == "" {
		if decoded, err := url.PathUnescape(username); err == nil {
			decoded = strings.TrimSpace(decoded)
			if decoded != "" && decoded != username {
				canonicalHostID = fp.hm.ResolveCanonicalHostID(decoded)
			}
		}
	}
	if canonicalHostID == "" {
		return forwardProxyAuthOutcome{
			status: http.StatusNotFound,
			errMsg: fmt.Sprintf("Host '%s' not found", username),
		}
	}
	host := fp.hm.GetHost(canonicalHostID)
	agentPeer := fp.hm.GetAgentPeer(canonicalHostID)
	if host == nil {
		return forwardProxyAuthOutcome{
			status: http.StatusNotFound,
			errMsg: fmt.Sprintf("Host '%s' not found", username),
		}
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return forwardProxyAuthOutcome{
			status: http.StatusBadGateway,
			errMsg: fmt.Sprintf("Agent '%s' is offline", username),
		}
	}

	return forwardProxyAuthOutcome{
		ok:              true,
		canonicalHostID: canonicalHostID,
	}
}

func (fp *HTTPForwardProxy) WrapHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			fp.handleConnect(w, r)
			return
		}
		if isForwardHTTPRequest(r) {
			fp.handleForwardHTTP(w, r)
			return
		}
		if inner != nil {
			inner.ServeHTTP(w, r)
		}
	})
}

func writeRawConnectError(conn net.Conn, status int, extra map[string]string) {
	if conn == nil {
		return
	}
	reason := http.StatusText(status)
	if reason == "" {
		reason = "Bad Gateway"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", status, reason)
	for k, v := range extra {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("Connection: close\r\n\r\n")
	_, _ = io.WriteString(conn, b.String())
	_ = conn.Close()
}

func (fp *HTTPForwardProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !fp.enabled {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	rawTarget := r.RequestURI
	if rawTarget == "" && r.URL != nil {
		rawTarget = r.URL.Host
		if rawTarget == "" {
			rawTarget = r.URL.Path
		}
	}
	if rawTarget == "" {
		rawTarget = r.Host
	}

	targetHost, targetPort, ok := ParseConnectTarget(rawTarget)
	if !ok {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	auth := fp.authenticate(r)
	if !auth.ok {
		if auth.sendProxyAuthHeader {
			w.Header().Set("Proxy-Authenticate", `Basic realm="gt-hub"`)
		}
		if auth.status == http.StatusTooManyRequests && auth.retryAfterSec > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(auth.retryAfterSec))
		}
		w.WriteHeader(auth.status)
		return
	}

	rc := http.NewResponseController(w)
	conn, rw, err := rc.Hijack()
	if err != nil {
		http.Error(w, "CONNECT hijack unsupported", http.StatusBadGateway)
		return
	}

	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(10 * time.Second)
	}

	fp.mu.Lock()
	fp.connectConn[conn] = struct{}{}
	fp.mu.Unlock()

	var headBytes []byte
	if rw != nil && rw.Reader != nil && rw.Reader.Buffered() > 0 {
		n := rw.Reader.Buffered()
		headBytes = make([]byte, n)
		_, _ = io.ReadFull(rw.Reader, headBytes)
	}

	connectedCh := make(chan struct{})
	closedBeforeConnect := make(chan struct{})
	closedCh := make(chan struct{})
	var connectOnce sync.Once
	var cleanOnce sync.Once
	var handleMu sync.Mutex
	var handle *LocalTCPStreamHandle
	var cleaned bool

	var clientWriter *protocol.AsyncWriter
	var cleanup func(closeSock bool)
	cleanup = func(closeSock bool) {
		cleanOnce.Do(func() {
			close(closedCh)
			fp.mu.Lock()
			delete(fp.connectConn, conn)
			fp.mu.Unlock()
			handleMu.Lock()
			cleaned = true
			h := handle
			handleMu.Unlock()
			if clientWriter != nil {
				clientWriter.Close(false)
			}
			if h != nil {
				h.Close()
			}
			if closeSock {
				_ = conn.Close()
			}
		})
	}
	clientWriter = protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes: protocol.DefaultStreamQueueMaxBytes,
		WriteFn: func(frame protocol.AsyncFrame) error {
			_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			_, err := conn.Write(frame.Data)
			return err
		},
		OnAbort: func() {
			_ = conn.Close()
		},
		OnError: func(error) {
			cleanup(true)
		},
	})

	var established bool
	var estMu sync.Mutex

	h, openStatus, openErr := fp.pb.OpenLocalTCPStream(auth.canonicalHostID, targetHost, targetPort, TCPStreamConsumer{
		OnConnected: func() {
			connectOnce.Do(func() {
				estMu.Lock()
				established = true
				estMu.Unlock()
				close(connectedCh)
			})
		},
		OnData: func(payload []byte) {
			if len(payload) == 0 {
				return
			}
			if !clientWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: payload}) {
				cleanup(true)
			}
		},
		OnClose: func(errMsg, code string) {
			estMu.Lock()
			wasEst := established
			estMu.Unlock()
			if !wasEst {
				status := http.StatusBadGateway
				if code == "ETIMEDOUT" {
					status = http.StatusGatewayTimeout
				} else if code == "EACCES" {
					status = http.StatusForbidden
				}
				select {
				case <-closedBeforeConnect:
				default:
					close(closedBeforeConnect)
				}
				writeRawConnectError(conn, status, nil)
				cleanup(false)
				return
			}
			cleanup(true)
		},
	})
	if openErr != nil {
		writeRawConnectError(conn, openStatus, nil)
		cleanup(false)
		return
	}
	handleMu.Lock()
	handle = h
	alreadyCleaned := cleaned
	handleMu.Unlock()
	if alreadyCleaned {
		h.Close()
		return
	}

	timer := time.NewTimer(fp.connectTimeout)
	select {
	case <-connectedCh:
		timer.Stop()
	case <-closedBeforeConnect:
		timer.Stop()
		return
	case <-timer.C:
		writeRawConnectError(conn, http.StatusGatewayTimeout, nil)
		cleanup(false)
		return
	}

	if !clientWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: []byte("HTTP/1.1 200 Connection Established\r\n\r\n")}) {
		cleanup(true)
		return
	}

	if len(headBytes) > 0 {
		if accepted, _ := handle.WriteStatus(headBytes); !accepted {
			cleanup(true)
			return
		}
	}

	go func(c net.Conn, sHandle *LocalTCPStreamHandle) {
		defer cleanup(true)
		br := bufio.NewReaderSize(c, 32*1024)
		buf := make([]byte, 32*1024)
		var bpTimer *time.Timer
		defer func() {
			if bpTimer != nil {
				bpTimer.Stop()
			}
		}()
		for {
			n, rErr := br.Read(buf)
			if n > 0 {
				accepted, highWater := sHandle.WriteStatus(buf[:n])
				if !accepted {
					return
				}
				if highWater {
					for sHandle.GetBufferedAmount() >= 128*1024 {
						if !sHandle.IsOpen() {
							return
						}
						if bpTimer == nil {
							bpTimer = time.NewTimer(10 * time.Millisecond)
						} else {
							bpTimer.Reset(10 * time.Millisecond)
						}
						select {
						case <-closedCh:
							return
						case <-bpTimer.C:
						}
					}
				}
			}
			if rErr != nil {
				return
			}
		}
	}(conn, handle)
}

func (fp *HTTPForwardProxy) handleForwardHTTP(w http.ResponseWriter, r *http.Request) {
	if !fp.enabled {
		writeProxyJSON(w, http.StatusBadRequest, map[string]any{"error": "HTTP forward proxy is disabled"})
		return
	}

	rawURL := r.RequestURI
	if rawURL == "" || !strings.Contains(rawURL, "://") {
		rawURL = r.URL.String()
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || parsedURL.Host == "" {
		writeProxyJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid forward proxy target URL"})
		return
	}
	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "http" && scheme != "https" {
		writeProxyJSON(w, http.StatusBadRequest, map[string]any{"error": "Forward proxy target URL must use http: or https:"})
		return
	}

	auth := fp.authenticate(r)
	if !auth.ok {
		if auth.sendProxyAuthHeader {
			w.Header().Set("Proxy-Authenticate", `Basic realm="gt-hub"`)
		}
		if auth.status == http.StatusTooManyRequests && auth.retryAfterSec > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(auth.retryAfterSec))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(auth.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": auth.errMsg})
		return
	}

	fp.pb.HandleHTTPProxyRequest(w, r, HTTPProxyOpts{
		HostID:                auth.canonicalHostID,
		TargetURL:             parsedURL.String(),
		PreserveCustomHeaders: true,
		HubSecretKey:          fp.secretKey,
	})
}
