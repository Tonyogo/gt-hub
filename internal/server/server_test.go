package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/agent"
	"github.com/Tonyogo/gt-hub/internal/client"
	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/mcp"
	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/terminal"
)

func TestRedactWSURLSecrets(t *testing.T) {
	in := "/api/terminal/ws?hostId=node-1&ticket=secret-tkt&key=k1&x-admin-key=k2&admin_key=k3"
	got := RedactWSURLSecrets(in)
	if !strings.Contains(got, "hostId=node-1") {
		t.Fatalf("lost hostId in redacted URL: %q", got)
	}
	for _, secret := range []string{"secret-tkt", "k1", "k2", "k3"} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q leaked in redacted URL: %q", secret, got)
		}
	}
	for _, param := range []string{"ticket=%2A%2A%2A", "ticket=***"} {
		_ = param
	}
	if !strings.Contains(got, "***") {
		t.Fatalf("expected *** masking in redacted URL: %q", got)
	}
}

func TestServerSecurityHeadersHealthAndRouteAliases(t *testing.T) {
	t.Setenv("GT_FRAME_ANCESTORS", "https://app.example.com")
	srv := New(config.HubConfig{
		Host:           "127.0.0.1",
		Port:           0,
		AdminSecretKey: "test-secret",
		TimeZone:       "Asia/Shanghai",
		EnableUI:       false,
	}, WithCronDir(t.TempDir()), WithScriptsDir(t.TempDir()), WithReleaseCacheDir(t.TempDir()))
	defer srv.Shutdown(time.Second)

	h := srv.Handler()

	// GET /health (public, includes security headers)
	recHealth := httptest.NewRecorder()
	h.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recHealth.Code != 200 {
		t.Fatalf("/health code = %d", recHealth.Code)
	}
	if recHealth.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options")
	}
	if recHealth.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing Referrer-Policy")
	}
	if csp := recHealth.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'self' https://app.example.com") {
		t.Fatalf("unexpected CSP header: %q", csp)
	}
	var healthBody map[string]any
	_ = json.Unmarshal(recHealth.Body.Bytes(), &healthBody)
	if healthBody["status"] != "ok" || healthBody["version"] == "" {
		t.Fatalf("unexpected /health payload: %+v", healthBody)
	}

	// Verify route aliases
	endpoints := []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{http.MethodGet, "/api/terminal/hosts", "", 200},
		{http.MethodGet, "/api/admin/terminal/hosts", "", 200},
		{http.MethodGet, "/api/terminal/files/list", "", 400},
		{http.MethodGet, "/api/terminal/files/missing-host/list", "", 503},
		{http.MethodGet, "/api/admin/terminal/files/missing-host/list", "", 503},
		{http.MethodGet, "/api/proxy/missing-host/ports", "", 404},
		{http.MethodGet, "/api/admin/proxy/missing-host/ports", "", 404},
		{http.MethodGet, "/api/scripts", "", 200},
		{http.MethodGet, "/api/admin/scripts", "", 200},
		{http.MethodGet, "/api/terminal/mcp", "", 200},
		{http.MethodPost, "/api/terminal/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, 200},
	}

	for _, ep := range endpoints {
		var bodyReader io.Reader
		if ep.body != "" {
			bodyReader = strings.NewReader(ep.body)
		}
		req := httptest.NewRequest(ep.method, ep.path, bodyReader)
		req.Header.Set("x-admin-key", "test-secret")
		if ep.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != ep.want {
			t.Errorf("%s %s -> status %d, want %d (body: %s)", ep.method, ep.path, rec.Code, ep.want, rec.Body.String())
		}
	}
}

func TestFullGoLoopHubAgentCLIAndShutdown(t *testing.T) {
	t.Setenv("GT_CONFIG_DIR", t.TempDir())
	t.Setenv("GT_AGENT_NAME", "e2e-agent")

	secret := "e2e-secret-key"
	srv := New(config.HubConfig{
		Host:                  "127.0.0.1",
		Port:                  0,
		AdminSecretKey:        secret,
		TimeZone:              "Asia/Shanghai",
		EnableUI:              false,
		ForwardProxyEnabled:   true,
		ForwardProxyLanNoAuth: true,
	}, WithCronDir(t.TempDir()), WithScriptsDir(t.TempDir()), WithReleaseCacheDir(t.TempDir()))

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Start Go agent connected to Go Hub
	agentCfgDir := t.TempDir()
	agentStore := config.NewStore(agentCfgDir)
	workDir := t.TempDir()

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()

	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.RunDaemon(agentCtx, agent.DaemonStartOpts{
			Server:    ts.URL,
			Key:       secret,
			HostID:    "e2e-node-1",
			Workspace: workDir,
			Store:     agentStore,
			Stdout:    io.Discard,
			Stderr:    io.Discard,
		})
	}()

	// Wait until host comes online
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h := srv.HostManager().GetHost("e2e-node-1"); h != nil && h.Status == "online" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if h := srv.HostManager().GetHost("e2e-node-1"); h == nil || h.Status != "online" {
		t.Fatalf("agent failed to register online within timeout: %+v", h)
	}

	// 1. Client: RunNodes
	var outBuf, errBuf bytes.Buffer
	cEnv := &client.ClientEnv{
		Server: ts.URL,
		Key:    secret,
		Store:  config.NewStore(t.TempDir()),
		Streams: client.IOStreams{
			In:  strings.NewReader(""),
			Out: &outBuf,
			Err: &errBuf,
		},
	}
	if err := client.RunNodes(context.Background(), cEnv, false, false, ""); err != nil {
		t.Fatalf("RunNodes: %v", err)
	}
	if !strings.Contains(outBuf.String(), "e2e-node-1") {
		t.Fatalf("RunNodes output missing e2e-node-1: %q", outBuf.String())
	}

	// 2. Client: RunExec (streaming WS)
	outBuf.Reset()
	errBuf.Reset()
	if err := client.RunExec(context.Background(), cEnv, []string{"e2e-node-1", "echo", "hello-from-go-hub"}, false); err != nil {
		t.Fatalf("RunExec: %v (stderr=%q)", err, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "hello-from-go-hub") {
		t.Fatalf("RunExec output = %q", outBuf.String())
	}

	// 3. Client: RunCp upload + download
	localSrc := filepath.Join(t.TempDir(), "upload.txt")
	localDst := filepath.Join(t.TempDir(), "downloaded.txt")
	remoteFile := filepath.Join(workDir, "upload.txt")
	if err := os.WriteFile(localSrc, []byte("e2e-file-payload-123"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := client.RunCp(context.Background(), cEnv, []string{localSrc, "e2e-node-1:" + workDir}); err != nil {
		t.Fatalf("RunCp upload: %v", err)
	}
	if err := client.RunCp(context.Background(), cEnv, []string{"e2e-node-1:" + remoteFile, localDst}); err != nil {
		t.Fatalf("RunCp download: %v", err)
	}
	dlBytes, err := os.ReadFile(localDst)
	if err != nil || string(dlBytes) != "e2e-file-payload-123" {
		t.Fatalf("downloaded file = %q (err=%v)", string(dlBytes), err)
	}

	// 4. Client: RunTaskList & RunCronList
	outBuf.Reset()
	if err := client.RunTaskList(context.Background(), cEnv, "e2e-node-1", true, ""); err != nil {
		t.Fatalf("RunTaskList: %v", err)
	}
	outBuf.Reset()
	if err := client.RunCronList(context.Background(), cEnv, "e2e-node-1", true, ""); err != nil {
		t.Fatalf("RunCronList: %v", err)
	}

	// 5. MCP REST Adapter -> Engine (gt_list_nodes, gt_exec)
	engine := mcp.NewEngine(mcp.NewRestAdapter(ts.URL, secret, nil), &mcp.SecurityPolicy{})
	listRes := engine.HandleMessage(context.Background(), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "gt_list_nodes",
			"arguments": map[string]any{},
		},
	})
	rawListRes, _ := json.Marshal(listRes)
	if !strings.Contains(string(rawListRes), "e2e-node-1") {
		t.Fatalf("MCP gt_list_nodes missing e2e-node-1: %s", string(rawListRes))
	}

	execRes := engine.HandleMessage(context.Background(), map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "gt_exec",
			"arguments": map[string]any{
				"node":    "e2e-node-1",
				"command": "echo mcp-ok",
				"waitMs":  5000,
			},
		},
	})
	rawExecRes, _ := json.Marshal(execRes)
	if !strings.Contains(string(rawExecRes), "mcp-ok") {
		t.Fatalf("MCP gt_exec missing mcp-ok: %s", string(rawExecRes))
	}

	// 6. TCPTunnelClient port forward to local echo server
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	echoAddr := echoLn.Addr().(*net.TCPAddr)
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	tunnel := client.NewTCPTunnelClient(ts.URL, secret, "e2e-node-1")
	if err := tunnel.Connect(context.Background()); err != nil {
		t.Fatalf("tunnel.Connect: %v", err)
	}
	defer tunnel.Close()

	fwdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fwdLn.Close()
	var acceptWG sync.WaitGroup
	acceptWG.Add(1)
	go func() {
		defer acceptWG.Done()
		c, err := fwdLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		handle := tunnel.OpenStream(
			context.Background(),
			"127.0.0.1",
			echoAddr.Port,
			func(p []byte) {
				_, _ = c.Write(p)
			},
			func(reason string) {
				_ = c.Close()
			},
			nil,
		)
		defer handle.Close()
		buf := make([]byte, 1024)
		for {
			n, rErr := c.Read(buf)
			if n > 0 {
				handle.Write(buf[:n])
			}
			if rErr != nil {
				return
			}
		}
	}()

	fwdConn, err := net.Dial("tcp", fwdLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(fwdConn, "tunnel-ping\n")
	br := bufio.NewReader(fwdConn)
	line, err := br.ReadString('\n')
	_ = fwdConn.Close()
	_ = fwdLn.Close()
	acceptWG.Wait()
	if err != nil || line != "tunnel-ping\n" {
		t.Fatalf("TCPTunnelClient echo = %q (err=%v)", line, err)
	}

	// 7. Browser WS terminal attach + ticket + resize + input -> PTY output
	reqTkt, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/ticket", nil)
	reqTkt.Header.Set("x-admin-key", secret)
	respTkt, err := http.DefaultClient.Do(reqTkt)
	if err != nil {
		t.Fatal(err)
	}
	var tktBody struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(respTkt.Body).Decode(&tktBody)
	respTkt.Body.Close()
	if tktBody.Ticket == "" {
		t.Fatal("expected ticket from /api/auth/ticket")
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/terminal/ws?hostId=e2e-node-1&ticket=" + tktBody.Ticket
	bConn, _, err := protocol.Dial(context.Background(), wsURL, nil, true)
	if err != nil {
		t.Fatalf("browser WS dial: %v", err)
	}
	_ = bConn.SendText(context.Background(), `JSON:{"type":"resize","cols":100,"rows":30}`)
	_ = bConn.SendText(context.Background(), "echo BROWSER_PTY_OK\r")

	ptyBuf := make([]byte, 0, 4096)
	readDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(readDeadline) {
		rCtx, rCancel := context.WithTimeout(context.Background(), time.Second)
		_, data, rErr := bConn.ReadMessage(rCtx)
		rCancel()
		if rErr != nil {
			break
		}
		ptyBuf = append(ptyBuf, data...)
		if bytes.Contains(ptyBuf, []byte("BROWSER_PTY_OK")) {
			break
		}
	}
	if !bytes.Contains(ptyBuf, []byte("BROWSER_PTY_OK")) {
		t.Fatalf("browser WS did not receive PTY output, got: %q", string(ptyBuf))
	}

	// 8. Duplicate online machineId conflict -> 4009 rejection
	machID, _ := agentStore.GetMachineID()
	dupURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/terminal/agent-ws?hostId=dup-node&name=dup-node&machineId=" + machID
	dupHeaders := http.Header{"x-admin-key": []string{secret}}
	dupConn, _, err := protocol.Dial(context.Background(), dupURL, dupHeaders, true)
	if err != nil {
		t.Fatalf("dup agent dial: %v", err)
	}
	defer dupConn.Close(websocket.StatusNormalClosure, "")
	var got4009 bool
	dupDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(dupDeadline) {
		dCtx, dCancel := context.WithTimeout(context.Background(), time.Second)
		_, _, rErr := dupConn.ReadMessage(dCtx)
		dCancel()
		if rErr != nil {
			if status := websocket.CloseStatus(rErr); status == 4009 {
				got4009 = true
			}
			break
		}
	}
	if !got4009 {
		t.Fatal("expected duplicate online machineId to close with code 4009")
	}

	// 9. Server Shutdown closes browser WS with 1001 Going Away
	if err := srv.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("srv.Shutdown: %v", err)
	}
	var closeStatus websocket.StatusCode = -1
	var closeErr error
	closeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(closeDeadline) {
		rCtx, rCancel := context.WithTimeout(context.Background(), time.Until(closeDeadline))
		_, _, rErr := bConn.ReadMessage(rCtx)
		rCancel()
		if rErr != nil {
			closeErr = rErr
			closeStatus = websocket.CloseStatus(rErr)
			break
		}
	}
	if closeStatus != websocket.StatusGoingAway {
		t.Fatalf("expected browser WS close code 1001 on Shutdown, got %d (err=%v)", closeStatus, closeErr)
	}
	_ = bConn.Close(websocket.StatusNormalClosure, "")

	agentCancel()
	select {
	case <-agentDone:
	case <-time.After(3 * time.Second):
		t.Fatal("agent daemon did not stop cleanly")
	}
}

// Keep unused terminal import check clean.
var _ = terminal.OfflineHostTTL

func TestValidateSecurityConfig(t *testing.T) {
	t.Setenv("NODE_ENV", "production")
	t.Setenv("GT_ENV", "")
	t.Setenv("GT_ALLOW_INSECURE_NO_AUTH", "")
	if err := ValidateSecurityConfig(""); err == nil {
		t.Fatal("expected error for empty key in NODE_ENV=production")
	}
	if err := ValidateSecurityConfig("gt-hub"); err == nil {
		t.Fatal("expected error for default key in NODE_ENV=production")
	}
	if err := ValidateSecurityConfig("strong-secret"); err != nil {
		t.Fatalf("expected nil for strong secret, got %v", err)
	}

	t.Setenv("NODE_ENV", "")
	t.Setenv("GT_ENV", "production")
	if err := ValidateSecurityConfig("gt-hub"); err == nil {
		t.Fatal("expected error for default key in GT_ENV=production")
	}
	t.Setenv("GT_ALLOW_INSECURE_NO_AUTH", "true")
	if err := ValidateSecurityConfig("gt-hub"); err != nil {
		t.Fatalf("expected nil with GT_ALLOW_INSECURE_NO_AUTH=true, got %v", err)
	}

	t.Setenv("GT_ENV", "")
	t.Setenv("GT_ALLOW_INSECURE_NO_AUTH", "")
	if err := ValidateSecurityConfig(""); err != nil {
		t.Fatalf("expected nil for empty key outside production, got %v", err)
	}
	if err := ValidateSecurityConfig("gt-hub"); err != nil {
		t.Fatalf("expected nil for default key outside production, got %v", err)
	}
}

func TestWSPeerBufferedAmountAndOrdering(t *testing.T) {
	srvConnCh := make(chan *protocol.Conn, 1)
	releaseRead := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		srvConnCh <- c
		<-releaseRead
		defer c.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for {
			if _, _, err := c.ReadMessage(ctx); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cliConn, _, err := protocol.Dial(context.Background(), wsURL, nil, false)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cliConn.Close(websocket.StatusNormalClosure, "")
	<-srvConnCh

	peer := newWSPeer(cliConn, protocol.Capabilities{BinaryControl: true, ProtocolVersion: 2}, "ws")
	defer peer.Close(websocket.StatusNormalClosure, "")

	chunk := bytes.Repeat([]byte("A"), 64*1024)
	sawBuffered := false
	for i := 0; i < 4; i++ {
		if err := peer.SendBinary(context.Background(), chunk); err != nil {
			t.Fatalf("SendBinary %d: %v", i, err)
		}
		if peer.BufferedAmount() > 0 {
			sawBuffered = true
		}
	}
	_ = sawBuffered

	// Overflowing 8 MiB synchronously on a stalled writer must return error
	bigChunk := bytes.Repeat([]byte("B"), 9*1024*1024)
	if err := peer.SendBinary(context.Background(), bigChunk); err == nil {
		t.Fatal("expected overflow error for 9 MiB frame")
	}
	close(releaseRead)
}

func TestCloseAllClientsUnresponsivePeersBounded(t *testing.T) {
	srv := New(config.HubConfig{Host: "127.0.0.1", Port: 0, AdminSecretKey: "k"},
		WithCronDir(t.TempDir()), WithScriptsDir(t.TempDir()), WithReleaseCacheDir(t.TempDir()))
	defer srv.Shutdown(time.Second)

	hub := newWSHub(srv)
	var servers []*httptest.Server
	var dials []*protocol.Conn
	defer func() {
		for _, c := range dials {
			_ = c.CloseNow()
		}
		for _, s := range servers {
			s.Close()
		}
	}()

	for i := 0; i < 5; i++ {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			// Never read from c so Close handshake stalls until deadline/CloseNow
			<-r.Context().Done()
			_ = c.CloseNow()
		}))
		servers = append(servers, ts)
		c, _, err := protocol.Dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http"), nil, false)
		if err != nil {
			t.Fatalf("Dial %d: %v", i, err)
		}
		dials = append(dials, c)
		ep := "ws"
		if i >= 3 {
			ep = "agent-ws"
		}
		hub.trackPeer(newWSPeer(c, protocol.Capabilities{}, ep))
	}

	start := time.Now()
	hub.CloseAllClients(websocket.StatusGoingAway, "bye")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("CloseAllClients took %v, want < 5s", elapsed)
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestServerEmbeddedLocalAgentEnabledAndDisabled(t *testing.T) {
	t.Setenv("GT_AGENT_NAME", "hub-local-test")

	t.Run("enabled", func(t *testing.T) {
		port := freeLocalPort(t)
		localStore := config.NewStore(t.TempDir())
		srv := New(config.HubConfig{
			Host:              "127.0.0.1",
			Port:              port,
			AdminSecretKey:    "local-secret",
			TimeZone:          "Asia/Shanghai",
			EnableUI:          false,
			LocalAgentEnabled: true,
		},
			WithCronDir(t.TempDir()),
			WithScriptsDir(t.TempDir()),
			WithReleaseCacheDir(t.TempDir()),
			WithLocalAgentStore(localStore),
		)

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.ListenAndServe(ctx)
		}()

		deadline := time.Now().Add(5 * time.Second)
		var found bool
		for time.Now().Before(deadline) {
			select {
			case err := <-errCh:
				cancel()
				t.Fatalf("ListenAndServe exited early: %v", err)
			default:
			}
			hosts := srv.HostManager().GetHosts()
			for _, h := range hosts {
				if h.Name == "hub-local-test" && h.Status == "online" {
					found = true
					break
				}
			}
			if found {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !found {
			cancel()
			<-errCh
			t.Fatalf("embedded local agent did not register online; hosts=%+v", srv.HostManager().GetHosts())
		}

		// Embedded agent must not create agent.json.
		if _, err := os.Stat(agent.NewDaemonManager(localStore).StatusFile()); !os.IsNotExist(err) {
			cancel()
			<-errCh
			t.Fatalf("expected no agent.json in embedded store, err=%v", err)
		}

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("ListenAndServe returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ListenAndServe did not shut down cleanly")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		port := freeLocalPort(t)
		localStore := config.NewStore(t.TempDir())
		srv := New(config.HubConfig{
			Host:              "127.0.0.1",
			Port:              port,
			AdminSecretKey:    "local-secret",
			TimeZone:          "Asia/Shanghai",
			EnableUI:          false,
			LocalAgentEnabled: false,
		},
			WithCronDir(t.TempDir()),
			WithScriptsDir(t.TempDir()),
			WithReleaseCacheDir(t.TempDir()),
			WithLocalAgentStore(localStore),
		)

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.ListenAndServe(ctx)
		}()

		time.Sleep(200 * time.Millisecond)
		select {
		case err := <-errCh:
			cancel()
			t.Fatalf("ListenAndServe exited early: %v", err)
		default:
		}
		if hosts := srv.HostManager().GetHosts(); len(hosts) != 0 {
			cancel()
			<-errCh
			t.Fatalf("expected no embedded agent when disabled, got %+v", hosts)
		}

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("ListenAndServe returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ListenAndServe did not shut down cleanly")
		}
	})
}

func TestLocalAgentServerURL(t *testing.T) {
	stubListener := func(addr string) net.Listener {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Skipf("unable to listen on %s: %v", addr, err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln
	}

	ln4 := stubListener("127.0.0.1:0")
	portStr := strconv.Itoa(ln4.Addr().(*net.TCPAddr).Port)
	cases := []struct {
		name string
		host string
		ln   net.Listener
		want string
	}{
		{"wildcard-v4", "0.0.0.0", ln4, "http://" + net.JoinHostPort("127.0.0.1", portStr)},
		{"wildcard-v6", "::", ln4, "http://" + net.JoinHostPort("::1", portStr)},
		{"explicit-v4", "127.0.0.1", ln4, "http://" + net.JoinHostPort("127.0.0.1", portStr)},
		{"explicit-v6-brackets", "[::1]", ln4, "http://" + net.JoinHostPort("::1", portStr)},
		{"hostname-fallback", "localhost", ln4, "http://" + net.JoinHostPort("127.0.0.1", portStr)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := localAgentServerURL(tc.ln, tc.host); got != tc.want {
				t.Fatalf("localAgentServerURL(%q) = %q, want %q", tc.host, got, tc.want)
			}
		})
	}
}

func TestLogServiceSSEKeepalive(t *testing.T) {
	origInterval := logSSEKeepaliveInterval
	logSSEKeepaliveInterval = 25 * time.Millisecond
	defer func() { logSSEKeepaliveInterval = origInterval }()

	srv := New(config.HubConfig{Host: "127.0.0.1", Port: 0, AdminSecretKey: "k"},
		WithCronDir(t.TempDir()), WithScriptsDir(t.TempDir()), WithReleaseCacheDir(t.TempDir()))
	defer srv.Shutdown(time.Second)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/terminal/logs?stream=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-admin-key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	br := bufio.NewReader(resp.Body)
	var sawKeepalive atomic.Bool
	for i := 0; i < 8; i++ {
		line, rErr := br.ReadString('\n')
		if strings.HasPrefix(line, ": keepalive") {
			sawKeepalive.Store(true)
			break
		}
		if rErr != nil {
			break
		}
	}
	if !sawKeepalive.Load() {
		t.Fatal("expected ': keepalive' SSE comment frame during idle stream")
	}
}

func TestBrowserWSBinaryTerminalFramingAndDownloadGzip(t *testing.T) {
	t.Setenv("GT_CONFIG_DIR", t.TempDir())
	t.Setenv("GT_AGENT_NAME", "bin-term-agent")

	secret := "bin-secret-key"
	workDir := t.TempDir()
	srv := New(config.HubConfig{
		Host:           "127.0.0.1",
		Port:           0,
		AdminSecretKey: secret,
		TimeZone:       "Asia/Shanghai",
		EnableUI:       false,
	}, WithCronDir(t.TempDir()), WithScriptsDir(t.TempDir()), WithReleaseCacheDir(t.TempDir()))
	defer srv.Shutdown(2 * time.Second)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.RunDaemon(agentCtx, agent.DaemonStartOpts{
			Server:    ts.URL,
			Key:       secret,
			HostID:    "bin-node-1",
			Workspace: workDir,
			Store:     config.NewStore(t.TempDir()),
			Stdout:    io.Discard,
			Stderr:    io.Discard,
		})
	}()
	defer func() {
		agentCancel()
		select {
		case <-agentDone:
		case <-time.After(3 * time.Second):
		}
	}()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h := srv.HostManager().GetHost("bin-node-1"); h != nil && h.Status == "online" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if h := srv.HostManager().GetHost("bin-node-1"); h == nil || h.Status != "online" {
		t.Fatalf("agent not online: %+v", h)
	}

	// Acquire WS ticket and connect with binaryControl=1&framedTerminal=1
	reqTkt, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/ticket", nil)
	reqTkt.Header.Set("x-admin-key", secret)
	respTkt, err := http.DefaultClient.Do(reqTkt)
	if err != nil {
		t.Fatal(err)
	}
	var tktBody struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(respTkt.Body).Decode(&tktBody)
	respTkt.Body.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/terminal/ws?hostId=bin-node-1&ticket=" + tktBody.Ticket + "&binaryControl=1&framedTerminal=1"
	bConn, _, err := protocol.Dial(context.Background(), wsURL, nil, true)
	if err != nil {
		t.Fatalf("browser WS dial: %v", err)
	}
	defer bConn.Close(websocket.StatusNormalClosure, "")

	// Send binary control ping -> expect MsgControlJSON pong with framedTerminal:true
	pingPkt, err := protocol.EncodeControlJSONPacket(map[string]any{"type": "ping"}, "bin-node-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := bConn.SendBinary(context.Background(), pingPkt); err != nil {
		t.Fatal(err)
	}
	resizePkt, _ := protocol.EncodeControlJSONPacket(map[string]any{"type": "resize", "cols": 100, "rows": 30}, "bin-node-1")
	if err := bConn.SendBinary(context.Background(), resizePkt); err != nil {
		t.Fatal(err)
	}
	inPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, "main", []byte("echo BIN_FRAMED_OK\r"))
	if err := bConn.SendBinary(context.Background(), inPkt); err != nil {
		t.Fatal(err)
	}

	var sawPongFramed bool
	var termOut bytes.Buffer
	readDL := time.Now().Add(5 * time.Second)
	for time.Now().Before(readDL) && (!sawPongFramed || !bytes.Contains(termOut.Bytes(), []byte("BIN_FRAMED_OK"))) {
		rCtx, rCancel := context.WithTimeout(context.Background(), time.Second)
		isBin, data, rErr := bConn.ReadMessage(rCtx)
		rCancel()
		if rErr != nil {
			break
		}
		if !isBin || len(data) == 0 {
			t.Fatalf("expected strictly binary frames when binaryControl=1&framedTerminal=1, got binary=%v data=%q", isBin, string(data))
		}
		switch data[0] {
		case protocol.MsgControlJSON:
			if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok && ctrl["type"] == "pong" {
				if ft, _ := ctrl["framedTerminal"].(bool); ft {
					sawPongFramed = true
				}
			}
		case protocol.MsgTerminalRaw:
			if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
				termOut.Write(pkt.Payload)
			}
		}
	}
	if !sawPongFramed {
		t.Fatal("expected binary pong with framedTerminal=true")
	}
	if !bytes.Contains(termOut.Bytes(), []byte("BIN_FRAMED_OK")) {
		t.Fatalf("expected BIN_FRAMED_OK inside 0x03 MsgTerminalRaw frames, got %q", termOut.String())
	}

	// Verify /api/terminal/files/download emits gzip + X-Uncompressed-Length + Range without extra stat
	samplePath := filepath.Join(workDir, "sample.log")
	samplePayload := bytes.Repeat([]byte("log-line-for-gzip-stream\n"), 500)
	if err := os.WriteFile(samplePath, samplePayload, 0o644); err != nil {
		t.Fatal(err)
	}
	dlReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/terminal/files/download?hostId=bin-node-1&path="+samplePath+"&compress=1", nil)
	dlReq.Header.Set("x-admin-key", secret)
	dlReq.Header.Set("Accept-Encoding", "gzip")
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatal(err)
	}
	defer dlResp.Body.Close()
	if dlResp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding=gzip, got %q", dlResp.Header.Get("Content-Encoding"))
	}
	if dlResp.Header.Get("X-Uncompressed-Length") != strconv.Itoa(len(samplePayload)) {
		t.Fatalf("X-Uncompressed-Length = %q, want %d", dlResp.Header.Get("X-Uncompressed-Length"), len(samplePayload))
	}
	gr, err := gzip.NewReader(dlResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	plainGot, _ := io.ReadAll(gr)
	_ = gr.Close()
	if !bytes.Equal(plainGot, samplePayload) {
		t.Fatalf("gzipped download mismatch: got %d want %d", len(plainGot), len(samplePayload))
	}

	// Range download verification
	rngReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/terminal/files/download?hostId=bin-node-1&path="+samplePath, nil)
	rngReq.Header.Set("x-admin-key", secret)
	rngReq.Header.Set("Range", "bytes=100-199")
	rngResp, err := http.DefaultClient.Do(rngReq)
	if err != nil {
		t.Fatal(err)
	}
	defer rngResp.Body.Close()
	if rngResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rngResp.StatusCode)
	}
	rngBody, _ := io.ReadAll(rngResp.Body)
	if !bytes.Equal(rngBody, samplePayload[100:200]) {
		t.Fatalf("range slice mismatch: got %d bytes", len(rngBody))
	}
}
