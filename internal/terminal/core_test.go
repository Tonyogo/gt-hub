package terminal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/mcp"
	"github.com/Tonyogo/gt-hub/internal/protocol"
)

type mockPeer struct {
	mu           sync.Mutex
	closed       bool
	closeCode    websocket.StatusCode
	closeReason  string
	caps         protocol.Capabilities
	controls     []map[string]any
	binaries     [][]byte
	texts        []string
	onControl    func(map[string]any)
	onBinary     func([]byte)
	onText       func(string)
	closeCh      chan struct{}
}

func newMockPeer(caps protocol.Capabilities) *mockPeer {
	return &mockPeer{
		caps:    caps,
		closeCh: make(chan struct{}),
	}
}

func (m *mockPeer) SendControl(_ context.Context, payload map[string]any, _ string) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return io.ErrClosedPipe
	}
	cp := make(map[string]any, len(payload))
	for k, v := range payload {
		cp[k] = v
	}
	m.controls = append(m.controls, cp)
	fn := m.onControl
	m.mu.Unlock()
	if fn != nil {
		fn(cp)
	}
	return nil
}

func (m *mockPeer) SendBinary(_ context.Context, payload []byte) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return io.ErrClosedPipe
	}
	cp := append([]byte(nil), payload...)
	m.binaries = append(m.binaries, cp)
	fn := m.onBinary
	m.mu.Unlock()
	if fn != nil {
		fn(cp)
	}
	return nil
}

func (m *mockPeer) SendText(_ context.Context, text string) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return io.ErrClosedPipe
	}
	m.texts = append(m.texts, text)
	fn := m.onText
	m.mu.Unlock()
	if fn != nil {
		fn(text)
	}
	return nil
}

func (m *mockPeer) Close(code websocket.StatusCode, reason string) error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.closeCode = code
		m.closeReason = reason
		close(m.closeCh)
	}
	m.mu.Unlock()
	return nil
}

func (m *mockPeer) IsOpen() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed
}

func (m *mockPeer) Caps() protocol.Capabilities {
	return m.caps
}

func (m *mockPeer) BufferedAmount() int64 {
	return 0
}

func (m *mockPeer) ReadMessage(ctx context.Context) (bool, []byte, error) {
	select {
	case <-ctx.Done():
		return false, nil, ctx.Err()
	case <-m.closeCh:
		return false, nil, io.EOF
	}
}

func TestLogServiceRingAndSubscribe(t *testing.T) {
	ls := NewLogService()
	ch, unsub := ls.Subscribe()
	defer unsub()

	for i := 0; i < 120; i++ {
		lvl := "info"
		if i == 0 {
			lvl = "bogus"
		}
		ls.AddLog(lvl, "msg")
	}

	hist := ls.History()
	if len(hist) != 100 {
		t.Fatalf("expected 100 log entries, got %d", len(hist))
	}
	if hist[0].ID != 21 {
		t.Fatalf("expected oldest retained ID 21, got %d", hist[0].ID)
	}

	ls.AddLog("bogus_level", "check coercion")
	select {
	case entry := <-ch:
		if entry.Level != "info" && entry.Message != "msg" {
			// drain earlier events
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for log subscriber")
	}

	hist2 := ls.History()
	last := hist2[len(hist2)-1]
	if last.Level != "info" {
		t.Fatalf("expected coerced level info, got %q", last.Level)
	}
}

func TestRPCDispatcherTimeoutAndDisconnect(t *testing.T) {
	d := NewRPCDispatcher()
	reqID, ch, cancel := d.CreateFileRPC("h1", 50*time.Millisecond)
	defer cancel()

	// Resolve immediately
	d.ResolveFileRPC(map[string]any{"reqId": reqID, "success": true, "data": "ok"})
	res := <-ch
	if ok, _ := res["success"].(bool); !ok {
		t.Fatalf("expected success=true, got %+v", res)
	}

	// Timeout case
	_, chTO, cancelTO := d.CreateCmdRPC("h1", 30*time.Millisecond)
	defer cancelTO()
	resTO := <-chTO
	if ok, _ := resTO["success"].(bool); ok {
		t.Fatalf("expected timeout failure, got %+v", resTO)
	}

	// Disconnect cancellation
	_, chDisc, cancelDisc := d.CreateFileRPC("h2", 5*time.Second)
	defer cancelDisc()
	d.CancelForHost("h2", "disconnected")
	resDisc := <-chDisc
	if ok, _ := resDisc["success"].(bool); ok {
		t.Fatalf("expected disconnect cancellation failure, got %+v", resDisc)
	}
	if f, c := d.PendingCount(); f != 0 || c != 0 {
		t.Fatalf("expected 0 pending RPCs, got file=%d cmd=%d", f, c)
	}
}

func TestHostManagerRegistrationConflictAndSession(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()

	agent1 := newMockPeer(protocol.Capabilities{BinaryControl: true, FramedTerminal: true})
	h1, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "host-1111",
		Name:      "alpha",
		MachineID: "mach-1",
		AgentPeer: agent1,
	})
	if err != nil {
		t.Fatalf("RegisterAgent 1 failed: %v", err)
	}
	if h1.Status != "online" {
		t.Fatalf("expected online status, got %q", h1.Status)
	}

	// Duplicate online machineId with different hostId must fail
	agentDup := newMockPeer(protocol.Capabilities{})
	if _, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "host-2222",
		Name:      "beta",
		MachineID: "mach-1",
		AgentPeer: agentDup,
	}); err == nil {
		t.Fatal("expected duplicate machineId conflict error")
	}

	// Duplicate online name must fail
	if _, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "host-3333",
		Name:      "alpha",
		MachineID: "mach-3",
		AgentPeer: agentDup,
	}); err == nil {
		t.Fatal("expected duplicate name conflict error")
	}

	// Resolution by ID, name, and 4-char prefix
	if got := hm.ResolveCanonicalHostID("host-1111"); got != "host-1111" {
		t.Fatalf("resolve by id = %q", got)
	}
	if got := hm.ResolveCanonicalHostID("alpha"); got != "host-1111" {
		t.Fatalf("resolve by name = %q", got)
	}
	if got := hm.ResolveCanonicalHostID("host"); got != "host-1111" {
		t.Fatalf("resolve by prefix = %q", got)
	}

	// Supersede agent1 with agent1New; unregistering stale agent1 must NOT mark offline
	agent1New := newMockPeer(protocol.Capabilities{BinaryControl: true, FramedTerminal: true})
	if _, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "host-1111",
		Name:      "alpha",
		MachineID: "mach-1",
		AgentPeer: agent1New,
	}); err != nil {
		t.Fatalf("re-register agent1New failed: %v", err)
	}
	hm.UnregisterAgent("host-1111", agent1)
	if got := hm.GetHost("host-1111"); got == nil || got.Status != "online" {
		t.Fatalf("stale unregister wrongly marked host offline: %+v", got)
	}

	// Session attach, history replay, resize, broadcast, split pane
	sess := hm.GetSession("host-1111", "main")
	if sess == nil {
		t.Fatal("expected main session")
	}
	hm.HandleAgentData("host-1111", []byte("hello history\n"))
	browser := newMockPeer(protocol.Capabilities{})
	sess.Attach(browser)
	sess.Resize(120, 40, false)
	hm.HandleAgentData("host-1111", []byte("live out"))
	time.Sleep(30 * time.Millisecond)

	browser.mu.Lock()
	var combined bytes.Buffer
	for _, b := range browser.binaries {
		combined.Write(b)
	}
	for _, txt := range browser.texts {
		combined.WriteString(txt)
	}
	browser.mu.Unlock()
	if !bytes.Contains(combined.Bytes(), []byte("hello history")) || !bytes.Contains(combined.Bytes(), []byte("live out")) {
		t.Fatalf("browser missed history or live output: %q", combined.String())
	}

	// Offline + prune
	hm.UnregisterAgent("host-1111", agent1New)
	if got := hm.GetHost("host-1111"); got == nil || got.Status != "offline" {
		t.Fatalf("expected offline after unregister, got %+v", got)
	}
	pruned := hm.PruneOfflineHosts(0)
	if len(pruned) != 1 || pruned[0] != "host-1111" {
		t.Fatalf("expected pruned=[host-1111], got %v", pruned)
	}
}

func TestExecBridgeFlow(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	eb := NewExecBridge(hm)

	var startedTaskID string
	var wg sync.WaitGroup
	wg.Add(1)
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "cmd_exec" && ctrl["action"] == "start_stream" {
			startedTaskID, _ = ctrl["taskId"].(string)
			wg.Done()
		}
	}
	_, err := hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "exec-host",
		Name:      "exec-node",
		AgentPeer: agentPeer,
	})
	if err != nil {
		t.Fatal(err)
	}

	cliPeer := newMockPeer(protocol.Capabilities{})
	sess := eb.NewCLISession(cliPeer, "exec-host")
	if sess == nil {
		t.Fatal("expected CLI exec session")
	}

	sess.HandleMessage(false, []byte(`{"type":"exec_start","command":"echo hi","tty":false,"interactive":true}`))
	wg.Wait()

	// Check exec_started sent to CLI
	cliPeer.mu.Lock()
	if len(cliPeer.texts) == 0 {
		t.Fatal("expected exec_started text frame")
	}
	var startedMsg map[string]any
	_ = json.Unmarshal([]byte(cliPeer.texts[0]), &startedMsg)
	cliPeer.mu.Unlock()
	if startedMsg["type"] != "exec_started" || startedMsg["taskId"] != startedTaskID {
		t.Fatalf("unexpected exec_started: %+v", startedMsg)
	}

	// Send binary stdin -> expect STREAM_INPUT to agent
	sess.HandleMessage(true, []byte("stdin-data"))
	agentPeer.mu.Lock()
	var gotInput bool
	for _, b := range agentPeer.binaries {
		if pkt, ok := protocol.DecodeBinaryPacket(b); ok && pkt.MsgType == protocol.MsgStreamInput && pkt.ID == startedTaskID && string(pkt.Payload) == "stdin-data" {
			gotInput = true
		}
	}
	agentPeer.mu.Unlock()
	if !gotInput {
		t.Fatal("expected STREAM_INPUT packet forwarded to agent")
	}

	// Agent sends STREAM_OUTPUT -> relayed to CLI
	outPkt, _ := protocol.EncodeBinaryPacket(protocol.MsgStreamOutput, startedTaskID, []byte("stdout-data"))
	eb.HandleAgentStreamBinary("exec-host", outPkt)

	// Agent sends cmd_stream_exit -> CLI receives exec_exit and closes 1000
	eb.HandleAgentStreamControl("exec-host", map[string]any{
		"type":     "cmd_stream_exit",
		"taskId":   startedTaskID,
		"exitCode": 0,
	})

	cliPeer.mu.Lock()
	closedCode := cliPeer.closeCode
	cliPeer.mu.Unlock()
	if closedCode != websocket.StatusNormalClosure {
		t.Fatalf("expected CLI close 1000, got %d", closedCode)
	}
}

func TestCronServiceValidationPersistenceAndSync(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	dir := t.TempDir()
	cs := NewCronService(dir, "Asia/Shanghai", hm)

	if _, err := cs.ResolveCanonicalNodeID("../evil"); err == nil {
		t.Fatal("expected traversal error for ../evil")
	}
	if _, err := cs.ResolveCanonicalNodeID("a/b"); err == nil {
		t.Fatal("expected traversal error for a/b")
	}

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, _ = hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "cron-node",
		Name:      "cron-node",
		AgentPeer: agentPeer,
	})

	job, err := cs.AddJob("cron-node", map[string]any{
		"name":    "nightly",
		"cron":    "0 2 * * *",
		"command": "echo ok",
	})
	if err != nil {
		t.Fatalf("AddJob failed: %v", err)
	}
	if job.ID == "" {
		t.Fatal("expected generated job ID")
	}

	// Check file permissions & existence
	cronFile := filepath.Join(dir, "cron-node.json")
	if _, err := os.Stat(cronFile); err != nil {
		t.Fatalf("cron file not persisted: %v", err)
	}

	// Record 105 executions -> cap at 100
	for i := 0; i < 105; i++ {
		if err := cs.RecordExecution("cron-node", CronExecutionRecord{
			ExecutionID: "exec-" + string(rune('a'+(i%26))),
			JobID:       job.ID,
			JobName:     job.Name,
			Status:      "completed",
		}); err != nil {
			t.Fatalf("RecordExecution: %v", err)
		}
	}

	raw, err := os.ReadFile(cronFile)
	if err != nil {
		t.Fatal(err)
	}
	var diskData NodeCronData
	if err := json.Unmarshal(raw, &diskData); err != nil {
		t.Fatal(err)
	}
	if len(diskData.Executions) != 100 {
		t.Fatalf("expected 100 capped executions, got %d", len(diskData.Executions))
	}

	// SyncOnConnect pushes cron_sync
	agentPeer.mu.Lock()
	agentPeer.controls = nil
	agentPeer.mu.Unlock()
	cs.SyncOnConnect("cron-node")

	agentPeer.mu.Lock()
	var synced bool
	for _, c := range agentPeer.controls {
		if c["type"] == "cron_sync" {
			synced = true
		}
	}
	agentPeer.mu.Unlock()
	if !synced {
		t.Fatal("expected cron_sync control frame on connect")
	}
}

func TestDirectMCPAdapter(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	ls := NewLogService()
	cb := NewExecCallbackService(nil)
	defer cb.ClearAll()
	es := NewExecService(hm, ls, cb, nil)
	fs := NewFileService(hm)
	cs := NewCronService(t.TempDir(), "Asia/Shanghai", hm)

	_, _ = hm.RegisterAgent(RegisterAgentOpts{
		HostID:    "mcp-node-1",
		Name:      "mcp-one",
		Hostname:  "mcp-host",
		IP:        "10.0.0.2",
		Platform:  "linux",
		AgentPeer: newMockPeer(protocol.Capabilities{}),
	})

	var adapter mcp.BackendAdapter = NewDirectMCPAdapter(hm, es, fs, cs)
	nodes, err := adapter.ListNodes(context.Background())
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(nodes) != 1 || nodes[0].ID != "mcp-node-1" {
		t.Fatalf("unexpected nodes: %+v", nodes)
	}
}

func TestExecCallbackNoRedirectAndLogsRace(t *testing.T) {
	var secondHits atomic.Int64
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	svc := NewExecCallbackService(nil)
	svc.retryDelaysMs = []int{1, 1}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			svc.SetLogService(NewLogService())
		}
	}()

	svc.deliverWithRetry(&pendingCallbackEntry{
		taskID:  "cb-1",
		command: "echo hi",
		callback: CallbackConfig{
			URL:        first.URL,
			Method:     http.MethodPost,
			TimeoutMs:  2000,
			MaxRetries: 0,
		},
	}, ExecCallbackPayload{
		Event:     "task.finished",
		Timestamp: time.Now().UnixMilli(),
	})
	<-done

	if secondHits.Load() != 0 {
		t.Fatalf("expected 0 redirect hits, got %d", secondHits.Load())
	}

	// Dynamic GT_WEBHOOK_BLOCK_PRIVATE_IP check after construction
	t.Setenv("GT_WEBHOOK_BLOCK_PRIVATE_IP", "true")
	req, err := http.NewRequest(http.MethodPost, second.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.httpClient.Do(req); err == nil {
		t.Fatal("expected loopback dial to be blocked when GT_WEBHOOK_BLOCK_PRIVATE_IP=true")
	}
}

func TestExecServiceFastFinishDeliversCallback(t *testing.T) {
	t.Run("waitMs=0 synchronous finish before SendCmdRPC returns", func(t *testing.T) {
		var delivered atomic.Int32
		deliveredTaskCh := make(chan string, 2)
		hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload ExecCallbackPayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
				delivered.Add(1)
				deliveredTaskCh <- payload.TaskID
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer hookSrv.Close()

		hm := NewHostManager(nil)
		defer hm.Close()
		cbSvc := NewExecCallbackService(hm)
		defer cbSvc.ClearAll()
		es := NewExecService(hm, NewLogService(), cbSvc, nil)

		agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
		agentPeer.onControl = func(ctrl map[string]any) {
			if ctrl["type"] == "cmd_exec" && ctrl["action"] == "start" {
				reqID, _ := ctrl["reqId"].(string)
				taskID, _ := ctrl["taskId"].(string)
				// Finish synchronously before resolving SendCmdRPC
				es.HandleAgentTaskFinished("fast-host", map[string]any{
					"taskId":     taskID,
					"status":     "completed",
					"exitCode":   float64(0),
					"stdout":     "fast-out",
					"durationMs": float64(1),
				})
				go hm.HandleAgentCmdRPCResponse(map[string]any{
					"type":    "cmd_exec_res",
					"reqId":   reqID,
					"success": true,
					"data":    map[string]any{"taskId": taskID, "status": "completed", "startTime": float64(time.Now().UnixMilli())},
				})
			}
		}
		_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "fast-host", AgentPeer: agentPeer})

		res := es.StartExecution(context.Background(), "fast-host", StartExecutionOptions{
			Command: "echo fast",
			WaitMs:  0,
			Callback: &CallbackConfig{
				URL:        hookSrv.URL,
				Method:     http.MethodPost,
				TimeoutMs:  2000,
				MaxRetries: 0,
			},
		})
		if res["success"] != true || res["callbackRegistered"] != true {
			t.Fatalf("unexpected StartExecution result: %+v", res)
		}
		select {
		case gotTask := <-deliveredTaskCh:
			if gotTask != res["taskId"] {
				t.Fatalf("callback taskId = %q, want %v", gotTask, res["taskId"])
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for webhook callback on fast waitMs=0 finish")
		}
		time.Sleep(30 * time.Millisecond)
		if delivered.Load() != 1 {
			t.Fatalf("expected exactly 1 callback delivery, got %d", delivered.Load())
		}
	})

	t.Run("waitMs=50 timeout delivers callback once", func(t *testing.T) {
		var delivered atomic.Int32
		deliveredTaskCh := make(chan string, 2)
		hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload ExecCallbackPayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
				delivered.Add(1)
				deliveredTaskCh <- payload.TaskID
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer hookSrv.Close()

		hm := NewHostManager(nil)
		defer hm.Close()
		cbSvc := NewExecCallbackService(hm)
		defer cbSvc.ClearAll()
		es := NewExecService(hm, NewLogService(), cbSvc, nil)

		var capturedTaskID atomic.Value
		agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
		agentPeer.onControl = func(ctrl map[string]any) {
			if ctrl["type"] == "cmd_exec" && ctrl["action"] == "start" {
				reqID, _ := ctrl["reqId"].(string)
				taskID, _ := ctrl["taskId"].(string)
				capturedTaskID.Store(taskID)
				go hm.HandleAgentCmdRPCResponse(map[string]any{
					"type":    "cmd_exec_res",
					"reqId":   reqID,
					"success": true,
					"data":    map[string]any{"taskId": taskID, "status": "running", "startTime": float64(time.Now().UnixMilli())},
				})
				go func() {
					time.Sleep(75 * time.Millisecond)
					es.HandleAgentTaskFinished("fast-host-50", map[string]any{
						"taskId":     taskID,
						"status":     "completed",
						"exitCode":   float64(0),
						"stdout":     "after-timeout",
						"durationMs": float64(75),
					})
				}()
			}
		}
		_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "fast-host-50", AgentPeer: agentPeer})

		res := es.StartExecution(context.Background(), "fast-host-50", StartExecutionOptions{
			Command: "sleep 0.08",
			WaitMs:  50,
			Callback: &CallbackConfig{
				URL:        hookSrv.URL,
				Method:     http.MethodPost,
				TimeoutMs:  2000,
				MaxRetries: 0,
			},
		})
		if res["success"] != true || res["completed"] != false || res["callbackRegistered"] != true {
			t.Fatalf("expected waitMs=50 timeout with callbackRegistered=true, got %+v", res)
		}
		select {
		case gotTask := <-deliveredTaskCh:
			if gotTask != capturedTaskID.Load() {
				t.Fatalf("callback taskId = %q, want %v", gotTask, capturedTaskID.Load())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for webhook callback on waitMs=50 timeout")
		}
		time.Sleep(30 * time.Millisecond)
		if delivered.Load() != 1 {
			t.Fatalf("expected exactly 1 callback delivery on waitMs=50 timeout, got %d", delivered.Load())
		}
	})
}

func TestExecServiceWaitHonorsContextCancel(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] == "cmd_exec" && ctrl["action"] == "start" {
			reqID, _ := ctrl["reqId"].(string)
			taskID, _ := ctrl["taskId"].(string)
			go hm.HandleAgentCmdRPCResponse(map[string]any{
				"type":    "cmd_exec_res",
				"reqId":   reqID,
				"success": true,
				"data":    map[string]any{"taskId": taskID, "status": "running", "startTime": float64(time.Now().UnixMilli())},
			})
		}
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "wait-host", AgentPeer: agentPeer})
	es := NewExecService(hm, NewLogService(), NewExecCallbackService(hm), nil)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	start := time.Now()
	res := es.StartExecution(ctx, "wait-host", StartExecutionOptions{Command: "sleep 10", WaitMs: 10000})
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("StartExecution did not honor ctx cancel promptly: %v", time.Since(start))
	}
	if res["success"] != false {
		t.Fatalf("expected failure on cancel, got %+v", res)
	}
}

func TestSessionUTF8BoundaryBuffering(t *testing.T) {
	sess := NewTerminalSession("u-host", nil, "main")
	defer sess.Destroy()
	peer := newMockPeer(protocol.Capabilities{})
	sess.Attach(peer)

	emoji := []byte("hi🎉end") // 🎉 is 4 bytes at indices 2..5
	sess.broadcastToClients(emoji[:4])
	sess.broadcastToClients(emoji[4:])

	peer.mu.Lock()
	defer peer.mu.Unlock()
	var combined strings.Builder
	for _, txt := range peer.texts {
		if !utf8.ValidString(txt) || strings.ContainsRune(txt, '\uFFFD') {
			t.Fatalf("corrupted UTF-8 frame: %q", txt)
		}
		combined.WriteString(txt)
	}
	if combined.String() != string(emoji) {
		t.Fatalf("combined = %q, want %q", combined.String(), string(emoji))
	}
}

func TestHostManagerReconnectClosedPeerAndCanceledRPC(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()

	p1 := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, err := hm.RegisterAgent(RegisterAgentOpts{HostID: "h-a", MachineID: "m-1", Name: "n1", AgentPeer: p1})
	if err != nil {
		t.Fatal(err)
	}
	// Mark p1 closed without unregistering yet
	_ = p1.Close(1000, "gone")

	p2 := newMockPeer(protocol.Capabilities{BinaryControl: true})
	_, err = hm.RegisterAgent(RegisterAgentOpts{HostID: "h-b", MachineID: "m-1", Name: "n2", AgentPeer: p2})
	if err != nil {
		t.Fatalf("expected reconnect with closed existing peer to succeed, got %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	resCmd := hm.SendCmdRPC(canceled, "h-b", map[string]any{"action": "list"}, time.Second)
	if resCmd["success"] != false {
		t.Fatalf("expected canceled SendCmdRPC failure, got %+v", resCmd)
	}
	resFile := hm.SendFileRPC(canceled, "h-b", "list", "/", nil, nil, time.Second)
	if resFile["success"] != false {
		t.Fatalf("expected canceled SendFileRPC failure, got %+v", resFile)
	}
}

func TestStreamChunkedDownloadPrefetchOrderingAndRangeZeroStat(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	fs := NewFileService(hm)

	payload := make([]byte, 3*DefaultDownloadChunkSize+12345)
	for i := range payload {
		payload[i] = byte('A' + (i % 26))
	}

	var statCount atomic.Int32
	var chunkReqCount atomic.Int32
	var inflight atomic.Int32
	var maxInflight atomic.Int32

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true, BinaryFile: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] != "file_rpc" {
			return
		}
		reqID, _ := ctrl["reqId"].(string)
		action, _ := ctrl["action"].(string)
		params, _ := ctrl["params"].(map[string]any)
		go func() {
			if action == "stat" {
				statCount.Add(1)
				hm.HandleAgentRPCResponse(map[string]any{
					"type":    "file_rpc_res",
					"reqId":   reqID,
					"success": true,
					"data":    map[string]any{"size": float64(len(payload)), "isDirectory": false},
				})
				return
			}
			if action != "download_chunk" {
				return
			}
			cur := inflight.Add(1)
			for {
				prev := maxInflight.Load()
				if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inflight.Add(-1)
			chunkReqCount.Add(1)

			if rh, _ := params["rangeHeader"].(string); rh == "bytes=100-" {
				// Return first slice in single RPC with range metadata + remaining chunks via stream.
				end := len(payload) - 1
				firstEnd := 100 + DefaultDownloadChunkSize
				chunk := payload[100:firstEnd]
				hm.HandleAgentRPCResponse(map[string]any{
					"type":    "file_rpc_res",
					"reqId":   reqID,
					"success": true,
					"data": map[string]any{
						"size":        float64(len(payload)),
						"offset":      float64(100),
						"length":      float64(len(chunk)),
						"rangeStart":  float64(100),
						"rangeEnd":    float64(end),
						"rangeLength": float64(len(payload) - 100),
						"rawBuffer":   chunk,
					},
				})
				return
			}

			if maxInline, ok := params["maxInlineBytes"].(int); ok && maxInline > 0 {
				hm.HandleAgentRPCResponse(map[string]any{
					"type":    "file_rpc_res",
					"reqId":   reqID,
					"success": true,
					"data":    map[string]any{"tooLargeForInline": true, "size": float64(len(payload))},
				})
				return
			}

			offF, _ := numVal(params["offset"])
			lenF, _ := numVal(params["length"])
			off := int(offF)
			length := int(lenF)
			// Delay chunk 0 slightly so later chunks finish out of order and verify ordered reassembly.
			if off == 0 {
				time.Sleep(15 * time.Millisecond)
			}
			chunk := payload[off : off+length]
			hm.HandleAgentRPCResponse(map[string]any{
				"type":    "file_rpc_res",
				"reqId":   reqID,
				"success": true,
				"data": map[string]any{
					"size":      float64(len(payload)),
					"offset":    float64(off),
					"length":    float64(length),
					"rawBuffer": chunk,
				},
			})
		}()
	}

	_, err := hm.RegisterAgent(RegisterAgentOpts{HostID: "dl-host", AgentPeer: agentPeer})
	if err != nil {
		t.Fatal(err)
	}

	// Full stream download: should use multi-worker prefetch without StatFile
	rc, totalSize, _, err := fs.OpenDownloadStream(context.Background(), "dl-host", "/tmp/big.bin", 0, 0, false, false)
	if err != nil {
		t.Fatalf("OpenDownloadStream: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll full: %v", err)
	}
	if totalSize != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("full download mismatch: total=%d got=%d equal=%v", totalSize, len(got), bytes.Equal(got, payload))
	}
	if maxInflight.Load() < 2 {
		t.Fatalf("expected concurrent prefetch workers >= 2, got %d", maxInflight.Load())
	}

	// Range download: should NOT issue StatFile RPC (0 extra Stat RTTs)
	rngRes, err := fs.OpenRangeDownloadStream(context.Background(), "dl-host", "/tmp/big.bin", "bytes=100-")
	if err != nil || rngRes.Reader == nil {
		t.Fatalf("OpenRangeDownloadStream: res=%+v err=%v", rngRes, err)
	}
	rngBytes, err := io.ReadAll(rngRes.Reader)
	_ = rngRes.Reader.Close()
	if err != nil {
		t.Fatalf("ReadAll range: %v", err)
	}
	if statCount.Load() != 0 {
		t.Fatalf("expected 0 stat RPCs for range download, got %d", statCount.Load())
	}
	if !bytes.Equal(rngBytes, payload[100:]) {
		t.Fatalf("range download mismatch: got=%d want=%d", len(rngBytes), len(payload)-100)
	}
}

func TestUploadChunkGzipCompressionRoundTrip(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	fs := NewFileService(hm)

	var seenBinary []byte
	var seenParams map[string]any
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true, BinaryFile: true})
	agentPeer.onBinary = func(pkt []byte) {
		dec, ok := protocol.DecodeBinaryJSONBufferPacket(pkt)
		if !ok || dec.MsgType != protocol.MsgFileChunkReq {
			return
		}
		if p, ok := dec.Meta["params"].(map[string]any); ok {
			seenParams = p
		}
		seenBinary = append([]byte(nil), dec.RawData...)
		reqID := dec.ID
		go hm.HandleAgentRPCResponse(map[string]any{
			"type":    "file_rpc_res",
			"reqId":   reqID,
			"success": true,
			"data":    map[string]any{"success": true},
		})
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "up-host", AgentPeer: agentPeer})

	plain := bytes.Repeat([]byte("log line compressible payload 1234567890\n"), 2000)
	res := fs.UploadChunk(context.Background(), "up-host", "/tmp", "app.log", plain, 0, true, true)
	if res["success"] != true {
		t.Fatalf("UploadChunk failed: %+v", res)
	}
	if seenParams["encoding"] != "gzip" {
		t.Fatalf("expected gzip encoding on compressible upload chunk, params=%+v", seenParams)
	}
	if len(seenBinary) >= len(plain) {
		t.Fatalf("expected compressed payload smaller than plain (%d vs %d)", len(seenBinary), len(plain))
	}
	gr, err := gzip.NewReader(bytes.NewReader(seenBinary))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	unzipped, _ := io.ReadAll(gr)
	_ = gr.Close()
	if !bytes.Equal(unzipped, plain) {
		t.Fatalf("decompressed upload mismatch")
	}
}

func TestSaveUploadedStreamSkipsCompressionAfterIncompressibleFirstChunk(t *testing.T) {
	hm := NewHostManager(nil)
	defer hm.Close()
	fs := NewFileService(hm)

	var mu sync.Mutex
	seenEnc := make(map[int64]string)
	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true, BinaryFile: true})
	agentPeer.onBinary = func(pkt []byte) {
		dec, ok := protocol.DecodeBinaryJSONBufferPacket(pkt)
		if !ok || dec.MsgType != protocol.MsgFileChunkReq {
			return
		}
		if p, ok := dec.Meta["params"].(map[string]any); ok {
			offF, _ := numVal(p["offset"])
			enc, _ := p["encoding"].(string)
			mu.Lock()
			seenEnc[int64(offF)] = enc
			mu.Unlock()
		}
		reqID := dec.ID
		go hm.HandleAgentRPCResponse(map[string]any{
			"type":    "file_rpc_res",
			"reqId":   reqID,
			"success": true,
			"data":    map[string]any{"success": true},
		})
	}
	_, _ = hm.RegisterAgent(RegisterAgentOpts{HostID: "up-rand-host", AgentPeer: agentPeer})

	// Chunk 0 (512 KiB): pseudo-random incompressible data (LFSR-like bytes).
	// Chunk 1 (512 KiB): highly compressible data — if chunk 0 disabled gzip for
	// the stream, chunk 1 must be sent uncompressed without probing/compressing.
	const chunkSize = 512 * 1024
	stream := make([]byte, chunkSize*2)
	var state uint64 = 0x9e3779b97f4a7c15
	for i := 0; i < chunkSize; i++ {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		stream[i] = byte(state)
	}
	for i := chunkSize; i < len(stream); i++ {
		stream[i] = 'A'
	}

	res := fs.SaveUploadedStream(context.Background(), "up-rand-host", "/tmp", "opaque.bin", bytes.NewReader(stream))
	if res["success"] != true {
		t.Fatalf("SaveUploadedStream failed: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenEnc[0] != "" {
		t.Fatalf("expected chunk 0 uncompressed, got %q", seenEnc[0])
	}
	if seenEnc[chunkSize] != "" {
		t.Fatalf("expected chunk 1 to skip compression after incompressible chunk 0, got %q", seenEnc[chunkSize])
	}
}

func TestExtractStreamChunkPassthroughStoredBlock(t *testing.T) {
	fs := NewFileService(nil)
	plain := bytes.Repeat([]byte("A"), 4096)
	res := map[string]any{
		"success": true,
		"data": map[string]any{
			"rawBuffer": plain,
		},
	}
	out, err := fs.extractStreamChunk(res, true, true)
	if err != nil {
		t.Fatalf("extractStreamChunk: %v", err)
	}
	// Stored-block (NoCompression) output must be >= len(plain) (header + stored block + trailer),
	// proving LZ77 re-compression was skipped, while still decoding cleanly as valid gzip.
	if len(out) <= len(plain) {
		t.Fatalf("expected stored-block gzip len > %d, got %d", len(plain), len(out))
	}
	gr, err := gzip.NewReader(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	got, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decoded mismatch: err=%v len=%d", err, len(got))
	}
}

func TestSessionBinaryTerminalFraming(t *testing.T) {
	sess := NewTerminalSession("bin-host", nil, "main")
	defer sess.Destroy()

	framedPeer := newMockPeer(protocol.Capabilities{BinaryControl: true, FramedTerminal: true})
	legacyPeer := newMockPeer(protocol.Capabilities{})
	sess.Attach(framedPeer)
	sess.Attach(legacyPeer)

	// Payload contains 0x08 (\b backspace), which must travel intact inside MsgTerminalRaw (0x03)
	// and never collide with text WS frames or UTF-8 truncation.
	rawOut := []byte("abc\x08\x08XYZ\r\n")
	sess.HandleData(rawOut)
	time.Sleep(25 * time.Millisecond)

	framedPeer.mu.Lock()
	var gotFramed []byte
	for _, b := range framedPeer.binaries {
		if pkt, ok := protocol.DecodeBinaryPacket(b); ok && pkt.MsgType == protocol.MsgTerminalRaw && pkt.ID == "main" {
			gotFramed = append(gotFramed, pkt.Payload...)
		}
	}
	framedTexts := len(framedPeer.texts)
	framedPeer.mu.Unlock()

	if framedTexts != 0 {
		t.Fatalf("expected 0 text frames sent to FramedTerminal peer, got %d", framedTexts)
	}
	if !bytes.Equal(gotFramed, rawOut) {
		t.Fatalf("framed output = %q, want %q", gotFramed, rawOut)
	}

	legacyPeer.mu.Lock()
	legacyOut := strings.Join(legacyPeer.texts, "")
	legacyBins := len(legacyPeer.binaries)
	legacyPeer.mu.Unlock()
	if legacyBins != 0 || legacyOut != string(rawOut) {
		t.Fatalf("legacy peer got bins=%d text=%q, want 0 and %q", legacyBins, legacyOut, string(rawOut))
	}

	// History caching check on new FramedTerminal peer attach
	framedLate := newMockPeer(protocol.Capabilities{BinaryControl: true, FramedTerminal: true})
	sess.Attach(framedLate)
	framedLate.mu.Lock()
	var lateHist []byte
	for _, b := range framedLate.binaries {
		if pkt, ok := protocol.DecodeBinaryPacket(b); ok && pkt.MsgType == protocol.MsgTerminalRaw {
			lateHist = append(lateHist, pkt.Payload...)
		}
	}
	framedLate.mu.Unlock()
	if !bytes.Contains(lateHist, []byte("XYZ")) {
		t.Fatalf("expected binary history replay to framedLate, got %q", lateHist)
	}
}

func BenchmarkFilePrefetchThroughput(b *testing.B) {
	hm := NewHostManager(nil)
	defer hm.Close()
	fs := NewFileService(hm)

	payload := make([]byte, 4*1024*1024)
	for i := range payload {
		payload[i] = byte('a' + (i % 26))
	}

	agentPeer := newMockPeer(protocol.Capabilities{BinaryControl: true, BinaryFile: true})
	agentPeer.onControl = func(ctrl map[string]any) {
		if ctrl["type"] != "file_rpc" {
			return
		}
		reqID, _ := ctrl["reqId"].(string)
		params, _ := ctrl["params"].(map[string]any)
		go func() {
			if maxInline, ok := params["maxInlineBytes"].(int); ok && maxInline > 0 {
				hm.HandleAgentRPCResponse(map[string]any{
					"type":    "file_rpc_res",
					"reqId":   reqID,
					"success": true,
					"data":    map[string]any{"tooLargeForInline": true, "size": float64(len(payload))},
				})
				return
			}
			offF, _ := numVal(params["offset"])
			lenF, _ := numVal(params["length"])
			off := int(offF)
			length := int(lenF)
			hm.HandleAgentRPCResponse(map[string]any{
				"type":    "file_rpc_res",
				"reqId":   reqID,
				"success": true,
				"data": map[string]any{
					"size":      float64(len(payload)),
					"offset":    float64(off),
					"length":    float64(length),
					"rawBuffer": payload[off : off+length],
				},
			})
		}()
	}
	if _, err := hm.RegisterAgent(RegisterAgentOpts{HostID: "bench-host", AgentPeer: agentPeer}); err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rc, _, _, err := fs.OpenDownloadStream(context.Background(), "bench-host", fmt.Sprintf("/tmp/bench-%d.bin", i), 0, 0, false, false)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, rc); err != nil {
			b.Fatal(err)
		}
		_ = rc.Close()
	}
}
