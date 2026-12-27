package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestParseForwardMapping(t *testing.T) {
	cases := []struct {
		spec        string
		defaultBind string
		want        PortForwardSpec
	}{
		{"3000", "127.0.0.1", PortForwardSpec{"127.0.0.1", 3000, "127.0.0.1", 3000}},
		{"8080:3000", "127.0.0.1", PortForwardSpec{"127.0.0.1", 8080, "127.0.0.1", 3000}},
		{"0:3000", "127.0.0.1", PortForwardSpec{"127.0.0.1", 0, "127.0.0.1", 3000}},
		{"8080:192.168.1.10:80", "127.0.0.1", PortForwardSpec{"127.0.0.1", 8080, "192.168.1.10", 80}},
		{"0.0.0.0:8080:3000", "127.0.0.1", PortForwardSpec{"0.0.0.0", 8080, "127.0.0.1", 3000}},
		{"0.0.0.0:8080:127.0.0.1:3000", "127.0.0.1", PortForwardSpec{"0.0.0.0", 8080, "127.0.0.1", 3000}},
	}
	for _, tc := range cases {
		got, err := ParseForwardMapping(tc.spec, tc.defaultBind)
		if err != nil {
			t.Fatalf("ParseForwardMapping(%q): %v", tc.spec, err)
		}
		if got != tc.want {
			t.Fatalf("ParseForwardMapping(%q) = %+v, want %+v", tc.spec, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"0",
		"8080:0",
		"0.0.0.0:8080:0",
		"abc:3000",
		"65536",
		"1:2:3:4:5",
		"8080::80",
	}
	for _, spec := range invalid {
		if _, err := ParseForwardMapping(spec, "127.0.0.1"); err == nil {
			t.Errorf("ParseForwardMapping(%q) expected error, got nil", spec)
		}
	}
}

func TestTCPTunnelAndPortForward(t *testing.T) {
	var gotConnect map[string]any
	var receivedChunks [][]byte
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/proxy-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(1000, "")
		ctx := r.Context()

		for {
			isBin, msg, err := conn.ReadMessage(ctx)
			if err != nil {
				return
			}
			if !isBin {
				str := strings.TrimPrefix(string(msg), protocol.WSPrefixJSON)
				var ctrl map[string]any
				if json.Unmarshal([]byte(str), &ctrl) == nil && ctrl["type"] == "proxy_tcp_connect" {
					sid, _ := ctrl["streamId"].(string)
					if portNum, _ := ctrl["port"].(float64); portNum == 9000 {
						mu.Lock()
						gotConnect = ctrl
						mu.Unlock()
						// Delay connected briefly so client buffers initial write, then flush in order
						go func(streamID string) {
							time.Sleep(25 * time.Millisecond)
							connectedJSON, _ := json.Marshal(map[string]any{"type": "proxy_tcp_connected", "streamId": streamID})
							_ = conn.SendText(ctx, protocol.WSPrefixJSON+string(connectedJSON))
						}(sid)
					}
					// For port 9001 (overflow test), intentionally withhold proxy_tcp_connected
				}
				continue
			}
			pkt, ok := protocol.DecodeBinaryPacket(msg)
			if ok && pkt.MsgType == protocol.MsgProxyTCPData {
				mu.Lock()
				receivedChunks = append(receivedChunks, pkt.Payload)
				mu.Unlock()
				// Echo uppercase back via PROXY_TCP_DATA
				respPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, pkt.ID, bytes.ToUpper(pkt.Payload))
				_ = conn.SendBinary(ctx, respPkt)
			}
		}
	}))
	defer srv.Close()

	tunnel := NewTCPTunnelClient(srv.URL, "secret", "h1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := tunnel.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer tunnel.Close()

	bound, closeFn, err := StartPortForwardListeners(ctx, tunnel, []PortForwardSpec{
		{BindAddress: "127.0.0.1", LocalPort: 0, RemoteHost: "127.0.0.1", RemotePort: 9000},
	})
	if err != nil {
		t.Fatalf("StartPortForwardListeners: %v", err)
	}
	defer closeFn()

	// Verify 2 MiB pending buffer overflow guard directly on a pre-connected stream
	var overflowReason string
	overflowDone := make(chan struct{})
	sOverflow := tunnel.OpenStream(ctx, "127.0.0.1", 9001, func([]byte) {}, func(reason string) {
		overflowReason = reason
		close(overflowDone)
	}, nil)
	// Force pre-connect state check with >2MiB write
	sOverflow.Write(make([]byte, 2*1024*1024+1))
	select {
	case <-overflowDone:
		if !strings.Contains(overflowReason, "overflow") {
			t.Fatalf("unexpected overflow reason: %q", overflowReason)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for overflow close")
	}

	// Send chunk > 32 KiB through local forwarder to verify chunking & roundtrip
	c, err := net.Dial("tcp", bound[0])
	if err != nil {
		t.Fatalf("net.Dial(%s): %v", bound[0], err)
	}
	defer c.Close()

	payload := bytes.Repeat([]byte("abcd"), 10_000) // 40,000 bytes (> 32 KiB)
	if _, err := c.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	reply := make([]byte, len(payload))
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatalf("ReadFull reply: %v", err)
	}
	if !bytes.Equal(reply, bytes.ToUpper(payload)) {
		t.Fatalf("roundtrip reply mismatch")
	}

	mu.Lock()
	chunkCount := len(receivedChunks)
	mu.Unlock()
	if chunkCount < 2 {
		t.Fatalf("expected >=2 chunks for 40KB payload, got %d", chunkCount)
	}
	if gotConnect["host"] != "127.0.0.1" || gotConnect["port"] != float64(9000) {
		t.Fatalf("unexpected connect control: %+v", gotConnect)
	}
}

func TestHTTPProxyServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/proxy-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(1000, "")
		ctx := r.Context()

		var reqBuf bytes.Buffer
		var streamID string
		var targetPort int

		for {
			isBin, msg, err := conn.ReadMessage(ctx)
			if err != nil {
				return
			}
			if !isBin {
				str := strings.TrimPrefix(string(msg), protocol.WSPrefixJSON)
				var ctrl map[string]any
				if json.Unmarshal([]byte(str), &ctrl) == nil && ctrl["type"] == "proxy_tcp_connect" {
					streamID, _ = ctrl["streamId"].(string)
					if p, ok := ctrl["port"].(float64); ok {
						targetPort = int(p)
					}
					respJSON, _ := json.Marshal(map[string]any{"type": "proxy_tcp_connected", "streamId": streamID})
					_ = conn.SendText(ctx, protocol.WSPrefixJSON+string(respJSON))
				}
				continue
			}

			pkt, ok := protocol.DecodeBinaryPacket(msg)
			if !ok || pkt.MsgType != protocol.MsgProxyTCPData {
				continue
			}
			reqBuf.Write(pkt.Payload)
			if targetPort == 443 {
				if string(pkt.Payload) == "ping-tls" {
					respPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, streamID, []byte("pong-tls"))
					_ = conn.SendBinary(ctx, respPkt)
				}
			} else if bytes.Contains(reqBuf.Bytes(), []byte("\r\n\r\n")) {
				// Assert Proxy-Connection / Proxy-Authorization stripped and path rewritten
				rawReq := reqBuf.String()
				if strings.Contains(rawReq, "Proxy-Connection") || strings.Contains(rawReq, "Proxy-Authorization") {
					t.Errorf("proxy headers were not stripped: %q", rawReq)
				}
				if !strings.HasPrefix(rawReq, "GET /hi HTTP/1.1\r\n") {
					t.Errorf("unexpected rewritten request line: %q", rawReq)
				}
				httpResp := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
				respPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, streamID, []byte(httpResp))
				_ = conn.SendBinary(ctx, respPkt)
				closeJSON, _ := json.Marshal(map[string]any{"type": "proxy_tcp_close", "streamId": streamID})
				_ = conn.SendText(ctx, protocol.WSPrefixJSON+string(closeJSON))
			}
		}
	}))
	defer srv.Close()

	tunnel := NewTCPTunnelClient(srv.URL, "secret", "h1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := tunnel.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer tunnel.Close()

	proxyAddr, closeProxy, err := StartLocalHTTPProxyServer(ctx, tunnel, "127.0.0.1", 0)
	if err != nil {
		t.Fatalf("StartLocalHTTPProxyServer: %v", err)
	}
	defer closeProxy()

	// 1. Absolute HTTP URL request via proxy
	proxyURL, _ := url.Parse("http://" + proxyAddr)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	req, _ := http.NewRequest(http.MethodGet, "http://example.test/hi", nil)
	req.Header.Set("Proxy-Authorization", "Basic abc")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP proxy GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("proxy HTTP status=%d body=%q", resp.StatusCode, body)
	}

	// 2. HTTPS CONNECT tunnel
	rawConn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer rawConn.Close()
	_, _ = rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n"))
	br := bufio.NewReader(rawConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200 Connection Established") {
		t.Fatalf("CONNECT status = %q err=%v", statusLine, err)
	}
	for {
		line, _ := br.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}
	_, _ = rawConn.Write([]byte("ping-tls"))
	buf := make([]byte, 8)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read tunnel reply: %v", err)
	}
	if string(buf) != "pong-tls" {
		t.Fatalf("tunnel reply = %q, want pong-tls", buf)
	}
}

func TestSpeedtestBenchmark(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/proxy/h1/speedtest/ping":
			_ = json.NewEncoder(w).Encode(map[string]any{"hubAgentRttMs": 1.25})
		case "/api/proxy/h1/speedtest/download":
			payload := bytes.Repeat([]byte("Z"), 65536)
			_, _ = w.Write(payload)
		case "/api/proxy/h1/speedtest/upload":
			n, _ := io.Copy(io.Discard, r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"received": n})
		case "/api/proxy/h1/speedtest/probe":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"url": "https://1.1.1.1", "ok": true, "statusCode": 200, "latencyMs": 12},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, _, _ := newTestClientEnv(t, srv.URL, "secret")
	report, err := RunSpeedtestBenchmark(context.Background(), env, "h1", SpeedtestOpts{
		SizeBytes:      64 * 1024,
		Pings:          3,
		Targets:        []string{"https://1.1.1.1"},
		RequestTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunSpeedtestBenchmark: %v", err)
	}
	if report.HostID != "h1" || report.Latency.Samples != 3 || report.Latency.AvgHubAgentRttMs != 1.25 {
		t.Fatalf("unexpected latency report: %+v", report.Latency)
	}
	if report.Download.Bytes != 65536 || report.Download.Mbps <= 0 || report.Upload.Bytes != 65536 || report.Upload.Mbps <= 0 {
		t.Fatalf("unexpected bandwidth report: dl=%+v ul=%+v", report.Download, report.Upload)
	}
	if len(report.Probes) != 1 || !report.Probes[0].OK {
		t.Fatalf("unexpected probes: %+v", report.Probes)
	}
}

func TestHTTPProxyConnectPipelinedAndChunkedAndCancel(t *testing.T) {
	var mu sync.Mutex
	var gotPlain bytes.Buffer
	var gotTunnel bytes.Buffer

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			isBin, data, err := conn.ReadMessage(r.Context())
			if err != nil {
				return
			}
			if isBin {
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok && pkt.MsgType == protocol.MsgProxyTCPData {
					mu.Lock()
					if strings.HasPrefix(string(pkt.Payload), "POST ") || gotPlain.Len() > 0 && !strings.Contains(string(pkt.Payload), "PIPELINED") {
						gotPlain.Write(pkt.Payload)
					} else {
						gotTunnel.Write(pkt.Payload)
					}
					mu.Unlock()
					if bytes.Contains(pkt.Payload, []byte("0\r\n\r\n")) {
						_ = conn.SendControl(r.Context(), map[string]any{"type": "proxy_tcp_close", "streamId": pkt.ID}, "s")
					}
				}
				continue
			}
			txt := strings.TrimPrefix(string(data), protocol.WSPrefixJSON)
			var ctrl map[string]any
			if json.Unmarshal([]byte(txt), &ctrl) == nil && ctrl["type"] == "proxy_tcp_connect" {
				_ = conn.SendControl(r.Context(), map[string]any{
					"type":     "proxy_tcp_connected",
					"streamId": ctrl["streamId"],
				}, "s")
			}
		}
	}))
	defer wsSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tunnel := NewTCPTunnelClient(wsSrv.URL, "", "h1")
	if err := tunnel.Connect(ctx); err != nil {
		t.Fatalf("tunnel.Connect: %v", err)
	}
	defer tunnel.Close()
	proxyAddr, closeProxy, err := StartLocalHTTPProxyServer(ctx, tunnel, "127.0.0.1", 0)
	if err != nil {
		t.Fatalf("StartLocalHTTPProxyServer: %v", err)
	}
	defer closeProxy()

	// 1. CONNECT with pipelined bytes right after headers (no race)
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\nPIPELINED-DATA")
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200 Connection Established") {
		t.Fatalf("CONNECT line=%q err=%v", line, err)
	}
	_, _ = br.ReadString('\n')
	_ = c.Close()

	// 2. Chunked plain HTTP POST preserves Transfer-Encoding: chunked
	c2, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c2, "POST http://example.com/up HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n")
	time.Sleep(80 * time.Millisecond)
	_ = c2.Close()

	mu.Lock()
	plain := gotPlain.String()
	tun := gotTunnel.String()
	mu.Unlock()
	if !strings.Contains(tun, "PIPELINED-DATA") {
		t.Fatalf("expected PIPELINED-DATA in tunnel, got %q", tun)
	}
	if !strings.Contains(strings.ToLower(plain), "transfer-encoding: chunked") || !strings.Contains(plain, "hello") {
		t.Fatalf("expected chunked framing preserved, got %q", plain)
	}
}

func TestTCPTunnelAndExecHeartbeatStalledWrite(t *testing.T) {
	origInterval, origTimeout, origWriteTO := execHBInterval, execHBTimeout, execHBWriteTimeout
	origPInt, origPTo, origPWTO := proxyHBInterval, proxyHBTimeout, proxyHBWriteTimeout
	execHBInterval = 20 * time.Millisecond
	execHBTimeout = 60 * time.Millisecond
	execHBWriteTimeout = 40 * time.Millisecond
	proxyHBInterval = 20 * time.Millisecond
	proxyHBTimeout = 60 * time.Millisecond
	proxyHBWriteTimeout = 40 * time.Millisecond
	defer func() {
		execHBInterval = origInterval
		execHBTimeout = origTimeout
		execHBWriteTimeout = origWriteTO
		proxyHBInterval = origPInt
		proxyHBTimeout = origPTo
		proxyHBWriteTimeout = origPWTO
	}()

	stallCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/exec-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Read exec_start, reply exec_started, then stop reading so heartbeat times out.
		_, _, _ = conn.ReadMessage(r.Context())
		_ = conn.SendText(r.Context(), `{"type":"exec_started","capabilities":{"stdinEof":true}}`)
		<-stallCh
	}))
	defer func() {
		close(stallCh)
		srv.Close()
	}()

	env, _, _ := newTestClientEnv(t, srv.URL, "secret")
	env.Streams.In = strings.NewReader("")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	code, err := RunStreamExec(ctx, env, "h1", "sleep 5", ExecOptions{Mode: "stream", TimeoutMs: 3000}, time.Now())
	if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
		t.Fatalf("RunStreamExec hung on stalled heartbeat/close: %v (code=%d err=%v)", elapsed, code, err)
	}

	proxyStall := make(chan struct{})
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-proxyStall
	}))
	defer func() {
		close(proxyStall)
		proxySrv.Close()
	}()

	tun := NewTCPTunnelClient(proxySrv.URL, "secret", "h1")
	tCtx, tCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer tCancel()
	if err := tun.Connect(tCtx); err != nil {
		t.Fatalf("tun.Connect: %v", err)
	}
	defer tun.Close()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		tun.mu.Lock()
		c := tun.conn
		tun.mu.Unlock()
		if c == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tun.mu.Lock()
	c := tun.conn
	tun.mu.Unlock()
	if c != nil {
		t.Fatal("expected stalled TCPTunnelClient heartbeat to close connection promptly")
	}
}

func TestTCPTunnelClientSlowConsumerIsolation(t *testing.T) {
	origInt, origTO := proxyHBInterval, proxyHBTimeout
	proxyHBInterval = 40 * time.Millisecond
	proxyHBTimeout = 2 * time.Second
	defer func() {
		proxyHBInterval = origInt
		proxyHBTimeout = origTO
	}()

	var mu sync.Mutex
	var proxyQuery string
	var closedByClient []map[string]any
	pongCount := 0
	var serverConn *protocol.Conn

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxyQuery = r.URL.RawQuery
		mu.Unlock()

		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		mu.Lock()
		serverConn = conn
		mu.Unlock()

		_ = conn.SendText(r.Context(), protocol.WSPrefixJSON+`{"type":"registered","capabilities":{"maxProxyChunk":65536}}`)

		for {
			isBin, msg, err := conn.ReadMessage(r.Context())
			if err != nil {
				return
			}
			if isBin {
				continue
			}
			str := strings.TrimPrefix(string(msg), protocol.WSPrefixJSON)
			var ctrl map[string]any
			if json.Unmarshal([]byte(str), &ctrl) != nil {
				continue
			}
			switch ctrl["type"] {
			case "ping":
				mu.Lock()
				pongCount++
				mu.Unlock()
				_ = conn.SendText(r.Context(), protocol.WSPrefixJSON+`{"type":"pong"}`)
			case "proxy_tcp_connect":
				sid, _ := ctrl["streamId"].(string)
				_ = conn.SendText(r.Context(), protocol.WSPrefixJSON+`{"type":"proxy_tcp_connected","streamId":"`+sid+`"}`)
			case "proxy_tcp_close":
				mu.Lock()
				closedByClient = append(closedByClient, ctrl)
				mu.Unlock()
			}
		}
	}))
	defer srv.Close()

	tun := NewTCPTunnelClient(srv.URL, "secret", "h-iso")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tun.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer tun.Close()

	// Wait for registered maxProxyChunk negotiation to take effect.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if tun.currentChunkBytes() == protocol.MaxProxyChunkBytes {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := tun.currentChunkBytes(); got != protocol.MaxProxyChunkBytes {
		t.Fatalf("currentChunkBytes = %d, want %d", got, protocol.MaxProxyChunkBytes)
	}

	slowGate := make(chan struct{})
	defer close(slowGate)
	slowStarted := make(chan struct{}, 1)
	slowClosed := make(chan string, 1)
	slowStream := tun.OpenStream(
		ctx,
		"127.0.0.1",
		9001,
		func([]byte) {
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			<-slowGate
		},
		func(reason string) {
			select {
			case slowClosed <- reason:
			default:
			}
		},
		nil,
	)

	var fastBuf bytes.Buffer
	var fastMu sync.Mutex
	fastConnected := make(chan struct{}, 1)
	fastClosed := make(chan string, 1)
	fastStream := tun.OpenStream(
		ctx,
		"127.0.0.1",
		9002,
		func(b []byte) {
			fastMu.Lock()
			fastBuf.Write(b)
			fastMu.Unlock()
		},
		func(reason string) {
			select {
			case fastClosed <- reason:
			default:
			}
		},
		func() {
			select {
			case fastConnected <- struct{}{}:
			default:
			}
		},
	)
	<-fastConnected

	mu.Lock()
	sc := serverConn
	mu.Unlock()
	if sc == nil {
		t.Fatal("serverConn missing")
	}

	// Send first frame to slowStream to park its drain goroutine on slowGate.
	firstPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, slowStream.id, []byte("first"))
	_ = sc.SendBinary(ctx, firstPkt)
	<-slowStarted

	// Flood > DefaultStreamQueueMaxBytes (4 MiB) to overflow ONLY slowStream.
	floodChunk := bytes.Repeat([]byte("S"), 512*1024)
	floodPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, slowStream.id, floodChunk)
	for i := 0; i < 10; i++ {
		_ = sc.SendBinary(ctx, floodPkt)
	}

	select {
	case reason := <-slowClosed:
		if !strings.Contains(reason, "overflow") {
			t.Fatalf("unexpected slowStream close reason: %q", reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slowStream overflow close")
	}

	// Fast stream and heartbeat must continue unaffected.
	fastPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, fastStream.id, []byte("fast-ok"))
	_ = sc.SendBinary(ctx, fastPkt)

	fastDeadline := time.Now().Add(time.Second)
	for time.Now().Before(fastDeadline) {
		fastMu.Lock()
		got := fastBuf.String()
		fastMu.Unlock()
		if got == "fast-ok" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fastMu.Lock()
	gotFast := fastBuf.String()
	fastMu.Unlock()
	if gotFast != "fast-ok" {
		t.Fatalf("fastStream output = %q, want fast-ok", gotFast)
	}
	select {
	case r := <-fastClosed:
		t.Fatalf("fastStream unexpectedly closed: %q", r)
	default:
	}

	mu.Lock()
	pq := proxyQuery
	closedList := append([]map[string]any(nil), closedByClient...)
	pongs := pongCount
	mu.Unlock()

	if !strings.Contains(pq, "maxProxyChunk=65536") {
		t.Fatalf("proxy-ws query %q missing maxProxyChunk=65536", pq)
	}
	if len(closedList) != 1 || closedList[0]["streamId"] != slowStream.id || closedList[0]["code"] != "ENOBUFS" {
		t.Fatalf("expected only slowStream evicted with ENOBUFS, got %+v", closedList)
	}
	if pongs == 0 {
		// Wait briefly for at least one ping under short interval
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		pongs = pongCount
		mu.Unlock()
		if pongs == 0 {
			t.Fatalf("expected heartbeat ping loop to stay active during slow stream")
		}
	}
}
