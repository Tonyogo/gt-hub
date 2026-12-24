package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestIsLanClientAddress(t *testing.T) {
	accept := []string{
		"127.0.0.1",
		"127.0.0.1:54321",
		"::ffff:192.168.1.5",
		"10.0.0.1",
		"172.16.5.4",
		"100.64.0.1",
		"169.254.1.2",
		"::1",
		"[::1]:8080",
		"fc00::1",
		"fe80::1%en0",
	}
	for _, addr := range accept {
		if !IsLanClientAddress(addr) {
			t.Errorf("expected IsLanClientAddress(%q) = true, got false", addr)
		}
	}

	reject := []string{
		"",
		"8.8.8.8",
		"1.1.1.1:443",
		"172.32.0.1",
		"100.128.0.1",
		"2001:db8::1",
	}
	for _, addr := range reject {
		if IsLanClientAddress(addr) {
			t.Errorf("expected IsLanClientAddress(%q) = false, got true", addr)
		}
	}
}

func TestParseCloudflareTraceAndIpifyAndCookie(t *testing.T) {
	cfTrace := "fl=123f\nip=203.0.113.9\nts=1700000000\nloc=SG\ncolo=SIN\n"
	ip, loc, colo := ParseCloudflareTrace(cfTrace)
	if ip != "203.0.113.9" || loc != "SG" || colo != "SIN" {
		t.Fatalf("unexpected cloudflare parse: ip=%q loc=%q colo=%q", ip, loc, colo)
	}

	if got := ParseIpifyJSON(`{"ip":"198.51.100.42"}`); got != "198.51.100.42" {
		t.Fatalf("ParseIpifyJSON = %q, want 198.51.100.42", got)
	}
	if got := ParseIpifyJSON(`{"ip":"not-an-ip"}`); got != "" {
		t.Fatalf("ParseIpifyJSON invalid = %q, want empty", got)
	}

	stripped := StripProxySessionCookie("foo=bar; gt_proxy_session=secret.token.sig; theme=dark")
	if stripped != "foo=bar; theme=dark" {
		t.Fatalf("StripProxySessionCookie = %q, want foo=bar; theme=dark", stripped)
	}
	if only := StripProxySessionCookie("gt_proxy_session=only"); only != "" {
		t.Fatalf("StripProxySessionCookie(only) = %q, want empty", only)
	}
}

func TestProxyBridgeHTTPMultiplexing(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	var capturedStart map[string]any
	var capturedReqBody bytes.Buffer
	var reqDone = make(chan struct{})
	var reqMu sync.Mutex

	agentPeer.onControl = func(ctrl map[string]any) {
		reqMu.Lock()
		defer reqMu.Unlock()
		switch ctrl["type"] {
		case "proxy_http_start":
			capturedStart = ctrl
		case "proxy_http_req_end":
			reqID, _ := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("proxy-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(201),
					"headers": map[string]any{
						"Content-Type":      "text/plain",
						"Transfer-Encoding": "chunked",
						"X-Upstream":        "ok",
					},
				})
				pb.HandleAgentBinaryFrame("proxy-host", protocol.BinaryPacket{
					MsgType: protocol.MsgProxyHTTPResBody,
					ID:      reqID,
					Payload: []byte("pong-"),
				})
				pb.HandleAgentBinaryFrame("proxy-host", protocol.BinaryPacket{
					MsgType: protocol.MsgProxyHTTPResBody,
					ID:      reqID,
					Payload: []byte("body"),
				})
				pb.HandleAgentControlMessage("proxy-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				})
				close(reqDone)
			}()
		}
	}
	agentPeer.onBinary = func(raw []byte) {
		if pkt, ok := protocol.DecodeBinaryPacket(raw); ok && pkt.MsgType == protocol.MsgProxyHTTPReqBody {
			reqMu.Lock()
			capturedReqBody.Write(pkt.Payload)
			reqMu.Unlock()
		}
	}

	_, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "proxy-host",
		Name:      "proxy-node",
		AgentPeer: agentPeer,
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/proxy/proxy-host/port/3000/hello?x=1", strings.NewReader("payload-body"))
	req.Header.Set("Cookie", "a=1; gt_proxy_session=secret; b=2")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("X-Admin-Key", "should-strip")
	rec := httptest.NewRecorder()

	pb.HandleHTTPProxyRequest(rec, req, HTTPProxyOpts{
		HostID:    "proxy-host",
		TargetURL: "http://127.0.0.1:3000/hello?x=1",
	})

	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTP proxy response")
	}

	if rec.Code != 201 {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	if rec.Body.String() != "pong-body" {
		t.Fatalf("body = %q, want pong-body", rec.Body.String())
	}
	if rec.Header().Get("X-Upstream") != "ok" {
		t.Fatalf("missing X-Upstream header")
	}
	if rec.Header().Get("Transfer-Encoding") != "" {
		t.Fatalf("hop-by-hop Transfer-Encoding should be stripped")
	}

	reqMu.Lock()
	defer reqMu.Unlock()
	if capturedReqBody.String() != "payload-body" {
		t.Fatalf("captured req body = %q, want payload-body", capturedReqBody.String())
	}
	hdrs, _ := capturedStart["headers"].(map[string]string)
	if hdrs["cookie"] != "a=1; b=2" {
		t.Fatalf("outbound cookie = %q, want 'a=1; b=2'", hdrs["cookie"])
	}
	if _, exists := hdrs["connection"]; exists {
		t.Fatal("outbound hop-by-hop connection header should be stripped")
	}
	if _, exists := hdrs["x-admin-key"]; exists {
		t.Fatal("outbound x-admin-key header should be stripped by default")
	}
}

func TestProxyBridgeTCPDataChannelsAndRPCs(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "tcp-host",
		Name:      "tcp-node",
		AgentPeer: agentPeer,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Register session and 17 agent-data channels (17th should close 1008 due to cap 16)
	pb.RegisterAgentSession("tcp-host", "sess-1")
	chCtx, chCancel := context.WithCancel(context.Background())
	defer chCancel()
	var dataPeers []*mockPeer
	for i := 0; i < 16; i++ {
		dp := newMockPeer(protocol.Capabilities{BinaryControl: true})
		r := httptest.NewRequest(http.MethodGet, "/api/terminal/agent-data-ws?hostId=tcp-host&sessionId=sess-1&channelId="+string(rune('a'+i)), nil)
		go pb.HandleAgentDataConnection(chCtx, dp, r)
		dataPeers = append(dataPeers, dp)
	}
	// Deterministically wait for all 16 channels to register before testing the 17th cap
	regDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(regDeadline) {
		pb.mu.Lock()
		n := len(pb.hostDataChannels["tcp-host"])
		pb.mu.Unlock()
		if n == 16 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	dp17 := newMockPeer(protocol.Capabilities{BinaryControl: true})
	r17 := httptest.NewRequest(http.MethodGet, "/api/terminal/agent-data-ws?hostId=tcp-host&sessionId=sess-1&channelId=q", nil)
	pb.HandleAgentDataConnection(chCtx, dp17, r17)
	if !dp17.closed || dp17.closeCode != 1008 {
		t.Fatalf("17th data channel should close with 1008, got closed=%v code=%d", dp17.closed, dp17.closeCode)
	}

	// Open TCP stream via CLI peer or OpenLocalTcpStream: verify it selects a data channel
	var dataChanUsed *mockPeer
	for _, dp := range dataPeers {
		dp.onControl = func(ctrl map[string]any) {
			if ctrl["type"] == "proxy_tcp_connect" {
				streamID, _ := ctrl["streamId"].(string)
				dataChanUsed = dp
				go func() {
					pb.HandleAgentControlMessage("tcp-host", map[string]any{
						"type":     "proxy_tcp_connected",
						"streamId": streamID,
					})
					pb.HandleAgentBinaryFrame("tcp-host", protocol.BinaryPacket{
						MsgType: protocol.MsgProxyTCPData,
						ID:      streamID,
						Payload: []byte("echo-back"),
					})
					pb.HandleAgentControlMessage("tcp-host", map[string]any{
						"type":     "proxy_tcp_close",
						"streamId": streamID,
					})
				}()
			}
		}
	}

	gotData := make(chan string, 1)
	closedCh := make(chan struct{}, 1)
	handle, status, err := pb.OpenLocalTCPStream("tcp-host", "127.0.0.1", 8080, TCPStreamConsumer{
		OnConnected: func() {},
		OnData: func(payload []byte) {
			gotData <- string(payload)
		},
		OnClose: func(errMsg, code string) {
			closedCh <- struct{}{}
		},
	})
	if err != nil || status != 0 || handle == nil {
		t.Fatalf("OpenLocalTCPStream failed: err=%v status=%d", err, status)
	}

	select {
	case d := <-gotData:
		if d != "echo-back" {
			t.Fatalf("got %q, want echo-back", d)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for TCP data")
	}
	<-closedCh
	if dataChanUsed == nil {
		t.Fatal("expected TCP stream to select an agent-data-ws channel")
	}

	// Disconnect data channels before testing control-channel RPCs and egress
	for _, dp := range dataPeers {
		_ = dp.Close(1000, "done")
	}
	time.Sleep(30 * time.Millisecond)

	// Test ping, listPorts, probeTargets, and 60s egress cache
	agentPeer.onControl = func(ctrl map[string]any) {
		switch ctrl["type"] {
		case "proxy_net_ping":
			pb.HandleAgentControlMessage("tcp-host", map[string]any{
				"type":           "proxy_net_ping_res",
				"reqId":          ctrl["reqId"],
				"agentTimestamp": float64(123456),
			})
		case "proxy_list_ports":
			pb.HandleAgentControlMessage("tcp-host", map[string]any{
				"type":    "proxy_list_ports_res",
				"reqId":   ctrl["reqId"],
				"success": true,
				"ports":   []any{map[string]any{"port": float64(8080), "address": "127.0.0.1", "process": "node"}},
			})
		case "proxy_net_probe":
			pb.HandleAgentControlMessage("tcp-host", map[string]any{
				"type":    "proxy_net_probe_res",
				"reqId":   ctrl["reqId"],
				"success": true,
				"results": []any{map[string]any{"url": "https://1.1.1.1", "ok": true, "statusCode": float64(200), "latencyMs": float64(12)}},
			})
		case "proxy_http_start":
			reqID, _ := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("tcp-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(200),
				})
				pb.HandleAgentBinaryFrame("tcp-host", protocol.BinaryPacket{
					MsgType: protocol.MsgProxyHTTPResBody,
					ID:      reqID,
					Payload: []byte("ip=198.51.100.7\nloc=US\ncolo=SJC\n"),
				})
				pb.HandleAgentControlMessage("tcp-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				})
			}()
		}
	}

	rtt, ts, _, err := pb.PingAgent(context.Background(), "tcp-host", time.Second)
	if err != nil || ts != 123456 || rtt < 0 {
		t.Fatalf("PingAgent failed: rtt=%d ts=%d err=%v", rtt, ts, err)
	}
	ports, _, err := pb.ListListeningPorts(context.Background(), "tcp-host", time.Second)
	if err != nil || len(ports) != 1 || ports[0].Port != 8080 {
		t.Fatalf("ListListeningPorts failed: ports=%+v err=%v", ports, err)
	}
	probes, _, err := pb.ProbeTargets(context.Background(), "tcp-host", nil, time.Second)
	if err != nil || len(probes) != 1 || !probes[0].OK {
		t.Fatalf("ProbeTargets failed: probes=%+v err=%v", probes, err)
	}

	egress1, _, err := pb.GetEgressIP(context.Background(), "tcp-host", false)
	if err != nil || egress1.IP != "198.51.100.7" || egress1.Source != "cloudflare" {
		t.Fatalf("GetEgressIP 1 failed: info=%+v err=%v", egress1, err)
	}
	// Disconnect data channels and verify cache hit without triggering agent RPC
	for _, dp := range dataPeers {
		_ = dp.Close(1000, "done")
	}
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "proxy_http_start" {
			t.Fatal("expected GetEgressIP cache hit within 60s")
		}
	}
	egress2, _, err := pb.GetEgressIP(context.Background(), "tcp-host", false)
	if err != nil || egress2.IP != "198.51.100.7" {
		t.Fatalf("GetEgressIP cached failed: info=%+v err=%v", egress2, err)
	}

	for _, dp := range dataPeers {
		_ = dp.Close(1000, "cleanup")
	}
}

func TestHTTPForwardProxyConnectAndHTTP(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "fwd-host",
		Name:      "fwd-node",
		AgentPeer: agentPeer,
	})
	if err != nil {
		t.Fatal(err)
	}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("inner-ok"))
	})

	fp := NewHTTPForwardProxy(true, true, "top-secret", hm, pb)
	defer fp.CloseAll()
	handler := fp.WrapHandler(inner)

	// 1. Normal relative request goes to inner
	reqNorm := httptest.NewRequest(http.MethodGet, "/health", nil)
	recNorm := httptest.NewRecorder()
	handler.ServeHTTP(recNorm, reqNorm)
	if recNorm.Body.String() != "inner-ok" {
		t.Fatalf("relative request got %q, want inner-ok", recNorm.Body.String())
	}

	// 2. Non-LAN request with lanNoAuth=true and wrong/missing password rejected (407)
	reqNonLan := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)
	reqNonLan.RemoteAddr = "8.8.8.8:12345"
	credsBad := base64.StdEncoding.EncodeToString([]byte("fwd-node:wrong"))
	reqNonLan.Header.Set("Proxy-Authorization", "Basic "+credsBad)
	recNonLan := httptest.NewRecorder()
	handler.ServeHTTP(recNonLan, reqNonLan)
	if recNonLan.Code != http.StatusProxyAuthRequired {
		t.Fatalf("non-LAN bad auth status = %d, want 407", recNonLan.Code)
	}

	// 3. Real HTTP server for CONNECT tunnel + CloseAll
	agentPeer.onControl = func(ctrl map[string]any) {
		switch ctrl["type"] {
		case "proxy_tcp_connect":
			streamID, _ := ctrl["streamId"].(string)
			go pb.HandleAgentControlMessage("fwd-host", map[string]any{
				"type":     "proxy_tcp_connected",
				"streamId": streamID,
			})
		case "proxy_http_start":
			reqID, _ := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("fwd-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(200),
				})
				pb.HandleAgentBinaryFrame("fwd-host", protocol.BinaryPacket{
					MsgType: protocol.MsgProxyHTTPResBody,
					ID:      reqID,
					Payload: []byte("proxied-http"),
				})
				pb.HandleAgentControlMessage("fwd-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				})
			}()
		}
	}

	// LAN absolute URL without secret password succeeds
	reqLan := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
	reqLan.RemoteAddr = "192.168.1.50:2345"
	credsLan := base64.StdEncoding.EncodeToString([]byte("fwd-node:"))
	reqLan.Header.Set("Proxy-Authorization", "Basic "+credsLan)
	recLan := httptest.NewRecorder()
	handler.ServeHTTP(recLan, reqLan)
	if recLan.Code != 200 || recLan.Body.String() != "proxied-http" {
		t.Fatalf("LAN forward HTTP got code=%d body=%q", recLan.Code, recLan.Body.String())
	}

	// CONNECT test over real httptest.Server
	ts := httptest.NewServer(handler)
	defer ts.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	credsGood := base64.StdEncoding.EncodeToString([]byte("fwd-node:top-secret"))
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: Basic "+credsGood+"\r\n\r\n")
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200 Connection Established") {
		t.Fatalf("CONNECT response = %q (err=%v)", statusLine, err)
	}
	// Consume blank line
	_, _ = br.ReadString('\n')

	if fp.ActiveConnectCount() == 0 {
		t.Fatal("expected active CONNECT tunnel count > 0")
	}
	fp.CloseAll()
	time.Sleep(30 * time.Millisecond)
	if fp.ActiveConnectCount() != 0 {
		t.Fatalf("expected ActiveConnectCount == 0 after CloseAll, got %d", fp.ActiveConnectCount())
	}
}

func TestHTTPProxyTargetedCredentialStripping(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)
	const hubSecret = "super-hub-secret"
	pb.SetHubSecretKey(hubSecret)

	var mu sync.Mutex
	var seenHeaders []map[string]string
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "proxy_http_start" {
			hdrs := map[string]string{}
			if m, ok := ctrl["headers"].(map[string]string); ok {
				for k, v := range m {
					hdrs[k] = v
				}
			}
			mu.Lock()
			seenHeaders = append(seenHeaders, hdrs)
			mu.Unlock()
			reqID, _ := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("strip-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(200),
					"headers":    map[string]any{},
				})
				pb.HandleAgentControlMessage("strip-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				})
			}()
		}
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "strip-host", AgentPeer: agentPeer})

	cases := []struct {
		name      string
		auth      string
		wantAuth  string
	}{
		{"matching Bearer stripped", "Bearer " + hubSecret, ""},
		{"lowercase bearer extra space stripped", "bearer   " + hubSecret, ""},
		{"non-matching Bearer preserved", "Bearer other-token", "Bearer other-token"},
		{"Basic preserved", "Basic dXNlcjpwYXNz", "Basic dXNlcjpwYXNz"},
	}

	for i, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("Authorization", tc.auth)
		req.Header.Set("x-admin-key", hubSecret)
		req.Header.Set("x-gt-custom", "secret-meta")
		rec := httptest.NewRecorder()
		pb.HandleHTTPProxyRequest(rec, req, HTTPProxyOpts{
			HostID:                "strip-host",
			TargetURL:             "http://127.0.0.1:8080/test",
			PreserveCustomHeaders: true,
		})
		mu.Lock()
		got := seenHeaders[i]
		mu.Unlock()
		if got["authorization"] != tc.wantAuth {
			t.Fatalf("%s: authorization = %q, want %q", tc.name, got["authorization"], tc.wantAuth)
		}
		if _, exists := got["x-admin-key"]; exists {
			t.Fatalf("%s: x-admin-key was not stripped", tc.name)
		}
		if _, exists := got["x-gt-custom"]; exists {
			t.Fatalf("%s: x-gt-custom was not stripped", tc.name)
		}
	}
}

type dataReadMockPeer struct {
	*mockPeer
}

func (d *dataReadMockPeer) ReadMessage(ctx context.Context) (bool, []byte, error) {
	select {
	case <-ctx.Done():
		return false, nil, ctx.Err()
	case <-d.closeCh:
		return false, nil, io.EOF
	}
}

func TestAgentDataChannelHeartbeatTimeout(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)
	pb.dataHBInterval = 40 * time.Millisecond
	pb.dataHBTimeout = 120 * time.Millisecond

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "hb-host", AgentPeer: agentPeer})
	pb.RegisterAgentSession("hb-host", "sess-hb")

	pingSeen := make(chan struct{}, 1)
	dataPeer := &dataReadMockPeer{mockPeer: newMockPeer(protocol.Capabilities{BinaryControl: true})}
	dataPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "ping" {
			select {
			case pingSeen <- struct{}{}:
			default:
			}
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/terminal/agent-data-ws?hostId=hb-host&sessionId=sess-hb&channelId=1", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pb.HandleAgentDataConnection(context.Background(), dataPeer, req)
	}()

	select {
	case <-pingSeen:
	case <-time.After(time.Second):
		t.Fatal("expected ping on idle agent-data-ws channel")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected idle heartbeat timeout to close agent-data-ws channel")
	}
	if dataPeer.IsOpen() {
		t.Fatal("expected dataPeer to be closed on idle timeout")
	}
	if dataPeer.closeCode != websocket.StatusGoingAway {
		t.Fatalf("close code = %d, want %d", dataPeer.closeCode, websocket.StatusGoingAway)
	}
	pb.mu.Lock()
	remaining := len(pb.hostDataChannels["hb-host"])
	pb.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining hostDataChannels slots, got %d", remaining)
	}
}

func TestHTTPProxyHeaderTimeoutAndMidStreamErrorAndWriteError(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	pb := NewProxyBridge(hm)

	// 1. Header timeout -> 504 + abort
	abortCh := make(chan string, 2)
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "proxy_http_abort" {
			abortCh <- ctrl["reqId"].(string)
		}
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "to-host", AgentPeer: agentPeer})

	rec := httptest.NewRecorder()
	pb.HandleHTTPProxyRequest(rec, httptest.NewRequest(http.MethodGet, "/slow", nil), HTTPProxyOpts{
		HostID:    "to-host",
		TargetURL: "http://127.0.0.1:8080/slow",
		TimeoutMs: 60,
	})
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 on header timeout, got %d", rec.Code)
	}
	select {
	case <-abortCh:
	case <-time.After(time.Second):
		t.Fatal("expected proxy_http_abort on header timeout")
	}

	// 2. Mid-stream error -> panic(http.ErrAbortHandler)
	agentPeer2 := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer2.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "proxy_http_start" {
			reqID := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("err-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(200),
					"headers":    map[string]any{},
				})
				pb.HandleAgentControlMessage("err-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
					"error": "upstream reset",
				})
			}()
		}
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "err-host", AgentPeer: agentPeer2})

	var panickedVal any
	func() {
		defer func() { panickedVal = recover() }()
		pb.HandleHTTPProxyRequest(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/mid", nil), HTTPProxyOpts{
			HostID:    "err-host",
			TargetURL: "http://127.0.0.1:8080/mid",
		})
	}()
	if panickedVal != http.ErrAbortHandler {
		t.Fatalf("expected panic(http.ErrAbortHandler), got %v", panickedVal)
	}

	// 3. Downstream write error -> sends proxy_http_abort
	abortCh3 := make(chan struct{}, 1)
	agentPeer3 := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer3.onControl = func(ctrl map[string]any) {
		switch ctrl["type"] {
		case "proxy_http_start":
			reqID := ctrl["reqId"].(string)
			go func() {
				pb.HandleAgentControlMessage("dw-host", map[string]any{
					"type":       "proxy_http_headers",
					"reqId":      reqID,
					"statusCode": float64(200),
					"headers":    map[string]any{},
				})
				pb.HandleAgentBinaryFrame("dw-host", protocol.BinaryPacket{
					MsgType: protocol.MsgProxyHTTPResBody,
					ID:      reqID,
					Payload: []byte("hello"),
				})
				pb.HandleAgentControlMessage("dw-host", map[string]any{
					"type":  "proxy_http_end",
					"reqId": reqID,
				})
			}()
		case "proxy_http_abort":
			select {
			case abortCh3 <- struct{}{}:
			default:
			}
		}
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "dw-host", AgentPeer: agentPeer3})
	pb.HandleHTTPProxyRequest(&failingResponseWriter{hdr: make(http.Header)}, httptest.NewRequest(http.MethodGet, "/dw", nil), HTTPProxyOpts{
		HostID:    "dw-host",
		TargetURL: "http://127.0.0.1:8080/dw",
	})
	select {
	case <-abortCh3:
	case <-time.After(time.Second):
		t.Fatal("expected proxy_http_abort on downstream write error")
	}
}

type failingResponseWriter struct {
	hdr http.Header
}

func (f *failingResponseWriter) Header() http.Header         { return f.hdr }
func (f *failingResponseWriter) WriteHeader(int)             {}
func (f *failingResponseWriter) Write([]byte) (int, error)   { return 0, io.ErrClosedPipe }
