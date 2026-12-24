package terminal

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type CallbackConfig struct {
	URL            string            `json:"url"`
	Method         string            `json:"method"`
	Headers        map[string]string `json:"headers"`
	Secret         string            `json:"secret,omitempty"`
	TimeoutMs      int               `json:"timeoutMs"`
	MaxRetries     int               `json:"maxRetries"`
	MaxOutputBytes int               `json:"maxOutputBytes"`
	Context        any               `json:"context"`
}

type HostSnapshot struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	IP       string `json:"ip"`
	Platform string `json:"platform"`
}

type ExecCallbackPayload struct {
	Event     string               `json:"event"`
	Timestamp int64                `json:"timestamp"`
	TaskID    string               `json:"taskId"`
	Host      HostSnapshot         `json:"host"`
	Execution ExecCallbackExecInfo `json:"execution"`
	Context   any                  `json:"context"`
}

type ExecCallbackExecInfo struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	Status     string `json:"status"`
	Success    bool   `json:"success"`
	ExitCode   *int   `json:"exitCode"`
	StartTime  int64  `json:"startTime"`
	EndTime    int64  `json:"endTime"`
	DurationMs int64  `json:"durationMs"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Output     string `json:"output"`
	TotalBytes int64  `json:"totalBytes"`
	Truncated  bool   `json:"truncated"`
}

func checkIPv4Blocked(ip net.IP, blockPrivate bool) string {
	v4 := ip.To4()
	if v4 == nil {
		return "Invalid IPv4 address"
	}
	a, b := v4[0], v4[1]
	if a == 169 && b == 254 {
		return fmt.Sprintf("Link-local/metadata IP (%s) is not allowed", v4.String())
	}
	if a == 0 {
		return fmt.Sprintf("Current network IP (%s) is not allowed", v4.String())
	}
	if blockPrivate {
		if a == 127 {
			return fmt.Sprintf("Loopback IP (%s) is blocked by private IP policy", v4.String())
		}
		if a == 10 || (a == 172 && b >= 16 && b <= 31) || (a == 192 && b == 168) {
			return fmt.Sprintf("Private IP (%s) is blocked by private IP policy", v4.String())
		}
	}
	return ""
}

func checkIPv6Blocked(ip net.IP, blockPrivate bool) string {
	v16 := ip.To16()
	if v16 == nil {
		return "Invalid IPv6 address"
	}
	if v4 := ip.To4(); v4 != nil {
		return checkIPv4Blocked(v4, blockPrivate)
	}
	if ip.IsUnspecified() {
		return fmt.Sprintf("Unspecified IPv6 (%s) is not allowed", ip.String())
	}
	// AWS IPv6 metadata: fd00:ec2::254
	if v16[0] == 0xfd && v16[1] == 0x00 && v16[2] == 0x0e && v16[3] == 0xc2 &&
		v16[4] == 0 && v16[5] == 0 && v16[6] == 0 && v16[7] == 0 &&
		v16[8] == 0 && v16[9] == 0 && v16[10] == 0 && v16[11] == 0 &&
		v16[12] == 0 && v16[13] == 0 && v16[14] == 0x02 && v16[15] == 0x54 {
		return fmt.Sprintf("Cloud metadata IPv6 (%s) is not allowed", ip.String())
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Sprintf("Link-local IPv6 (%s) is not allowed", ip.String())
	}
	if blockPrivate {
		if ip.IsLoopback() {
			return fmt.Sprintf("Loopback IPv6 (%s) is blocked by private IP policy", ip.String())
		}
		if (v16[0] & 0xfe) == 0xfc {
			return fmt.Sprintf("Unique local IPv6 (%s) is blocked by private IP policy", ip.String())
		}
	}
	return ""
}

func IsBlockedCallbackHost(hostname string, blockPrivate bool) string {
	raw := strings.TrimSpace(hostname)
	raw = strings.TrimPrefix(raw, "[")
	raw = strings.TrimSuffix(raw, "]")
	if idx := strings.IndexByte(raw, '%'); idx != -1 {
		raw = raw[:idx]
	}
	raw = strings.TrimRight(raw, ".")
	raw = strings.ToLower(raw)
	if raw == "" {
		return "Empty or invalid host"
	}

	if raw == "metadata.google.internal" ||
		raw == "metadata.goog" ||
		raw == "instance-data" ||
		strings.HasSuffix(raw, ".metadata.google.internal") ||
		strings.HasSuffix(raw, ".metadata.goog") {
		return fmt.Sprintf("Cloud metadata hostname (%s) is not allowed", raw)
	}

	if raw == "localhost" || strings.HasSuffix(raw, ".localhost") {
		if blockPrivate {
			return fmt.Sprintf("Localhost (%s) is blocked by private IP policy", raw)
		}
		return ""
	}

	if ip := net.ParseIP(raw); ip != nil {
		if v4 := ip.To4(); v4 != nil && !strings.Contains(raw, ":") {
			return checkIPv4Blocked(v4, blockPrivate)
		}
		return checkIPv6Blocked(ip, blockPrivate)
	}
	return ""
}

func isProtectedHeader(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	return lower == "content-type" ||
		lower == "content-length" ||
		lower == "user-agent" ||
		lower == "host" ||
		lower == "connection" ||
		strings.HasPrefix(lower, "x-gt-")
}

func ValidateCallbackConfig(raw map[string]any) (CallbackConfig, error) {
	if raw == nil {
		return CallbackConfig{}, fmt.Errorf("Callback config must be an object")
	}
	rawURL, ok := raw["url"].(string)
	if !ok || strings.TrimSpace(rawURL) == "" {
		return CallbackConfig{}, fmt.Errorf(`Field "callback.url" must be a non-empty string`)
	}
	trimmedURL := strings.TrimSpace(rawURL)
	parsed, err := url.Parse(trimmedURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return CallbackConfig{}, fmt.Errorf(`Field "callback.url" must be a valid URL`)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return CallbackConfig{}, fmt.Errorf(`Field "callback.url" must use http or https protocol`)
	}

	blockPrivate := os.Getenv("GT_WEBHOOK_BLOCK_PRIVATE_IP") == "true"
	if reason := IsBlockedCallbackHost(parsed.Hostname(), blockPrivate); reason != "" {
		return CallbackConfig{}, fmt.Errorf(`Field "callback.url" targets a blocked host: %s`, reason)
	}

	method := "POST"
	if rawMethod, exists := raw["method"]; exists && rawMethod != nil {
		m := strings.ToUpper(strings.TrimSpace(fmt.Sprint(rawMethod)))
		if m != "POST" && m != "PUT" {
			return CallbackConfig{}, fmt.Errorf(`Field "callback.method" must be either POST or PUT`)
		}
		method = m
	}

	headers := map[string]string{}
	if rawHdrs, exists := raw["headers"]; exists && rawHdrs != nil {
		hdrMap, ok := rawHdrs.(map[string]any)
		if !ok {
			return CallbackConfig{}, fmt.Errorf(`Field "callback.headers" must be a key-value object`)
		}
		for k, v := range hdrMap {
			if !isProtectedHeader(k) && v != nil {
				headers[k] = fmt.Sprint(v)
			}
		}
	}

	secret, _ := raw["secret"].(string)

	timeoutMs := 10000
	if v, ok := numVal(raw["timeoutMs"]); ok {
		if v < 1000 {
			v = 1000
		} else if v > 30000 {
			v = 30000
		}
		timeoutMs = int(v)
	}

	maxRetries := 3
	if v, ok := numVal(raw["maxRetries"]); ok {
		if v < 0 {
			v = 0
		} else if v > 5 {
			v = 5
		}
		maxRetries = int(v)
	}

	maxOutputBytes := 65536
	if v, ok := numVal(raw["maxOutputBytes"]); ok {
		if v < 1024 {
			v = 1024
		} else if v > 1048576 {
			v = 1048576
		}
		maxOutputBytes = int(v)
	}

	return CallbackConfig{
		URL:            trimmedURL,
		Method:         method,
		Headers:        headers,
		Secret:         secret,
		TimeoutMs:      timeoutMs,
		MaxRetries:     maxRetries,
		MaxOutputBytes: maxOutputBytes,
		Context:        raw["context"],
	}, nil
}

func numVal(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func truncateUTF8Tail(text string, maxBytes int) (string, bool) {
	if len(text) <= maxBytes {
		return text, false
	}
	start := len(text) - maxBytes
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:], true
}

type pendingCallbackEntry struct {
	taskID       string
	hostID       string
	command      string
	cwd          string
	startTime    int64
	callback     CallbackConfig
	hostSnapshot HostSnapshot
	ttlTimer     *time.Timer
}

type ExecCallbackService struct {
	hm            *HostManager
	logs          *LogService
	retryDelaysMs []int
	httpClient    *http.Client

	mu      sync.Mutex
	pending map[string]*pendingCallbackEntry
}

func NewExecCallbackService(hm *HostManager) *ExecCallbackService {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			blockPrivate := os.Getenv("GT_WEBHOOK_BLOCK_PRIVATE_IP") == "true"
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("Webhook host resolved to no IP addresses: %s", host)
			}
			for _, ip := range ips {
				if reason := IsBlockedCallbackHost(ip.IP.String(), blockPrivate); reason != "" {
					return nil, fmt.Errorf("Webhook host resolved to blocked IP (%s): %s", ip.IP.String(), reason)
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &ExecCallbackService{
		hm:            hm,
		retryDelaysMs: []int{1000, 5000, 15000, 30000, 60000},
		httpClient: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		pending: make(map[string]*pendingCallbackEntry),
	}
}

func (s *ExecCallbackService) logger() *LogService {
	s.mu.Lock()
	ls := s.logs
	s.mu.Unlock()
	return ls
}

func (s *ExecCallbackService) SetLogService(ls *LogService) {
	s.mu.Lock()
	s.logs = ls
	s.mu.Unlock()
}

func (s *ExecCallbackService) RegisterCallback(taskID, hostID, command, cwd string, startTime int64, taskTimeoutMs int, cb CallbackConfig) {
	if taskID == "" || hostID == "" {
		return
	}
	var snapshot HostSnapshot
	if s.hm != nil {
		if h := s.hm.GetHost(hostID); h != nil {
			snapshot = HostSnapshot{
				ID:       h.ID,
				Name:     h.Name,
				Hostname: h.Hostname,
				IP:       h.IP,
				Platform: h.Platform,
			}
		}
	}
	if snapshot.ID == "" {
		snapshot = HostSnapshot{
			ID:       hostID,
			Name:     hostID,
			Hostname: hostID,
			IP:       "0.0.0.0",
			Platform: "unknown",
		}
	}
	if startTime == 0 {
		startTime = time.Now().UnixMilli()
	}
	if taskTimeoutMs <= 0 {
		taskTimeoutMs = 300000
	}
	ttl := time.Duration(taskTimeoutMs+120000) * time.Millisecond

	s.mu.Lock()
	if old := s.pending[taskID]; old != nil && old.ttlTimer != nil {
		old.ttlTimer.Stop()
	}
	entry := &pendingCallbackEntry{
		taskID:       taskID,
		hostID:       hostID,
		command:      command,
		cwd:          cwd,
		startTime:    startTime,
		callback:     cb,
		hostSnapshot: snapshot,
	}
	entry.ttlTimer = time.AfterFunc(ttl, func() {
		s.mu.Lock()
		if cur := s.pending[taskID]; cur == entry {
			delete(s.pending, taskID)
		}
		s.mu.Unlock()
	})
	s.pending[taskID] = entry
	s.mu.Unlock()
}

func (s *ExecCallbackService) ClearAll() {
	s.mu.Lock()
	for _, entry := range s.pending {
		if entry.ttlTimer != nil {
			entry.ttlTimer.Stop()
		}
	}
	s.pending = make(map[string]*pendingCallbackEntry)
	s.mu.Unlock()
}

func (s *ExecCallbackService) HandleTaskFinished(hostID string, event map[string]any) bool {
	if event == nil {
		return false
	}
	taskID, _ := event["taskId"].(string)
	if taskID == "" {
		return false
	}

	s.mu.Lock()
	entry := s.pending[taskID]
	if entry != nil {
		delete(s.pending, taskID)
		if entry.ttlTimer != nil {
			entry.ttlTimer.Stop()
		}
	}
	hm := s.hm
	s.mu.Unlock()

	if entry == nil {
		return false
	}

	snapshot := entry.hostSnapshot
	if hm != nil {
		if cur := hm.GetHost(hostID); cur != nil {
			snapshot = HostSnapshot{
				ID:       cur.ID,
				Name:     cur.Name,
				Hostname: cur.Hostname,
				IP:       cur.IP,
				Platform: cur.Platform,
			}
		}
	}

	maxB := entry.callback.MaxOutputBytes
	stdoutRaw, _ := event["stdout"].(string)
	stderrRaw, _ := event["stderr"].(string)
	outputRaw, _ := event["output"].(string)
	stdout, t1 := truncateUTF8Tail(stdoutRaw, maxB)
	stderr, t2 := truncateUTF8Tail(stderrRaw, maxB)
	output, t3 := truncateUTF8Tail(outputRaw, maxB)

	var exitCodePtr *int
	if v, ok := numVal(event["exitCode"]); ok {
		ec := int(v)
		exitCodePtr = &ec
	}
	status, _ := event["status"].(string)
	if status == "" {
		if exitCodePtr != nil && *exitCodePtr == 0 {
			status = "completed"
		} else {
			status = "failed"
		}
	}
	success := status == "completed" && exitCodePtr != nil && *exitCodePtr == 0

	startTime := entry.startTime
	if v, ok := numVal(event["startTime"]); ok && v > 0 {
		startTime = int64(v)
	}
	endTime := time.Now().UnixMilli()
	if v, ok := numVal(event["endTime"]); ok && v > 0 {
		endTime = int64(v)
	}
	durationMs := endTime - startTime
	if durationMs < 0 {
		durationMs = 0
	}
	if v, ok := numVal(event["durationMs"]); ok {
		durationMs = int64(v)
	}
	totalBytes := int64(len(outputRaw))
	if v, ok := numVal(event["totalBytes"]); ok {
		totalBytes = int64(v)
	}
	cmdStr, _ := event["command"].(string)
	if cmdStr == "" {
		cmdStr = entry.command
	}
	cwdStr, _ := event["cwd"].(string)
	if cwdStr == "" {
		cwdStr = entry.cwd
	}

	payload := ExecCallbackPayload{
		Event:     "exec.finished",
		Timestamp: time.Now().UnixMilli(),
		TaskID:    entry.taskID,
		Host:      snapshot,
		Execution: ExecCallbackExecInfo{
			Command:    cmdStr,
			Cwd:        cwdStr,
			Status:     status,
			Success:    success,
			ExitCode:   exitCodePtr,
			StartTime:  startTime,
			EndTime:    endTime,
			DurationMs: durationMs,
			Stdout:     stdout,
			Stderr:     stderr,
			Output:     output,
			TotalBytes: totalBytes,
			Truncated:  t1 || t2 || t3,
		},
		Context: entry.callback.Context,
	}

	go s.deliverWithRetry(entry, payload)
	return true
}

func (s *ExecCallbackService) deliverWithRetry(entry *pendingCallbackEntry, payload ExecCallbackPayload) {
	maxAttempts := 1 + entry.callback.MaxRetries
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		payload.Timestamp = time.Now().UnixMilli()
		rawBody, _ := json.Marshal(payload)

		reqCtx, cancel := context.WithTimeout(context.Background(), time.Duration(entry.callback.TimeoutMs)*time.Millisecond)
		req, err := http.NewRequestWithContext(reqCtx, entry.callback.Method, entry.callback.URL, bytes.NewReader(rawBody))
		if err != nil {
			cancel()
			return
		}
		for k, v := range entry.callback.Headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", "gt-hub-webhook/1.0")
		req.Header.Set("X-Gt-Event", "exec.finished")
		req.Header.Set("X-Gt-Task-Id", entry.taskID)
		req.Header.Set("X-Gt-Timestamp", strconv.FormatInt(payload.Timestamp, 10))
		req.Header.Set("X-Gt-Delivery-Attempt", strconv.Itoa(attempt))

		if entry.callback.Secret != "" {
			mac := hmac.New(sha256.New, []byte(entry.callback.Secret))
			_, _ = mac.Write([]byte(strconv.FormatInt(payload.Timestamp, 10) + "."))
			_, _ = mac.Write(rawBody)
			req.Header.Set("X-Gt-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}

		resp, reqErr := s.httpClient.Do(req)
		var statusCode int
		if resp != nil {
			statusCode = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		cancel()

		if reqErr == nil && statusCode >= 200 && statusCode < 300 {
			if ls := s.logger(); ls != nil {
				ls.AddLog("info", fmt.Sprintf("[ExecCallback] Webhook delivered for task %s to %s (status: %d, attempt: %d)", entry.taskID, entry.callback.URL, statusCode, attempt))
			}
			return
		}

		if statusCode >= 400 && statusCode < 500 && statusCode != 408 && statusCode != 429 {
			if ls := s.logger(); ls != nil {
				ls.AddLog("error", fmt.Sprintf("[ExecCallback] Webhook delivery client error %d for task %s to %s (no retry)", statusCode, entry.taskID, entry.callback.URL))
			}
			return
		}

		if attempt >= maxAttempts {
			if ls := s.logger(); ls != nil {
				ls.AddLog("error", fmt.Sprintf("[ExecCallback] Webhook delivery failed after %d attempts for task %s to %s", attempt, entry.taskID, entry.callback.URL))
			}
			return
		}

		delayMs := s.retryDelaysMs[len(s.retryDelaysMs)-1]
		if attempt-1 < len(s.retryDelaysMs) {
			delayMs = s.retryDelaysMs[attempt-1]
		}
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}
}
