package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestParseProcNetTCP(t *testing.T) {
	sampleV4 := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:1F40 00000000:0000 0A 00000000:00000000 00:00000000 00000000   501        0 12345 1 00000000 100 0 0 10 0
   1: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000   0          0 12346 1 00000000 100 0 0 10 0
   2: 0100007F:9999 0100007F:1F40 01 00000000:00000000 00:00000000 00000000   501        0 12347 1 00000000 100 0 0 10 0
`
	ports := ParseProcNetTCP(sampleV4, false)
	if len(ports) != 2 {
		t.Fatalf("expected 2 listening IPv4 ports, got %+v", ports)
	}
	if ports[0].Address != "127.0.0.1" || ports[0].Port != 8000 {
		t.Fatalf("first port = %+v, want 127.0.0.1:8000", ports[0])
	}
	if ports[1].Address != "0.0.0.0" || ports[1].Port != 80 {
		t.Fatalf("second port = %+v, want 0.0.0.0:80", ports[1])
	}

	sampleV6 := `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000   501        0 12348
`
	ports6 := ParseProcNetTCP(sampleV6, true)
	if len(ports6) != 1 || ports6[0].Address != "::" || ports6[0].Port != 8080 {
		t.Fatalf("ipv6 ports = %+v, want [::]:8080", ports6)
	}
}

func TestProxyHandlerHTTPForwardAndSpeedtest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Test", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("echo:" + string(body)))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var ctrls []map[string]any
	var resBody bytes.Buffer
	endCh := make(chan map[string]any, 4)

	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			mu.Lock()
			ctrls = append(ctrls, msg)
			mu.Unlock()
			if msg["type"] == "proxy_http_end" {
				endCh <- msg
			}
		},
		SendBinary: func(pkt []byte) {
			dec, ok := protocol.DecodeBinaryPacket(pkt)
			if ok && dec.MsgType == protocol.MsgProxyHTTPResBody {
				mu.Lock()
				resBody.Write(dec.Payload)
				mu.Unlock()
			}
		},
	})
	defer ph.CloseAll()

	// 1. HTTP forward
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "http-1",
		"method": "POST",
		"url":    srv.URL + "/items",
	})
	ph.HandleBinaryFrame(protocol.BinaryPacket{
		MsgType: protocol.MsgProxyHTTPReqBody,
		ID:      "http-1",
		Payload: []byte("payload-123"),
	})
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_req_end",
		"reqId": "http-1",
	})

	endMsg := <-endCh
	if endMsg["error"] != nil {
		t.Fatalf("unexpected HTTP proxy error: %+v", endMsg)
	}
	mu.Lock()
	if resBody.String() != "echo:payload-123" {
		mu.Unlock()
		t.Fatalf("resBody = %q, want echo:payload-123", resBody.String())
	}
	var gotHeaders bool
	for _, c := range ctrls {
		if c["type"] == "proxy_http_headers" && c["reqId"] == "http-1" {
			gotHeaders = true
		}
	}
	resBody.Reset()
	ctrls = nil
	mu.Unlock()
	if !gotHeaders {
		t.Fatal("expected proxy_http_headers")
	}

	// 2. Speedtest download 65536 bytes
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "st-dl",
		"method": "GET",
		"url":    "http://internal.speedtest/download?bytes=65536",
	})
	endDL := <-endCh
	if endDL["error"] != nil {
		t.Fatalf("speedtest download error: %+v", endDL)
	}
	mu.Lock()
	dlLen := resBody.Len()
	resBody.Reset()
	ctrls = nil
	mu.Unlock()
	if dlLen != 65536 {
		t.Fatalf("speedtest download len = %d, want 65536", dlLen)
	}

	// 3. Speedtest upload
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "st-ul",
		"method": "POST",
		"url":    "http://internal.speedtest/upload",
	})
	ph.HandleBinaryFrame(protocol.BinaryPacket{
		MsgType: protocol.MsgProxyHTTPReqBody,
		ID:      "st-ul",
		Payload: bytes.Repeat([]byte("u"), 4096),
	})
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_req_end",
		"reqId": "st-ul",
	})
	endUL := <-endCh
	if endUL["error"] != nil {
		t.Fatalf("speedtest upload error: %+v", endUL)
	}
	mu.Lock()
	var ulResp map[string]any
	_ = json.Unmarshal(resBody.Bytes(), &ulResp)
	mu.Unlock()
	if ulResp["receivedBytes"] != float64(4096) {
		t.Fatalf("speedtest upload resp = %+v, want receivedBytes=4096", ulResp)
	}
}

func TestProxyHandlerTCPPingProbeAndDisabled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	tcpPort := ln.Addr().(*net.TCPAddr).Port

	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()

	var mu sync.Mutex
	var tcpOut bytes.Buffer
	connectedCh := make(chan string, 1)
	closedCh := make(chan string, 1)
	dataCh := make(chan struct{}, 4)
	pingCh := make(chan map[string]any, 1)
	probeCh := make(chan map[string]any, 1)

	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			switch msg["type"] {
			case "proxy_tcp_connected":
				connectedCh <- msg["streamId"].(string)
			case "proxy_tcp_close":
				closedCh <- msg["streamId"].(string)
			case "proxy_net_ping_res":
				pingCh <- msg
			case "proxy_net_probe_res":
				probeCh <- msg
			}
		},
		SendBinary: func(pkt []byte) {
			dec, ok := protocol.DecodeBinaryPacket(pkt)
			if ok && dec.MsgType == protocol.MsgProxyTCPData {
				mu.Lock()
				tcpOut.Write(dec.Payload)
				mu.Unlock()
				select {
				case dataCh <- struct{}{}:
				default:
				}
			}
		},
	})
	defer ph.CloseAll()

	// TCP connect + echo + close
	ph.HandleControlMessage(map[string]any{
		"type":     "proxy_tcp_connect",
		"streamId": "tcp-1",
		"host":     "127.0.0.1",
		"port":     tcpPort,
	})
	select {
	case sid := <-connectedCh:
		if sid != "tcp-1" {
			t.Fatalf("unexpected streamId %q", sid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy_tcp_connected")
	}

	ph.HandleBinaryFrame(protocol.BinaryPacket{
		MsgType: protocol.MsgProxyTCPData,
		ID:      "tcp-1",
		Payload: []byte("ping-tcp"),
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := tcpOut.String()
		mu.Unlock()
		if got == "ping-tcp" {
			break
		}
		select {
		case <-dataCh:
		case <-time.After(50 * time.Millisecond):
		}
	}
	mu.Lock()
	if tcpOut.String() != "ping-tcp" {
		mu.Unlock()
		t.Fatalf("tcpOut = %q, want ping-tcp", tcpOut.String())
	}
	mu.Unlock()

	ph.HandleControlMessage(map[string]any{
		"type":     "proxy_tcp_close",
		"streamId": "tcp-1",
	})
	if httpC, tcpC := ph.ActiveCount(); httpC != 0 || tcpC != 0 {
		t.Fatalf("expected 0 active streams after close, got http=%d tcp=%d", httpC, tcpC)
	}

	// proxy_net_ping
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_net_ping",
		"reqId": "p-1",
	})
	pingRes := <-pingCh
	if pingRes["reqId"] != "p-1" || pingRes["agentTimestamp"] == nil {
		t.Fatalf("unexpected ping res: %+v", pingRes)
	}

	// proxy_net_probe
	ph.HandleControlMessage(map[string]any{
		"type":    "proxy_net_probe",
		"reqId":   "pr-1",
		"targets": []any{probeSrv.URL},
	})
	probeRes := <-probeCh
	if probeRes["success"] != true {
		t.Fatalf("probe failed: %+v", probeRes)
	}
	results := probeRes["results"].([]TargetProbeResult)
	if len(results) != 1 || !results[0].OK || results[0].StatusCode != 200 {
		t.Fatalf("unexpected probe results: %+v", results)
	}

	// ProbeOutboundTarget invalid protocol
	badProbe := ProbeOutboundTarget(context.Background(), "ftp://example.com", time.Second)
	if badProbe.OK {
		t.Fatalf("expected ftp probe to fail: %+v", badProbe)
	}

	// Enabled=false rejects HTTP and TCP
	var disabledMsgs []map[string]any
	phDis := NewProxyHandler(ProxyHandlerOptions{
		Enabled: false,
		SendControl: func(msg map[string]any, id string) {
			disabledMsgs = append(disabledMsgs, msg)
		},
	})
	phDis.HandleControlMessage(map[string]any{
		"type":  "proxy_http_start",
		"reqId": "dis-http",
		"url":   probeSrv.URL,
	})
	phDis.HandleControlMessage(map[string]any{
		"type":     "proxy_tcp_connect",
		"streamId": "dis-tcp",
		"host":     "127.0.0.1",
		"port":     tcpPort,
	})
	if len(disabledMsgs) != 2 || disabledMsgs[0]["code"] != "EACCES" || disabledMsgs[1]["code"] != "EACCES" {
		t.Fatalf("expected EACCES rejections when disabled, got %+v", disabledMsgs)
	}
}

func TestAgentProxyHandlerStalledStreamDoesNotBlockReadLoop(t *testing.T) {
	var mu sync.Mutex
	var ctrls []map[string]any
	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			mu.Lock()
			ctrls = append(ctrls, msg)
			mu.Unlock()
		},
	})

	// Insert an HTTP req with an unread io.Pipe
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	w := protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes: protocol.DefaultStreamQueueMaxBytes,
		WriteFn: func(frame protocol.AsyncFrame) error {
			_, err := pw.Write(frame.Data)
			return err
		},
		OnAbort: func() { _ = pw.CloseWithError(io.ErrClosedPipe) },
	})
	st := &httpProxyState{
		reqID:     "stalled-1",
		pw:        pw,
		reqWriter: w,
		cancel:    func() {},
		resumeCh:  make(chan struct{}, 1),
	}
	ph.mu.Lock()
	ph.httpReqs["stalled-1"] = st
	ph.mu.Unlock()

	start := time.Now()
	chunk := bytes.Repeat([]byte("X"), 512*1024)
	for i := 0; i < 12; i++ {
		ph.HandleBinaryFrame(protocol.BinaryPacket{
			MsgType: protocol.MsgProxyHTTPReqBody,
			ID:      "stalled-1",
			Payload: chunk,
		})
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("HandleBinaryFrame blocked for %v on stalled pipe", elapsed)
	}
	mu.Lock()
	sawOverflow := false
	for _, m := range ctrls {
		if m["type"] == "proxy_http_end" && m["code"] == "ENOBUFS" {
			sawOverflow = true
		}
	}
	mu.Unlock()
	if !sawOverflow {
		t.Fatalf("expected ENOBUFS end frame on overflow, got %+v", ctrls)
	}
}

func TestAgentProxyIdleTimeoutAllowsLongStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(200)
		for i := 0; i < 5; i++ {
			_, _ = io.WriteString(w, "tick")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer srv.Close()

	endCh := make(chan map[string]any, 1)
	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			if msg["type"] == "proxy_http_end" {
				endCh <- msg
			}
		},
	})
	ph.HandleControlMessage(map[string]any{
		"type":      "proxy_http_start",
		"reqId":     "idle-ok",
		"method":    "GET",
		"url":       srv.URL,
		"bodyEnd":   true,
		"timeoutMs": 200,
	})
	select {
	case ev := <-endCh:
		if ev["error"] != nil {
			t.Fatalf("expected streaming request to succeed with idle timeout, got %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for idle stream completion")
	}
}

func TestAgentProxyRejectsDuplicateReqID(t *testing.T) {
	endCh := make(chan map[string]any, 2)
	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			if msg["type"] == "proxy_http_end" {
				endCh <- msg
			}
		},
	})

	ph.mu.Lock()
	ph.httpReqs["dup"] = &httpProxyState{reqID: "dup", cancel: func() {}}
	ph.mu.Unlock()

	ph.HandleControlMessage(map[string]any{
		"type":    "proxy_http_start",
		"reqId":   "dup",
		"method":  "GET",
		"url":     "http://127.0.0.1:1/",
		"bodyEnd": true,
	})
	ev := <-endCh
	if ev["code"] != "EEXIST" {
		t.Fatalf("expected EEXIST for duplicate reqId, got %+v", ev)
	}
	ph.mu.Lock()
	stillPresent := ph.httpReqs["dup"] != nil
	ph.mu.Unlock()
	if !stillPresent {
		t.Fatal("existing dup request was removed by rejected duplicate")
	}
}

func TestAgentTCPBuffersEarlyDataAndCancelAndLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	received := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 64)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _ := c.Read(buf)
		received <- string(buf[:n])
	}()

	ph := NewProxyHandler(ProxyHandlerOptions{Enabled: true, MaxConcurrent: 2})
	ph.HandleControlMessage(map[string]any{
		"type":     "proxy_tcp_connect",
		"streamId": "early-1",
		"host":     "127.0.0.1",
		"port":     port,
	})
	ph.HandleBinaryFrame(protocol.BinaryPacket{
		MsgType: protocol.MsgProxyTCPData,
		ID:      "early-1",
		Payload: []byte("early-hello"),
	})

	select {
	case got := <-received:
		if got != "early-hello" {
			t.Fatalf("got %q, want early-hello", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for early TCP data")
	}
	ph.HandleControlMessage(map[string]any{"type": "proxy_tcp_close", "streamId": "early-1"})

	// Connecting entries count toward MaxConcurrent
	closeCh := make(chan map[string]any, 4)
	phLimit := NewProxyHandler(ProxyHandlerOptions{
		Enabled:       true,
		MaxConcurrent: 1,
		SendControl: func(msg map[string]any, id string) {
			if msg["type"] == "proxy_tcp_close" {
				closeCh <- msg
			}
		},
	})
	phLimit.HandleControlMessage(map[string]any{"type": "proxy_tcp_connect", "streamId": "c1", "host": "192.0.2.1", "port": 12345, "timeoutMs": 5000})
	phLimit.HandleControlMessage(map[string]any{"type": "proxy_tcp_connect", "streamId": "c2", "host": "192.0.2.1", "port": 12345, "timeoutMs": 5000})
	ev := <-closeCh
	if ev["streamId"] != "c2" || ev["code"] != "EMFILE" {
		t.Fatalf("expected c2 rejected with EMFILE, got %+v", ev)
	}
	phLimit.HandleControlMessage(map[string]any{"type": "proxy_tcp_close", "streamId": "c1"})
}

func TestProxyHandlerCloseAllDuringConcurrentDial(t *testing.T) {
	// Start a listener that never accepts? No, kernel backlog accepts. Use a blackhole/non-routable IP
	// or slow local dialer/unbound listener. Actually 192.0.2.1 with timeoutMs: 5000 hangs cleanly in DialContext.
	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled:       true,
		MaxConcurrent: 64,
		SendControl:   func(map[string]any, string) {},
		SendBinary:    func([]byte) {},
	})

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ph.HandleControlMessage(map[string]any{
				"type":      "proxy_tcp_connect",
				"streamId":  "conc-dial-" + string(rune('a'+idx)),
				"host":      "192.0.2.1",
				"port":      12345,
				"timeoutMs": 5000,
			})
			ph.HandleBinaryFrame(protocol.BinaryPacket{
				MsgType: protocol.MsgProxyTCPData,
				ID:      "conc-dial-" + string(rune('a'+idx)),
				Payload: []byte("early"),
			})
		}(i)
	}

	time.Sleep(15 * time.Millisecond)
	ph.CloseAll()
	wg.Wait()

	// Call CloseAll a second time concurrently with another dial to verify idempotency.
	ph.CloseAll()
	if h, tcp := ph.ActiveCount(); h != 0 || tcp != 0 {
		t.Fatalf("expected 0 active sockets after CloseAll, got http=%d tcp=%d", h, tcp)
	}
}

func TestHTTPProxyPauseResumeSeqOrderingAndSpeedtestAbort(t *testing.T) {
	chunkCount := 0
	var mu sync.Mutex
	endCh := make(chan map[string]any, 4)

	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			if msg["type"] == "proxy_http_end" {
				endCh <- msg
			}
		},
		SendBinary: func(pkt []byte) {
			mu.Lock()
			chunkCount++
			mu.Unlock()
		},
	})
	defer ph.CloseAll()

	// Test monotonic seq filtering on pause/resume
	st := &httpProxyState{
		reqID:    "seq-1",
		resumeCh: make(chan struct{}, 1),
	}
	st.applyFlowControl(true, 10, true)
	if !st.paused.Load() {
		t.Fatal("expected paused=true after seq=10")
	}
	// Out-of-order stale resume with seq=9 must be ignored
	st.applyFlowControl(false, 9, true)
	if !st.paused.Load() {
		t.Fatal("stale resume seq=9 must not unpause state at seq=10")
	}
	// Newer resume seq=11 clears pause
	st.applyFlowControl(false, 11, true)
	if st.paused.Load() {
		t.Fatal("expected paused=false after seq=11")
	}
	// Legacy control without seq remains accepted
	st.applyFlowControl(true, 0, false)
	if !st.paused.Load() {
		t.Fatal("legacy pause without seq should still work")
	}

	// Test speedtest /download exits immediately on abort even while paused
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "st-abort",
		"method": "GET",
		"url":    "http://internal.speedtest/download?bytes=16777216",
	})
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_pause",
		"reqId": "st-abort",
		"seq":   1,
	})
	time.Sleep(15 * time.Millisecond)

	abortAt := time.Now()
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_abort",
		"reqId": "st-abort",
	})

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		h, _ := ph.ActiveCount()
		if h == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h, _ := ph.ActiveCount(); h != 0 {
		t.Fatalf("expected paused speedtest download to cleanup promptly after abort (elapsed=%v, active=%d)", time.Since(abortAt), h)
	}
}

func TestProxyHandlerDisablesTransportAutoDecompression(t *testing.T) {
	plain := bytes.Repeat([]byte("hello-gzip-passthrough-"), 64)
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatalf("gzip write failed: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close failed: %v", err)
	}
	gzBytes := gzBuf.Bytes()

	var reqMu sync.Mutex
	var seenAcceptEnc []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ae := r.Header.Get("Accept-Encoding")
		reqMu.Lock()
		seenAcceptEnc = append(seenAcceptEnc, ae)
		reqMu.Unlock()
		if strings.Contains(ae, "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzBytes)
			return
		}
		_, _ = w.Write(plain)
	}))
	defer srv.Close()

	var mu sync.Mutex
	headersByReq := map[string]map[string]any{}
	bodiesByReq := map[string]*bytes.Buffer{}
	endCh := make(chan map[string]any, 4)

	ph := NewProxyHandler(ProxyHandlerOptions{
		Enabled: true,
		SendControl: func(msg map[string]any, id string) {
			if msg["type"] == "proxy_http_headers" {
				reqID, _ := msg["reqId"].(string)
				hdrs, _ := msg["headers"].(map[string]any)
				mu.Lock()
				headersByReq[reqID] = hdrs
				mu.Unlock()
			}
			if msg["type"] == "proxy_http_end" {
				endCh <- msg
			}
		},
		SendBinary: func(pkt []byte) {
			dec, ok := protocol.DecodeBinaryPacket(pkt)
			if !ok || dec.MsgType != protocol.MsgProxyHTTPResBody {
				return
			}
			mu.Lock()
			buf := bodiesByReq[dec.ID]
			if buf == nil {
				buf = &bytes.Buffer{}
				bodiesByReq[dec.ID] = buf
			}
			buf.Write(dec.Payload)
			mu.Unlock()
		},
	})
	defer ph.CloseAll()

	// 1. Request with Accept-Encoding: gzip must preserve content-encoding & raw gzip bytes
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "gz-1",
		"method": "GET",
		"url":    srv.URL + "/gz",
		"headers": map[string]any{
			"accept-encoding": "gzip",
		},
	})
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_req_end",
		"reqId": "gz-1",
	})
	if endMsg := <-endCh; endMsg["error"] != nil {
		t.Fatalf("unexpected gz-1 error: %+v", endMsg)
	}
	mu.Lock()
	if ce, _ := headersByReq["gz-1"]["content-encoding"].(string); ce != "gzip" {
		mu.Unlock()
		t.Fatalf("expected content-encoding=gzip, got %+v", headersByReq["gz-1"])
	}
	gotGZ := append([]byte(nil), bodiesByReq["gz-1"].Bytes()...)
	mu.Unlock()
	if !bytes.Equal(gotGZ, gzBytes) {
		t.Fatalf("expected raw gzip bytes (%d B), got %d B", len(gzBytes), len(gotGZ))
	}

	// 2. Request without Accept-Encoding must NOT have Accept-Encoding auto-injected
	ph.HandleControlMessage(map[string]any{
		"type":   "proxy_http_start",
		"reqId":  "plain-1",
		"method": "GET",
		"url":    srv.URL + "/plain",
	})
	ph.HandleControlMessage(map[string]any{
		"type":  "proxy_http_req_end",
		"reqId": "plain-1",
	})
	if endMsg := <-endCh; endMsg["error"] != nil {
		t.Fatalf("unexpected plain-1 error: %+v", endMsg)
	}
	reqMu.Lock()
	if len(seenAcceptEnc) != 2 || seenAcceptEnc[0] != "gzip" || seenAcceptEnc[1] != "" {
		reqMu.Unlock()
		t.Fatalf("seenAcceptEnc = %#v, want []string{\"gzip\", \"\"}", seenAcceptEnc)
	}
	reqMu.Unlock()
	mu.Lock()
	gotPlain := append([]byte(nil), bodiesByReq["plain-1"].Bytes()...)
	mu.Unlock()
	if !bytes.Equal(gotPlain, plain) {
		t.Fatalf("expected plain bytes (%d B), got %d B", len(plain), len(gotPlain))
	}
}
