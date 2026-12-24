package agent

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

const (
	DefaultMaxConcurrentProxy = 128
	maxProxyChunkBytes        = 32 * 1024
)

var defaultProbeTargets = []string{
	"https://1.1.1.1/cdn-cgi/trace",
	"https://api.github.com",
	"https://www.google.com/generate_204",
	"https://registry.npmjs.org/-/ping",
}

type ListeningPortInfo struct {
	Port    int    `json:"port"`
	Address string `json:"address"`
	PID     int    `json:"pid,omitempty"`
	Process string `json:"process,omitempty"`
}

type TargetProbeResult struct {
	URL        string `json:"url"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"statusCode,omitempty"`
	LatencyMs  int64  `json:"latencyMs"`
	Error      string `json:"error,omitempty"`
}

func ParseProcNetTCP(content string, isIPv6 bool) []ListeningPortInfo {
	lines := strings.Split(content, "\n")
	var results []ListeningPortInfo
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 4 {
			continue
		}
		if !strings.EqualFold(parts[3], "0A") {
			continue
		}
		localAddr := parts[1]
		lastColon := strings.LastIndexByte(localAddr, ':')
		if lastColon == -1 {
			continue
		}
		hexIP := localAddr[:lastColon]
		hexPort := localAddr[lastColon+1:]
		port64, err := strconv.ParseInt(hexPort, 16, 32)
		if err != nil || port64 < 1 || port64 > 65535 {
			continue
		}

		address := "0.0.0.0"
		if isIPv6 || len(hexIP) == 32 {
			if strings.Trim(hexIP, "0") == "" {
				address = "::"
			} else if len(hexIP) == 32 {
				var buf [16]byte
				for j := 0; j < 4; j++ {
					w, _ := strconv.ParseUint(hexIP[j*8:(j+1)*8], 16, 32)
					binary.LittleEndian.PutUint32(buf[j*4:(j+1)*4], uint32(w))
				}
				ip := net.IP(buf[:])
				if v4 := ip.To4(); v4 != nil {
					address = v4.String()
				} else {
					address = ip.String()
				}
			}
		} else if len(hexIP) == 8 {
			b, err := hex.DecodeString(hexIP)
			if err == nil && len(b) == 4 {
				address = fmt.Sprintf("%d.%d.%d.%d", b[3], b[2], b[1], b[0])
			}
		}

		results = append(results, ListeningPortInfo{
			Port:    int(port64),
			Address: address,
		})
	}
	return results
}

func deduplicateAndSortPorts(ports []ListeningPortInfo) []ListeningPortInfo {
	byPort := map[int]ListeningPortInfo{}
	score := func(p ListeningPortInfo) int {
		s := 0
		if p.Process != "" {
			s += 10
		}
		if p.PID > 0 {
			s += 5
		}
		if !strings.Contains(p.Address, ":") {
			s += 2
		}
		if p.Address == "127.0.0.1" {
			s++
		}
		return s
	}
	for _, item := range ports {
		if item.Port < 1 || item.Port > 65535 {
			continue
		}
		existing, exists := byPort[item.Port]
		if !exists {
			byPort[item.Port] = item
			continue
		}
		if score(item) > score(existing) {
			if item.Process == "" {
				item.Process = existing.Process
			}
			if item.PID == 0 {
				item.PID = existing.PID
			}
			byPort[item.Port] = item
		} else {
			if existing.Process == "" {
				existing.Process = item.Process
			}
			if existing.PID == 0 {
				existing.PID = item.PID
			}
			byPort[item.Port] = existing
		}
	}
	out := make([]ListeningPortInfo, 0, len(byPort))
	for _, p := range byPort {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

func ProbeOutboundTarget(ctx context.Context, targetURL string, timeout time.Duration) TargetProbeResult {
	start := time.Now()
	elapsedMs := func() int64 {
		ms := time.Since(start).Milliseconds()
		if ms < 1 {
			return 1
		}
		return ms
	}
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return TargetProbeResult{URL: targetURL, OK: false, LatencyMs: elapsedMs(), Error: fmt.Sprintf("Invalid URL: %v", err)}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return TargetProbeResult{URL: targetURL, OK: false, LatencyMs: elapsedMs(), Error: fmt.Sprintf("Unsupported protocol: %s:", parsed.Scheme)}
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return TargetProbeResult{URL: targetURL, OK: false, LatencyMs: elapsedMs(), Error: err.Error()}
	}
	req.Header.Set("User-Agent", "gt-agent-probe/1.0")
	req.Header.Set("Accept", "*/*")

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return TargetProbeResult{URL: targetURL, OK: false, LatencyMs: elapsedMs(), Error: err.Error()}
	}
	_ = resp.Body.Close()

	ok := resp.StatusCode >= 200 && resp.StatusCode < 400
	return TargetProbeResult{
		URL:        targetURL,
		OK:         ok,
		StatusCode: resp.StatusCode,
		LatencyMs:  elapsedMs(),
	}
}

type ProxyHandlerOptions struct {
	Enabled       bool
	MaxConcurrent int
	SendControl   func(map[string]any, string)
	SendBinary    func([]byte)
	OnActivity    func()
}

type httpProxyState struct {
	reqID       string
	cancel      context.CancelFunc
	pw          *io.PipeWriter
	reqWriter   *protocol.AsyncWriter
	resetIdle   func()
	isSpeedtest bool
	aborted     atomic.Bool
	paused      atomic.Bool
	resumeCh    chan struct{}
	recvBytes   atomic.Int64
	startTime   time.Time
}

type tcpProxyState struct {
	streamID          string
	mu                sync.Mutex
	conn              net.Conn
	writer            *protocol.AsyncWriter
	connecting        bool
	cancelDial        context.CancelFunc
	pendingWrites     [][]byte
	pendingWriteBytes int
	closed            atomic.Bool
}

const maxPendingTCPDialBytes = 1 * 1024 * 1024

type ProxyHandler struct {
	opts          ProxyHandlerOptions
	maxConcurrent int
	mu            sync.Mutex
	httpReqs      map[string]*httpProxyState
	tcpSockets    map[string]*tcpProxyState
	seedMu        sync.Mutex
	seedBuf       []byte
	seedCounter   uint32
	stdClient     *http.Client
	insecureClient *http.Client
}

func NewProxyHandler(opts ProxyHandlerOptions) *ProxyHandler {
	maxC := opts.MaxConcurrent
	if maxC <= 0 {
		maxC = DefaultMaxConcurrentProxy
	}
	seed := make([]byte, maxProxyChunkBytes)
	_, _ = rand.Read(seed)
	return &ProxyHandler{
		opts:          opts,
		maxConcurrent: maxC,
		httpReqs:      map[string]*httpProxyState{},
		tcpSockets:    map[string]*tcpProxyState{},
		seedBuf:       seed,
		stdClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		insecureClient: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (p *ProxyHandler) nextRandomChunk(size int) []byte {
	p.seedMu.Lock()
	p.seedCounter++
	v := binary.LittleEndian.Uint32(p.seedBuf[:4]) ^ p.seedCounter
	binary.LittleEndian.PutUint32(p.seedBuf[:4], v)
	out := make([]byte, size)
	copy(out, p.seedBuf[:size])
	p.seedMu.Unlock()
	return out
}

func (p *ProxyHandler) sendControl(msg map[string]any, id string) {
	if p.opts.SendControl != nil {
		p.opts.SendControl(msg, id)
	}
}

func (p *ProxyHandler) sendChunked(msgType byte, id string, payload []byte) {
	if p.opts.SendBinary == nil {
		return
	}
	safeID := protocol.ClampPacketID(id)
	if len(payload) <= maxProxyChunkBytes {
		if pkt, err := protocol.EncodeBinaryPacket(msgType, safeID, payload); err == nil {
			p.opts.SendBinary(pkt)
		}
		return
	}
	for off := 0; off < len(payload); off += maxProxyChunkBytes {
		end := off + maxProxyChunkBytes
		if end > len(payload) {
			end = len(payload)
		}
		if pkt, err := protocol.EncodeBinaryPacket(msgType, safeID, payload[off:end]); err == nil {
			p.opts.SendBinary(pkt)
		}
	}
}

func (p *ProxyHandler) ActiveCount() (httpCount, tcpCount int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.httpReqs), len(p.tcpSockets)
}

func (p *ProxyHandler) HandleControlMessage(msg map[string]any) bool {
	if msg == nil {
		return false
	}
	typ := strVal(msg, "type")
	switch typ {
	case "proxy_http_start":
		p.handleHTTPStart(msg)
		return true
	case "proxy_http_req_end":
		p.handleHTTPReqEnd(msg)
		return true
	case "proxy_http_abort":
		p.handleHTTPAbort(msg)
		return true
	case "proxy_http_pause":
		reqID := strVal(msg, "reqId")
		p.mu.Lock()
		st := p.httpReqs[reqID]
		p.mu.Unlock()
		if st != nil {
			st.paused.Store(true)
		}
		return true
	case "proxy_http_resume":
		reqID := strVal(msg, "reqId")
		p.mu.Lock()
		st := p.httpReqs[reqID]
		p.mu.Unlock()
		if st != nil {
			st.paused.Store(false)
			select {
			case st.resumeCh <- struct{}{}:
			default:
			}
		}
		return true
	case "proxy_tcp_connect":
		p.handleTCPConnect(msg)
		return true
	case "proxy_tcp_close":
		p.handleTCPClose(msg)
		return true
	case "proxy_list_ports":
		p.handleListPorts(msg)
		return true
	case "proxy_net_ping":
		p.handleNetPing(msg)
		return true
	case "proxy_net_probe":
		p.handleNetProbe(msg)
		return true
	default:
		return false
	}
}

func (p *ProxyHandler) HandleBinaryFrame(pkt protocol.BinaryPacket) bool {
	switch pkt.MsgType {
	case protocol.MsgProxyHTTPReqBody:
		p.mu.Lock()
		st := p.httpReqs[pkt.ID]
		p.mu.Unlock()
		if st != nil {
			if p.opts.OnActivity != nil {
				p.opts.OnActivity()
			}
			if st.resetIdle != nil {
				st.resetIdle()
			}
			if st.isSpeedtest {
				st.recvBytes.Add(int64(len(pkt.Payload)))
			} else if st.reqWriter != nil && len(pkt.Payload) > 0 {
				if !st.reqWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt.Payload}) {
					st.aborted.Store(true)
					st.reqWriter.Close(false)
					if st.cancel != nil {
						st.cancel()
					}
					p.mu.Lock()
					if p.httpReqs[pkt.ID] == st {
						delete(p.httpReqs, pkt.ID)
					}
					p.mu.Unlock()
					p.sendControl(map[string]any{
						"type":  "proxy_http_end",
						"reqId": pkt.ID,
						"error": "Request body buffer overflow",
						"code":  "ENOBUFS",
					}, pkt.ID)
				}
			}
		}
		return true

	case protocol.MsgProxyTCPData:
		p.mu.Lock()
		st := p.tcpSockets[pkt.ID]
		p.mu.Unlock()
		if st != nil && !st.closed.Load() {
			if p.opts.OnActivity != nil {
				p.opts.OnActivity()
			}
			if len(pkt.Payload) > 0 {
				st.mu.Lock()
				if st.closed.Load() {
					st.mu.Unlock()
					return true
				}
				if st.connecting {
					if st.pendingWriteBytes+len(pkt.Payload) > maxPendingTCPDialBytes {
						st.closed.Store(true)
						st.pendingWrites = nil
						st.pendingWriteBytes = 0
						cancelDial := st.cancelDial
						st.mu.Unlock()
						if cancelDial != nil {
							cancelDial()
						}
						p.mu.Lock()
						if p.tcpSockets[pkt.ID] == st {
							delete(p.tcpSockets, pkt.ID)
						}
						p.mu.Unlock()
						p.sendControl(map[string]any{
							"type":     "proxy_tcp_close",
							"streamId": pkt.ID,
							"error":    "TCP pre-connect buffer overflow",
							"code":     "ENOBUFS",
						}, pkt.ID)
						return true
					}
					cp := append([]byte(nil), pkt.Payload...)
					st.pendingWrites = append(st.pendingWrites, cp)
					st.pendingWriteBytes += len(cp)
					st.mu.Unlock()
					return true
				}
				w := st.writer
				conn := st.conn
				st.mu.Unlock()
				if w != nil && !w.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt.Payload}) {
					st.closed.Store(true)
					w.Close(false)
					if conn != nil {
						_ = conn.Close()
					}
					p.mu.Lock()
					if p.tcpSockets[pkt.ID] == st {
						delete(p.tcpSockets, pkt.ID)
					}
					p.mu.Unlock()
					p.sendControl(map[string]any{
						"type":     "proxy_tcp_close",
						"streamId": pkt.ID,
						"error":    "TCP stream buffer overflow",
						"code":     "ENOBUFS",
					}, pkt.ID)
				}
			}
		}
		return true

	case protocol.MsgProxyHTTPResBody:
		return true

	default:
		return false
	}
}

func (p *ProxyHandler) handleHTTPStart(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	method := strings.ToUpper(strings.TrimSpace(strVal(msg, "method")))
	if method == "" {
		method = http.MethodGet
	}
	targetURL := strVal(msg, "url")
	timeoutMs := 60000
	if to, ok := int64Val(msg, "timeoutMs"); ok && to > 0 {
		timeoutMs = int(to)
	}
	bodyEnd, _ := boolVal(msg, "bodyEnd")
	insecure, _ := boolVal(msg, "insecure")

	if !p.opts.Enabled {
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": "Proxy disabled on this agent",
			"code":  "EACCES",
		}, reqID)
		return
	}

	p.mu.Lock()
	if _, dup := p.httpReqs[reqID]; dup {
		p.mu.Unlock()
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": "Duplicate proxy reqId",
			"code":  "EEXIST",
		}, reqID)
		return
	}
	active := len(p.httpReqs) + len(p.tcpSockets)
	p.mu.Unlock()
	if active >= p.maxConcurrent {
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": "Max concurrent proxy streams exceeded",
			"code":  "EMFILE",
		}, reqID)
		return
	}

	parsed, err := url.Parse(targetURL)
	if err != nil || parsed.Host == "" && parsed.Hostname() != "internal.speedtest" {
		errMsg := "Invalid URL"
		if err != nil {
			errMsg = fmt.Sprintf("Invalid URL: %v", err)
		}
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": errMsg,
			"code":  "EINVAL",
		}, reqID)
		return
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": fmt.Sprintf("Unsupported protocol: %s:", parsed.Scheme),
			"code":  "EPROTONOSUPPORT",
		}, reqID)
		return
	}

	if parsed.Hostname() == "internal.speedtest" {
		p.handleSpeedtestHTTP(reqID, parsed, bodyEnd)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	idleDur := time.Duration(timeoutMs) * time.Millisecond
	var timedOut atomic.Bool
	idleTimer := time.AfterFunc(idleDur, func() {
		timedOut.Store(true)
		cancel()
	})
	resetIdle := func() {
		if !timedOut.Load() {
			idleTimer.Reset(idleDur)
		}
	}
	var bodyReader io.Reader
	var pw *io.PipeWriter
	var reqWriter *protocol.AsyncWriter
	if !bodyEnd {
		var pr *io.PipeReader
		pr, pw = io.Pipe()
		bodyReader = pr
		reqWriter = protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
			MaxBytes: protocol.DefaultStreamQueueMaxBytes,
			WriteFn: func(frame protocol.AsyncFrame) error {
				_, err := pw.Write(frame.Data)
				return err
			},
			OnAbort: func() {
				_ = pw.CloseWithError(io.ErrClosedPipe)
			},
			OnError: func(err error) {
				_ = pw.CloseWithError(err)
			},
		})
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		idleTimer.Stop()
		cancel()
		if reqWriter != nil {
			reqWriter.Close(false)
		}
		if pw != nil {
			_ = pw.Close()
		}
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": err.Error(),
			"code":  "EINVAL",
		}, reqID)
		return
	}

	if hdrs, ok := msg["headers"].(map[string]any); ok {
		for k, v := range hdrs {
			if strings.EqualFold(k, "host") {
				if s, ok := v.(string); ok && s != "" {
					req.Host = s
				}
				continue
			}
			switch val := v.(type) {
			case string:
				req.Header.Set(k, val)
			case []any:
				for _, item := range val {
					req.Header.Add(k, fmt.Sprint(item))
				}
			}
		}
	}

	st := &httpProxyState{
		reqID:     reqID,
		cancel:    cancel,
		pw:        pw,
		reqWriter: reqWriter,
		resetIdle: resetIdle,
		resumeCh:  make(chan struct{}, 1),
	}
	p.mu.Lock()
	if _, dup := p.httpReqs[reqID]; dup {
		p.mu.Unlock()
		idleTimer.Stop()
		cancel()
		if reqWriter != nil {
			reqWriter.Close(false)
		}
		if pw != nil {
			_ = pw.Close()
		}
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": "Duplicate proxy reqId",
			"code":  "EEXIST",
		}, reqID)
		return
	}
	p.httpReqs[reqID] = st
	p.mu.Unlock()

	client := p.stdClient
	if parsed.Scheme == "https" && insecure {
		client = p.insecureClient
	}

	go func() {
		defer func() {
			idleTimer.Stop()
			cancel()
			if reqWriter != nil {
				reqWriter.Close(false)
			}
			if pw != nil {
				_ = pw.Close()
			}
			p.mu.Lock()
			if p.httpReqs[reqID] == st {
				delete(p.httpReqs, reqID)
			}
			p.mu.Unlock()
		}()

		resp, err := client.Do(req)
		if err != nil {
			if st.aborted.Load() {
				return
			}
			code := "ECONNRESET"
			if timedOut.Load() || ctx.Err() == context.DeadlineExceeded {
				code = "ETIMEDOUT"
			}
			p.sendControl(map[string]any{
				"type":  "proxy_http_end",
				"reqId": reqID,
				"error": err.Error(),
				"code":  code,
			}, reqID)
			return
		}
		defer resp.Body.Close()

		resetIdle()
		if p.opts.OnActivity != nil {
			p.opts.OnActivity()
		}

		respHeaders := map[string]any{}
		for k, vals := range resp.Header {
			lk := strings.ToLower(k)
			if len(vals) == 1 {
				respHeaders[lk] = vals[0]
			} else if len(vals) > 1 {
				respHeaders[lk] = vals
			}
		}
		p.sendControl(map[string]any{
			"type":          "proxy_http_headers",
			"reqId":         reqID,
			"statusCode":    resp.StatusCode,
			"statusMessage": resp.Status,
			"headers":       respHeaders,
		}, reqID)

		buf := make([]byte, maxProxyChunkBytes)
		for {
			for st.paused.Load() && !st.aborted.Load() {
				select {
				case <-st.resumeCh:
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
			if st.aborted.Load() {
				return
			}
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				resetIdle()
				if p.opts.OnActivity != nil {
					p.opts.OnActivity()
				}
				p.sendChunked(protocol.MsgProxyHTTPResBody, reqID, buf[:n])
			}
			if rErr != nil {
				if rErr == io.EOF {
					if p.opts.OnActivity != nil {
						p.opts.OnActivity()
					}
					p.sendControl(map[string]any{
						"type":  "proxy_http_end",
						"reqId": reqID,
					}, reqID)
				} else if !st.aborted.Load() {
					code := "ECONNRESET"
					if timedOut.Load() {
						code = "ETIMEDOUT"
					}
					p.sendControl(map[string]any{
						"type":  "proxy_http_end",
						"reqId": reqID,
						"error": rErr.Error(),
						"code":  code,
					}, reqID)
				}
				return
			}
		}
	}()
}

func (p *ProxyHandler) handleSpeedtestHTTP(reqID string, parsed *url.URL, bodyEnd bool) {
	switch parsed.Path {
	case "/download":
		totalBytes := 16 * 1024 * 1024
		if raw := parsed.Query().Get("bytes"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				totalBytes = n
			}
		}
		if totalBytes < 64*1024 {
			totalBytes = 64 * 1024
		}
		if totalBytes > 256*1024*1024 {
			totalBytes = 256 * 1024 * 1024
		}

		st := &httpProxyState{
			reqID:       reqID,
			isSpeedtest: true,
			resumeCh:    make(chan struct{}, 1),
		}
		p.mu.Lock()
		p.httpReqs[reqID] = st
		p.mu.Unlock()

		p.sendControl(map[string]any{
			"type":          "proxy_http_headers",
			"reqId":         reqID,
			"statusCode":    200,
			"statusMessage": "OK",
			"headers": map[string]any{
				"content-type":   "application/octet-stream",
				"content-length": strconv.Itoa(totalBytes),
				"cache-control":  "no-store",
			},
		}, reqID)

		go func() {
			defer func() {
				p.mu.Lock()
				delete(p.httpReqs, reqID)
				p.mu.Unlock()
			}()

			sent := 0
			for sent < totalBytes {
				if st.aborted.Load() {
					return
				}
				for st.paused.Load() && !st.aborted.Load() {
					select {
					case <-st.resumeCh:
					case <-time.After(20 * time.Millisecond):
					}
				}
				chunkSize := totalBytes - sent
				if chunkSize > maxProxyChunkBytes {
					chunkSize = maxProxyChunkBytes
				}
				chunk := p.nextRandomChunk(chunkSize)
				if p.opts.OnActivity != nil {
					p.opts.OnActivity()
				}
				p.sendChunked(protocol.MsgProxyHTTPResBody, reqID, chunk)
				sent += chunkSize
			}
			if !st.aborted.Load() {
				if p.opts.OnActivity != nil {
					p.opts.OnActivity()
				}
				p.sendControl(map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				}, reqID)
			}
		}()

	case "/upload":
		st := &httpProxyState{
			reqID:       reqID,
			isSpeedtest: true,
			startTime:   time.Now(),
			resumeCh:    make(chan struct{}, 1),
		}
		p.mu.Lock()
		p.httpReqs[reqID] = st
		p.mu.Unlock()
		if bodyEnd {
			p.handleHTTPReqEnd(map[string]any{"reqId": reqID})
		}

	default:
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
			"error": fmt.Sprintf("Unknown internal speedtest endpoint: %s", parsed.Path),
			"code":  "ENOENT",
		}, reqID)
	}
}

func (p *ProxyHandler) handleHTTPReqEnd(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	p.mu.Lock()
	st := p.httpReqs[reqID]
	p.mu.Unlock()
	if st == nil {
		return
	}
	if p.opts.OnActivity != nil {
		p.opts.OnActivity()
	}
	if st.isSpeedtest {
		p.mu.Lock()
		delete(p.httpReqs, reqID)
		p.mu.Unlock()
		durMs := time.Since(st.startTime).Milliseconds()
		if durMs < 1 {
			durMs = 1
		}
		body, _ := json.Marshal(map[string]any{
			"receivedBytes":   st.recvBytes.Load(),
			"agentDurationMs": durMs,
		})
		p.sendControl(map[string]any{
			"type":          "proxy_http_headers",
			"reqId":         reqID,
			"statusCode":    200,
			"statusMessage": "OK",
			"headers": map[string]any{
				"content-type":   "application/json",
				"content-length": strconv.Itoa(len(body)),
				"cache-control":  "no-store",
			},
		}, reqID)
		p.sendChunked(protocol.MsgProxyHTTPResBody, reqID, body)
		p.sendControl(map[string]any{
			"type":  "proxy_http_end",
			"reqId": reqID,
		}, reqID)
		return
	}
	if st.reqWriter != nil {
		go func(w *protocol.AsyncWriter, pw *io.PipeWriter) {
			w.Close(true)
			w.Wait()
			if pw != nil {
				_ = pw.Close()
			}
		}(st.reqWriter, st.pw)
	} else if st.pw != nil {
		_ = st.pw.Close()
	}
}

func (p *ProxyHandler) handleHTTPAbort(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	p.mu.Lock()
	st := p.httpReqs[reqID]
	if st != nil {
		delete(p.httpReqs, reqID)
	}
	p.mu.Unlock()
	if st != nil {
		st.aborted.Store(true)
		if st.cancel != nil {
			st.cancel()
		}
		if st.pw != nil {
			_ = st.pw.CloseWithError(io.ErrClosedPipe)
		}
	}
}

func (p *ProxyHandler) handleTCPConnect(msg map[string]any) {
	streamID := strVal(msg, "streamId")
	host := strings.TrimSpace(strVal(msg, "host"))
	if host == "" {
		host = "127.0.0.1"
	}
	port, hasPort := int64Val(msg, "port")
	timeoutMs := 15000
	if to, ok := int64Val(msg, "timeoutMs"); ok && to > 0 {
		timeoutMs = int(to)
	}

	if streamID == "" || len(streamID) > 255 || !hasPort || port < 1 || port > 65535 || host == "" {
		p.sendControl(map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": streamID,
			"error":    "Invalid proxy_tcp_connect parameters",
			"code":     "EINVAL",
		}, streamID)
		return
	}

	if !p.opts.Enabled {
		p.sendControl(map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": streamID,
			"error":    "Proxy disabled on this agent",
			"code":     "EACCES",
		}, streamID)
		return
	}

	dialCtx, cancelDial := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	st := &tcpProxyState{
		streamID:   streamID,
		connecting: true,
		cancelDial: cancelDial,
	}

	p.mu.Lock()
	if _, dup := p.tcpSockets[streamID]; dup {
		p.mu.Unlock()
		cancelDial()
		p.sendControl(map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": streamID,
			"error":    "Duplicate streamId",
			"code":     "EEXIST",
		}, streamID)
		return
	}
	active := len(p.httpReqs) + len(p.tcpSockets)
	if active >= p.maxConcurrent {
		p.mu.Unlock()
		cancelDial()
		p.sendControl(map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": streamID,
			"error":    "Max concurrent proxy streams exceeded",
			"code":     "EMFILE",
		}, streamID)
		return
	}
	p.tcpSockets[streamID] = st
	p.mu.Unlock()

	go func() {
		defer cancelDial()
		addr := net.JoinHostPort(host, strconv.FormatInt(port, 10))
		var dialer net.Dialer
		conn, err := dialer.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			p.mu.Lock()
			if p.tcpSockets[streamID] == st {
				delete(p.tcpSockets, streamID)
			}
			p.mu.Unlock()
			if !st.closed.Load() {
				p.sendControl(map[string]any{
					"type":     "proxy_tcp_close",
					"streamId": streamID,
					"error":    err.Error(),
					"code":     "ECONNRESET",
				}, streamID)
			}
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}

		writer := protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
			MaxBytes: protocol.DefaultStreamQueueMaxBytes,
			WriteFn: func(frame protocol.AsyncFrame) error {
				_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
				_, err := conn.Write(frame.Data)
				return err
			},
			OnAbort: func() {
				st.closed.Store(true)
				_ = conn.Close()
			},
			OnError: func(error) {
				st.closed.Store(true)
				_ = conn.Close()
			},
		})

		st.mu.Lock()
		if st.closed.Load() {
			st.pendingWrites = nil
			st.pendingWriteBytes = 0
			st.connecting = false
			st.mu.Unlock()
			writer.Close(false)
			_ = conn.Close()
			return
		}
		st.conn = conn
		st.writer = writer
		pending := st.pendingWrites
		st.pendingWrites = nil
		st.pendingWriteBytes = 0
		st.connecting = false
		st.mu.Unlock()

		for _, chunk := range pending {
			if !writer.Enqueue(protocol.AsyncFrame{Binary: true, Data: chunk}) {
				st.closed.Store(true)
				writer.Close(false)
				_ = conn.Close()
				p.mu.Lock()
				if p.tcpSockets[streamID] == st {
					delete(p.tcpSockets, streamID)
				}
				p.mu.Unlock()
				p.sendControl(map[string]any{
					"type":     "proxy_tcp_close",
					"streamId": streamID,
					"error":    "TCP stream buffer overflow",
					"code":     "ENOBUFS",
				}, streamID)
				return
			}
		}

		if p.opts.OnActivity != nil {
			p.opts.OnActivity()
		}
		p.sendControl(map[string]any{
			"type":     "proxy_tcp_connected",
			"streamId": streamID,
		}, streamID)

		buf := make([]byte, maxProxyChunkBytes)
		for {
			n, rErr := conn.Read(buf)
			if n > 0 {
				if p.opts.OnActivity != nil {
					p.opts.OnActivity()
				}
				p.sendChunked(protocol.MsgProxyTCPData, streamID, buf[:n])
			}
			if rErr != nil {
				break
			}
		}

		p.mu.Lock()
		stillActive := p.tcpSockets[streamID] == st
		if stillActive {
			delete(p.tcpSockets, streamID)
		}
		p.mu.Unlock()
		writer.Close(false)
		_ = conn.Close()

		if stillActive && !st.closed.Load() {
			p.sendControl(map[string]any{
				"type":     "proxy_tcp_close",
				"streamId": streamID,
			}, streamID)
		}
	}()
}

func (p *ProxyHandler) handleTCPClose(msg map[string]any) {
	streamID := strVal(msg, "streamId")
	p.mu.Lock()
	st := p.tcpSockets[streamID]
	if st != nil {
		delete(p.tcpSockets, streamID)
	}
	p.mu.Unlock()
	if st != nil {
		st.closed.Store(true)
		st.mu.Lock()
		cancelDial := st.cancelDial
		writer := st.writer
		conn := st.conn
		st.pendingWrites = nil
		st.pendingWriteBytes = 0
		st.mu.Unlock()
		if cancelDial != nil {
			cancelDial()
		}
		if writer != nil {
			writer.Close(false)
		}
		if conn != nil {
			_ = conn.Close()
		}
	}
}

func (p *ProxyHandler) handleListPorts(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	if reqID == "" {
		return
	}
	if !p.opts.Enabled {
		p.sendControl(map[string]any{
			"type":    "proxy_list_ports_res",
			"reqId":   reqID,
			"success": false,
			"error":   "Proxy disabled on this agent",
			"ports":   []ListeningPortInfo{},
		}, reqID)
		return
	}
	go func() {
		ports := ListListeningPorts()
		if ports == nil {
			ports = []ListeningPortInfo{}
		}
		p.sendControl(map[string]any{
			"type":    "proxy_list_ports_res",
			"reqId":   reqID,
			"success": true,
			"ports":   ports,
		}, reqID)
	}()
}

func (p *ProxyHandler) handleNetPing(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	if reqID == "" {
		return
	}
	if p.opts.OnActivity != nil {
		p.opts.OnActivity()
	}
	p.sendControl(map[string]any{
		"type":           "proxy_net_ping_res",
		"reqId":          reqID,
		"agentTimestamp": time.Now().UnixMilli(),
	}, reqID)
}

func (p *ProxyHandler) handleNetProbe(msg map[string]any) {
	reqID := strVal(msg, "reqId")
	if reqID == "" {
		return
	}
	if !p.opts.Enabled {
		p.sendControl(map[string]any{
			"type":    "proxy_net_probe_res",
			"reqId":   reqID,
			"success": false,
			"error":   "Proxy disabled on this agent",
			"results": []TargetProbeResult{},
		}, reqID)
		return
	}
	var targets []string
	if rawTargets, ok := msg["targets"].([]any); ok && len(rawTargets) > 0 {
		for _, t := range rawTargets {
			targets = append(targets, fmt.Sprint(t))
		}
	} else if rawStr, ok := msg["targets"].([]string); ok && len(rawStr) > 0 {
		targets = append(targets, rawStr...)
	} else {
		targets = append(targets, defaultProbeTargets...)
	}
	timeout := 8 * time.Second
	if to, ok := int64Val(msg, "timeoutMs"); ok && to > 0 {
		timeout = time.Duration(to) * time.Millisecond
	}

	if p.opts.OnActivity != nil {
		p.opts.OnActivity()
	}
	go func() {
		results := make([]TargetProbeResult, len(targets))
		var wg sync.WaitGroup
		for i, target := range targets {
			wg.Add(1)
			go func(idx int, u string) {
				defer wg.Done()
				results[idx] = ProbeOutboundTarget(context.Background(), u, timeout)
			}(i, target)
		}
		wg.Wait()
		p.sendControl(map[string]any{
			"type":    "proxy_net_probe_res",
			"reqId":   reqID,
			"success": true,
			"results": results,
		}, reqID)
	}()
}

func (p *ProxyHandler) CloseAll() {
	p.mu.Lock()
	httpList := make([]*httpProxyState, 0, len(p.httpReqs))
	for id, st := range p.httpReqs {
		httpList = append(httpList, st)
		delete(p.httpReqs, id)
	}
	tcpList := make([]*tcpProxyState, 0, len(p.tcpSockets))
	for id, st := range p.tcpSockets {
		tcpList = append(tcpList, st)
		delete(p.tcpSockets, id)
	}
	p.mu.Unlock()

	for _, st := range httpList {
		st.aborted.Store(true)
		if st.cancel != nil {
			st.cancel()
		}
		if st.pw != nil {
			_ = st.pw.CloseWithError(io.ErrClosedPipe)
		}
	}
	for _, st := range tcpList {
		st.closed.Store(true)
		_ = st.conn.Close()
	}
}
