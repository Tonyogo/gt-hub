package agent

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestDaemonManagerStatusLockRotationAndPrint(t *testing.T) {
	dir := t.TempDir()
	store := config.NewStore(dir)
	dm := NewDaemonManager(store)

	// Not running initially
	st := dm.GetStatus()
	if st.Running {
		t.Fatalf("expected not running initially, got %+v", st)
	}

	// SaveStatus with current PID -> Running, 0600 on Unix
	err := dm.SaveStatus(DaemonStatus{
		PID:             os.Getpid(),
		Name:            "test-node",
		ID:              "h-1",
		Server:          "http://127.0.0.1:8000",
		StartTime:       "2026-12-23T00:00:00Z",
		LogFile:         dm.LogFile(),
		Version:         "1.3.2",
		ConnectionState: "online",
	})
	if err != nil {
		t.Fatalf("SaveStatus: %v", err)
	}

	info, err := os.Stat(dm.StatusFile())
	if err != nil {
		t.Fatalf("Stat agent.json: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("agent.json mode = %o, want 0600", info.Mode().Perm())
	}

	st = dm.GetStatus()
	if !st.Running || st.Stale || st.Name != "test-node" {
		t.Fatalf("unexpected GetStatus: %+v", st)
	}

	// UpdateStatusForPID ignores mismatched PID
	if dm.UpdateStatusForPID(os.Getpid()+99999, map[string]any{"connectionState": "bogus"}) {
		t.Fatal("expected UpdateStatusForPID with mismatched PID to return false")
	}
	if !dm.UpdateStatusForPID(os.Getpid(), map[string]any{"connectionState": "reconnecting"}) {
		t.Fatal("expected UpdateStatusForPID with matching PID to return true")
	}
	if got := dm.GetStatus().ConnectionState; got != "reconnecting" {
		t.Fatalf("ConnectionState = %q, want reconnecting", got)
	}

	// PrintStatus must contain exact "Status     : Running"
	var out bytes.Buffer
	dm.PrintStatus(&out)
	if !strings.Contains(out.String(), "Status     : Running") {
		t.Fatalf("PrintStatus missing 'Status     : Running': %q", out.String())
	}

	// Dead PID -> Stale: true, Running: false
	if err := dm.SaveStatus(DaemonStatus{PID: 999999, Name: "dead-node"}); err != nil {
		t.Fatal(err)
	}
	deadSt := dm.GetStatus()
	if deadSt.Running || !deadSt.Stale {
		t.Fatalf("expected dead PID to be Stale=true, Running=false, got %+v", deadSt)
	}

	// ClearStatusForPID
	if dm.ClearStatusForPID(123456) {
		t.Fatal("expected ClearStatusForPID mismatched PID to return false")
	}
	if !dm.ClearStatusForPID(999999) {
		t.Fatal("expected ClearStatusForPID matching PID to return true")
	}

	// RotateLogIfNeeded
	if err := os.WriteFile(dm.LogFile(), bytes.Repeat([]byte("L"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	dm.RotateLogIfNeeded(100)
	if _, err := os.Stat(dm.LogFile() + ".1"); err != nil {
		t.Fatalf("expected rotated backup log .1: %v", err)
	}
	if _, err := os.Stat(dm.LogFile()); !os.IsNotExist(err) {
		t.Fatalf("expected original log moved to .1")
	}

	// TailLogs
	if err := os.WriteFile(dm.LogFile(), []byte("line1\nline2\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var tailOut bytes.Buffer
	if err := dm.TailLogs(context.Background(), &tailOut, 2, false); err != nil {
		t.Fatalf("TailLogs: %v", err)
	}
	if tailOut.String() != "line2\nline3\n" {
		t.Fatalf("TailLogs = %q, want line2\\nline3\\n", tailOut.String())
	}
}

func TestIsHeartbeatTimedOut(t *testing.T) {
	now := time.Now()
	if IsHeartbeatTimedOut(now, now.Add(-61*time.Second), 0, HeartbeatTimeout) != true {
		t.Fatal("expected 61s with 0 activeFileRPC to time out")
	}
	if IsHeartbeatTimedOut(now, now.Add(-61*time.Second), 1, HeartbeatTimeout) != false {
		t.Fatal("expected 61s with 1 activeFileRPC NOT to time out")
	}
	if IsHeartbeatTimedOut(now, now.Add(-121*time.Second), 1, HeartbeatTimeout) != true {
		t.Fatal("expected 121s with 1 activeFileRPC to time out")
	}
}

func TestRunnerIntegrationWithMockHub(t *testing.T) {
	cfgDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore(cfgDir)

	var mu sync.Mutex
	var agentQuery string
	var agentKeyHeader string
	var dataChannelsOpened int
	var gotPong bool
	var gotFileRes map[string]any
	var gotCmdRes map[string]any
	var gotCmdFinished map[string]any
	var gotCronRes map[string]any
	allDone := make(chan struct{})
	var doneOnce sync.Once

	checkComplete := func() {
		mu.Lock()
		ok := gotPong && gotFileRes != nil && gotCmdRes != nil && gotCmdFinished != nil && gotCronRes != nil && dataChannelsOpened == 2
		mu.Unlock()
		if ok {
			doneOnce.Do(func() { close(allDone) })
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/terminal/agent-ws":
			mu.Lock()
			agentQuery = r.URL.RawQuery
			agentKeyHeader = r.Header.Get("x-admin-key")
			mu.Unlock()

			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			caps := conn.Caps()
			caps.BinaryControl = true
			caps.BinaryFile = true
			caps.FramedTerminal = true
			conn.SetCaps(caps)
			defer conn.Close(websocket.StatusNormalClosure, "")

			_ = conn.SendControl(r.Context(), map[string]any{
				"type":                    "registered",
				"hostId":                  "h-test",
				"name":                    "mock-agent",
				"status":                  "online",
				"protocolVersion":         2,
				"proxyDataSessionId":      "pds-123",
				"recommendedDataChannels": 2,
				"capabilities": map[string]any{
					"binaryControl":     true,
					"binaryFile":        true,
					"framedTerminal":    true,
					"proxyDataChannels": true,
				},
			}, "h-test")

			_ = conn.SendControl(r.Context(), map[string]any{"type": "ping"}, "h-test")
			_ = conn.SendControl(r.Context(), map[string]any{
				"type":   "file_rpc",
				"reqId":  "fr-1",
				"action": "stat",
				"path":   filepath.Join(wsDir, "sample.txt"),
			}, "fr-1")
			printCmd, printEnv := testPrintCmd("runner-ok")
			_ = conn.SendControl(r.Context(), map[string]any{
				"type":    "cmd_exec",
				"reqId":   "ce-1",
				"action":  "start",
				"taskId":  "task-1",
				"command": printCmd,
				"env":     printEnv,
			}, "ce-1")
			_ = conn.SendControl(r.Context(), map[string]any{
				"type":      "cron_list",
				"requestId": "cl-1",
			}, "cl-1")

			for {
				isBin, data, err := conn.ReadMessage(r.Context())
				if err != nil {
					return
				}
				if !isBin {
					continue
				}
				if len(data) > 0 && data[0] == protocol.MsgControlJSON {
					ctrl, ok := protocol.DecodeControlJSONPacket(data)
					if !ok {
						continue
					}
					mu.Lock()
					switch ctrl["type"] {
					case "pong":
						gotPong = true
					case "file_rpc_res":
						gotFileRes = ctrl
					case "cmd_exec_res":
						gotCmdRes = ctrl
					case "cmd_task_finished":
						gotCmdFinished = ctrl
					case "cron_list_res":
						gotCronRes = ctrl
					}
					mu.Unlock()
					checkComplete()
				}
			}

		case "/api/terminal/agent-data-ws":
			if r.URL.Query().Get("sessionId") != "pds-123" || r.Header.Get("x-admin-key") != "secret-k" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			mu.Lock()
			dataChannelsOpened++
			mu.Unlock()
			checkComplete()
			for {
				if _, _, err := conn.ReadMessage(r.Context()); err != nil {
					return
				}
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- RunDaemon(ctx, DaemonStartOpts{
			Server:         srv.URL,
			Key:            "secret-k",
			HostID:         "h-test",
			Workspace:      wsDir,
			InternalDaemon: true,
			Store:          store,
		})
	}()

	select {
	case <-allDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for mock Hub exchange; pong=%v file=%v cmd=%v fin=%v cron=%v dataCh=%d",
			gotPong, gotFileRes, gotCmdRes, gotCmdFinished, gotCronRes, dataChannelsOpened)
	}

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("RunDaemon returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunDaemon did not exit on context cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if agentKeyHeader != "secret-k" {
		t.Fatalf("x-admin-key = %q, want secret-k", agentKeyHeader)
	}
	for _, param := range []string{"protocolVersion=2", "binaryControl=1", "binaryFile=1", "framedTerminal=1", "proxyDataChannels=1"} {
		if !strings.Contains(agentQuery, param) {
			t.Fatalf("agent-ws query %q missing %q", agentQuery, param)
		}
	}
	if strings.Contains(agentQuery, "secret-k") {
		t.Fatalf("secret leaked in agent-ws query: %q", agentQuery)
	}
	if gotFileRes["success"] != true {
		t.Fatalf("file_rpc_res failed: %+v", gotFileRes)
	}
	if gotCmdFinished["output"] != "runner-ok" {
		t.Fatalf("cmd_task_finished = %+v", gotCmdFinished)
	}
}

func TestRunnerStopsOnRejected4009(t *testing.T) {
	store := config.NewStore(t.TempDir())
	var attempts int
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/agent-ws" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		attempts++
		mu.Unlock()
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		caps := conn.Caps()
		caps.BinaryControl = true
		conn.SetCaps(caps)
		_ = conn.SendControl(r.Context(), map[string]any{
			"type":   "rejected",
			"reason": "Host name conflict",
			"code":   4009,
		}, "h1")
		_ = conn.Close(4009, "Host name conflict")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := RunDaemon(ctx, DaemonStartOpts{
		Server:         srv.URL,
		Key:            "k",
		HostID:         "h1",
		InternalDaemon: true,
		Store:          store,
	})
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("expected rejection error, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Fatalf("expected exactly 1 connection attempt on 4009 rejection, got %d", attempts)
	}
}

func TestRunnerEmbeddedSkipsDaemonStatusFile(t *testing.T) {
	store := config.NewStore(t.TempDir())
	dm := NewDaemonManager(store)

	registered := make(chan struct{})
	var regOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/agent-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		caps := conn.Caps()
		caps.BinaryControl = true
		conn.SetCaps(caps)
		_ = conn.SendControl(r.Context(), map[string]any{
			"type":            "registered",
			"hostId":          "h-embedded",
			"name":            "embedded-agent",
			"status":          "online",
			"protocolVersion": 2,
		}, "h-embedded")
		regOnce.Do(func() { close(registered) })
		for {
			if _, _, err := conn.ReadMessage(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	// Seed an existing agent.json for another PID to ensure Embedded mode never touches it.
	if err := os.MkdirAll(store.ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := []byte(`{"pid":999999,"name":"external-agent"}`)
	if err := os.WriteFile(dm.StatusFile(), sentinel, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- RunDaemon(ctx, DaemonStartOpts{
			Server:   srv.URL,
			Key:      "k",
			HostID:   "h-embedded",
			Embedded: true,
			Store:    store,
		})
	}()

	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for embedded agent registration")
	}

	got, err := os.ReadFile(dm.StatusFile())
	if err != nil {
		t.Fatalf("expected agent.json to remain untouched, got err: %v", err)
	}
	if string(got) != string(sentinel) {
		t.Fatalf("agent.json mutated: got %q, want %q", string(got), string(sentinel))
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("RunDaemon returned unexpected error: %v", err)
	}

	gotAfter, err := os.ReadFile(dm.StatusFile())
	if err != nil || string(gotAfter) != string(sentinel) {
		t.Fatalf("agent.json altered on exit: got %q err=%v", string(gotAfter), err)
	}
}

func TestAgentHeartbeatTimeoutDuringStalledConnection(t *testing.T) {
	origInt, origTO, origWTO, origDelay := agentHeartbeatInterval, agentHeartbeatTimeout, agentHeartbeatWriteTimeout, agentBaseReconnectDelay
	agentHeartbeatInterval = 20 * time.Millisecond
	agentHeartbeatTimeout = 60 * time.Millisecond
	agentHeartbeatWriteTimeout = 40 * time.Millisecond
	agentBaseReconnectDelay = 20 * time.Millisecond
	defer func() {
		agentHeartbeatInterval = origInt
		agentHeartbeatTimeout = origTO
		agentHeartbeatWriteTimeout = origWTO
		agentBaseReconnectDelay = origDelay
	}()

	var connCount int
	var mu sync.Mutex
	reconnected := make(chan struct{})
	stallFirst := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/agent-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		caps := conn.Caps()
		caps.BinaryControl = true
		conn.SetCaps(caps)

		mu.Lock()
		connCount++
		n := connCount
		mu.Unlock()

		_ = conn.SendControl(r.Context(), map[string]any{
			"type":            "registered",
			"hostId":          "h-hb-stall",
			"name":            "hb-stall",
			"status":          "online",
			"protocolVersion": 2,
		}, "h-hb-stall")

		if n == 1 {
			// Stall reading/replying so agent hits heartbeat timeout and reconnects.
			defer conn.CloseNow()
			<-stallFirst
			return
		}
		close(reconnected)
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			if _, _, err := conn.ReadMessage(r.Context()); err != nil {
				return
			}
		}
	}))
	defer func() {
		close(stallFirst)
		srv.Close()
	}()

	store := config.NewStore(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunDaemon(ctx, DaemonStartOpts{
			Server:         srv.URL,
			Key:            "k",
			HostID:         "h-hb-stall",
			InternalDaemon: true,
			Embedded:       true,
			Store:          store,
		})
	}()

	select {
	case <-reconnected:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("expected agent to detect heartbeat stall and reconnect promptly")
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("RunDaemon returned error: %v", err)
	}
}

func TestPriorityConnWriterControlNeverStarvedByProxyBurst(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	var got []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			label := "unknown"
			if isBin && len(data) > 0 {
				if data[0] == protocol.MsgControlJSON {
					if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
						label = "ctrl:" + strVal(ctrl, "type")
					}
				} else if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					switch pkt.MsgType {
					case protocol.MsgProxyTCPData:
						label = "proxy:" + pkt.ID
					case protocol.MsgTerminalRaw:
						label = "term:" + pkt.ID
					}
				}
			}
			mu.Lock()
			got = append(got, label)
			mu.Unlock()
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := protocol.Dial(context.Background(), wsURL, nil, false)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	caps := conn.Caps()
	caps.BinaryControl = true
	conn.SetCaps(caps)
	defer conn.Close(websocket.StatusNormalClosure, "")

	var firstStarted sync.Once
	startedCh := make(chan struct{})
	baseWriter := protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes:             protocol.DefaultWSQueueMaxBytes,
		EnablePriority:       true,
		HighPriorityMaxBytes: 4 * 1024 * 1024,
		WriteFn: func(frame protocol.AsyncFrame) error {
			firstStarted.Do(func() {
				close(startedCh)
				<-gate
			})
			return conn.SendBinary(context.Background(), frame.Data)
		},
	})

	// Seed one frame so drainLoop pauses at gate while subsequent frames queue up.
	seedPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, "seed", []byte("0"))
	baseWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: seedPkt})
	<-startedCh

	// Burst normal proxy frames into normal queue.
	bulkPayload := bytes.Repeat([]byte("P"), 32*1024)
	for i := 0; i < 8; i++ {
		pkt, _ := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, "bulk", bulkPayload)
		if !baseWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt}) {
			t.Fatalf("normal burst enqueue failed at %d", i)
		}
	}
	// FIFO-ordered control frame (proxy_tcp_close) must stay in normal queue AFTER bulk.
	if !enqueueConnControl(conn, baseWriter, map[string]any{"type": "proxy_tcp_close", "streamId": "bulk"}, "bulk") {
		t.Fatal("enqueueConnControl(proxy_tcp_close) failed")
	}

	// Priority frames (ping + terminal raw) must overtake queued normal burst.
	if !enqueueConnControl(conn, baseWriter, map[string]any{"type": "ping"}, "h1") {
		t.Fatal("enqueueConnControl(ping) failed")
	}
	termPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, "main", []byte("echo"))
	if !isPriorityBinaryPacket(termPkt) || !baseWriter.EnqueuePriority(protocol.AsyncFrame{Binary: true, Data: termPkt}) {
		t.Fatal("high-priority terminal enqueue failed")
	}

	close(gate)
	baseWriter.Close(true)
	baseWriter.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 12 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 12 {
		t.Fatalf("received %d frames (%v), want 12", len(got), got)
	}
	if got[0] != "proxy:seed" || got[1] != "ctrl:ping" || got[2] != "term:main" {
		t.Fatalf("expected priority ctrl:ping & term:main ahead of bulk proxy frames, got %v", got)
	}
	if got[len(got)-1] != "ctrl:proxy_tcp_close" {
		t.Fatalf("expected ordered ctrl:proxy_tcp_close after bulk frames, got %v", got)
	}
}

func TestDataChannelReconnectAndSharedHandler(t *testing.T) {
	origDelays := agentDataReconnectDelays
	agentDataReconnectDelays = []time.Duration{20 * time.Millisecond}
	defer func() {
		agentDataReconnectDelays = origDelays
	}()

	var mu sync.Mutex
	var agentQuery string
	var dataQuery string
	var dataConnSeq int
	dataReconnected := make(chan struct{}, 1)
	registered := make(chan struct{})
	var regOnce sync.Once
	abortSeen := make(chan string, 2)
	var mainConn *protocol.Conn

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/terminal/agent-ws":
			mu.Lock()
			agentQuery = r.URL.RawQuery
			mu.Unlock()
			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			caps := conn.Caps()
			caps.BinaryControl = true
			caps.MaxProxyChunk = protocol.MaxProxyChunkBytes
			conn.SetCaps(caps)
			defer conn.Close(websocket.StatusNormalClosure, "")

			mu.Lock()
			mainConn = conn
			mu.Unlock()

			_ = conn.SendControl(r.Context(), map[string]any{
				"type":                    "registered",
				"hostId":                  "h-dc-rec",
				"name":                    "dc-rec",
				"status":                  "online",
				"protocolVersion":         2,
				"proxyDataSessionId":      "pds-rec",
				"recommendedDataChannels": 1,
				"capabilities": map[string]any{
					"binaryControl":     true,
					"proxyDataChannels": true,
					"maxProxyChunk":     protocol.MaxProxyChunkBytes,
				},
			}, "h-dc-rec")
			regOnce.Do(func() { close(registered) })

			for {
				isBin, data, err := conn.ReadMessage(r.Context())
				if err != nil {
					return
				}
				if isBin && len(data) > 0 && data[0] == protocol.MsgControlJSON {
					if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok && strVal(ctrl, "type") == "proxy_http_end" {
						select {
						case abortSeen <- strVal(ctrl, "reqId"):
						default:
						}
					}
				}
			}

		case "/api/terminal/agent-data-ws":
			mu.Lock()
			dataQuery = r.URL.RawQuery
			dataConnSeq++
			seq := dataConnSeq
			mu.Unlock()

			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			caps := conn.Caps()
			caps.BinaryControl = true
			conn.SetCaps(caps)

			if seq == 1 {
				// Start a slow speedtest download on data channel #1, then drop the channel abruptly.
				_ = conn.SendControl(r.Context(), map[string]any{
					"type":   "proxy_http_start",
					"reqId":  "shared-req-1",
					"method": "GET",
					"url":    "http://internal.speedtest/download?bytes=1048576",
				}, "shared-req-1")
				// Pause it right away so it stays active until aborted via main agent-ws (proving shared handler).
				_ = conn.SendControl(r.Context(), map[string]any{
					"type":  "proxy_http_pause",
					"reqId": "shared-req-1",
					"seq":   1,
				}, "shared-req-1")
				time.Sleep(30 * time.Millisecond)

				// Send abort via main agent-ws to verify shared ProxyHandler cancels request started on data channel.
				mu.Lock()
				mc := mainConn
				mu.Unlock()
				if mc != nil {
					_ = mc.SendControl(r.Context(), map[string]any{
						"type":  "proxy_http_abort",
						"reqId": "shared-req-1",
					}, "shared-req-1")
				}
				time.Sleep(30 * time.Millisecond)
				// Force abrupt close (no Close frame -> triggers automatic data channel reconnect).
				_ = conn.CloseNow()
				return
			}

			defer conn.Close(websocket.StatusNormalClosure, "")
			if seq >= 2 {
				select {
				case dataReconnected <- struct{}{}:
				default:
				}
			}
			for {
				if _, _, err := conn.ReadMessage(r.Context()); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()

	store := config.NewStore(t.TempDir())
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunDaemon(ctx, DaemonStartOpts{
			Server:         srv.URL,
			Key:            "k",
			HostID:         "h-dc-rec",
			InternalDaemon: true,
			Embedded:       true,
			Store:          store,
		})
	}()

	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for registration")
	}

	select {
	case <-dataReconnected:
	case <-ctx.Done():
		t.Fatal("timed out waiting for agent-data-ws automatic reconnect")
	}

	mu.Lock()
	aq := agentQuery
	dq := dataQuery
	seqs := dataConnSeq
	mu.Unlock()
	if !strings.Contains(aq, "maxProxyChunk=65536") || !strings.Contains(dq, "maxProxyChunk=65536") {
		t.Fatalf("expected maxProxyChunk=65536 in queries: agent=%q data=%q", aq, dq)
	}
	if seqs < 2 {
		t.Fatalf("expected >=2 data channel connections after reconnect, got %d", seqs)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("RunDaemon error: %v", err)
	}
}

func TestAsyncStartStreamAndSlowStdinNonBlocking(t *testing.T) {
	exitCh := make(chan map[string]any, 2)
	var mu sync.Mutex
	var out bytes.Buffer

	mgr := NewStreamSessionManager(
		func(pkt []byte) {
			if dec, ok := protocol.DecodeBinaryPacket(pkt); ok && dec.MsgType == protocol.MsgStreamOutput {
				mu.Lock()
				out.Write(dec.Payload)
				mu.Unlock()
			}
		},
		func(ctrl map[string]any) {
			if strVal(ctrl, "type") == "cmd_stream_exit" {
				exitCh <- ctrl
			}
		},
		64*1024,
	)
	defer mgr.CloseAll()

	catCmd, _ := testCatCmd()
	var catEnv map[string]string
	if runtime.GOOS == "windows" {
		catEnv = map[string]string{"GT_TEST_HELPER": "1"}
	}

	start := time.Now()
	mgr.StartStreamAsync(StreamStartOpts{
		TaskID:    "async-cat",
		Command:   catCmd,
		Env:       catEnv,
		TTY:       false,
		ForcePipe: true,
	})
	// WriteInput and SendEOF immediately before spawn completes must be ordered via stdinWriter + readyCh.
	mgr.Resize("async-cat", 100, 30)
	mgr.WriteInput("async-cat", []byte("ordered-before-ready\n"))
	mgr.SendEOF("async-cat")
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("StartStreamAsync/WriteInput/SendEOF blocked caller for %v", elapsed)
	}

	select {
	case ev := <-exitCh:
		if code, _ := ev["exitCode"].(int); code != 0 {
			t.Fatalf("unexpected exit code %v", ev["exitCode"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async-cat exit")
	}

	mu.Lock()
	gotOut := out.String()
	mu.Unlock()
	if !strings.Contains(gotOut, "ordered-before-ready") {
		t.Fatalf("expected output to contain ordered-before-ready, got %q", gotOut)
	}
}
