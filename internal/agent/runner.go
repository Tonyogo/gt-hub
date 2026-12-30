package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/client"
	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
	"github.com/Tonyogo/gt-hub/internal/version"
)

const (
	HandshakeTimeout  = 15 * time.Second
	HeartbeatInterval = 15 * time.Second
	HeartbeatTimeout  = 60 * time.Second
	maxReconnectDelay = 30 * time.Second
	maxPendingQueue   = 256 * 1024
)

var (
	agentHeartbeatInterval     = HeartbeatInterval
	agentHeartbeatTimeout      = HeartbeatTimeout
	agentHeartbeatWriteTimeout = 5 * time.Second
	agentBaseReconnectDelay    = 1000 * time.Millisecond
	agentDataReconnectDelays   = []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second}
)

type DaemonStartOpts struct {
	Server         string
	Key            string
	Context        string
	HostID         string
	PermissionMode string
	Workspace      string
	NoProxy        bool
	InternalDaemon bool
	Embedded       bool
	ReplacePID     int
	Store          *config.Store
	Stdout         io.Writer
	Stderr         io.Writer
}

func IsHeartbeatTimedOut(now, lastPong time.Time, activeFileRPC int, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = HeartbeatTimeout
	}
	elapsed := now.Sub(lastPong)
	if activeFileRPC > 0 {
		return elapsed > timeout*2
	}
	return elapsed > timeout
}

func getLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				if v4 := ipnet.IP.To4(); v4 != nil {
					return v4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

type agentRunner struct {
	opts       DaemonStartOpts
	store      *config.Store
	dm         *DaemonManager
	hostID     string
	hostName   string
	hostname   string
	machineID  string
	localIP    string
	startMs    int64
	permMode   security.PermissionMode
	taskMgr    *TaskManager
	cronSched  *CronScheduler
	mainHist   *HistoryBuffer
	stdout              io.Writer
	stderr              io.Writer
	myPID               int
	proxyStdClient      *http.Client
	proxyInsecureClient *http.Client

	mu               sync.Mutex
	flushMu          sync.Mutex
	daemonCtx        context.Context
	conn             *protocol.Conn
	connWriter       *protocol.AsyncWriter
	handshakeSettled bool
	ptyProc          PtyProcess
	ptyStdinWriter   *protocol.AsyncWriter
	ptyBatcher       *StreamBatcher
	ptyCols          int
	ptyRows          int
	ptyGen           int
	pendingOut       [][]byte
	pendingOutBytes  int
	streamMgr        *StreamSessionManager
	proxyHandler     *ProxyHandler
	dataConns        map[string]*protocol.Conn
	dataCancel       context.CancelFunc
	dataWG           sync.WaitGroup

	lastPong       atomic.Int64
	activeFileRPC  atomic.Int64
	exiting        atomic.Bool
	lastConnErr    string
	reconnectCount int
}

func RunDaemon(ctx context.Context, opts DaemonStartOpts) error {
	if ctx == nil {
		ctx = context.Background()
	}
	store := opts.Store
	if store == nil {
		store = config.DefaultStore()
	}
	dm := NewDaemonManager(store)
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	if opts.InternalDaemon {
		replacePID := opts.ReplacePID
		if replacePID <= 0 {
			if raw := strings.TrimSpace(os.Getenv("GT_REPLACE_PID")); raw != "" {
				replacePID, _ = strconv.Atoi(raw)
			}
			_ = os.Unsetenv("GT_REPLACE_PID")
		}
		if replacePID > 0 && replacePID != os.Getpid() && IsPIDAlive(replacePID) {
			time.Sleep(50 * time.Millisecond)
			TerminatePID(replacePID, 3*time.Second)
		}
	}

	machineID, _ := store.GetMachineID()
	hostID := strings.TrimSpace(opts.HostID)
	if hostID == "" {
		hostID = machineID
	}
	if hostID == "" {
		hostID = fmt.Sprintf("agent-%d", os.Getpid())
	}
	hostName := store.ResolveAgentName(currentEnvMap()).Name
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = hostName
	}

	permMode := security.PermissionMode(strings.TrimSpace(opts.PermissionMode))
	if permMode == "" {
		permMode = security.PermissionMode(strings.TrimSpace(os.Getenv("GT_PERMISSION_MODE")))
	}
	if permMode == "" {
		permMode = security.PermissionDefault
	}
	workspace := strings.TrimSpace(opts.Workspace)
	if workspace == "" {
		workspace = strings.TrimSpace(os.Getenv("GT_AGENT_WORKSPACE"))
	}
	opts.Workspace = workspace

	if !opts.Embedded {
		dm.EnsureStatusForPID(os.Getpid(), DaemonStatus{
			PID:             os.Getpid(),
			Name:            hostName,
			ID:              hostID,
			Server:          opts.Server,
			StartTime:       time.Now().UTC().Format(time.RFC3339Nano),
			LogFile:         dm.LogFile(),
			Version:         version.Get().Version,
			ConnectionState: "connecting",
		})
		defer dm.ClearStatusForPID(os.Getpid())
	}

	cfgDir := store.ConfigDir()
	tm := NewTaskManager(filepath.Join(cfgDir, "tasks"), true)
	defer tm.Shutdown()

	proxyStdClient, proxyInsecureClient := NewSharedProxyHTTPClients()
	defer proxyStdClient.CloseIdleConnections()
	defer proxyInsecureClient.CloseIdleConnections()

	r := &agentRunner{
		opts:                opts,
		store:               store,
		dm:                  dm,
		hostID:              hostID,
		hostName:            hostName,
		hostname:            hostname,
		machineID:           machineID,
		localIP:             getLocalIP(),
		startMs:             time.Now().UnixMilli(),
		permMode:            permMode,
		taskMgr:             tm,
		mainHist:            NewHistoryBuffer(DefaultMaxHistoryBytes, false, DefaultMaxHistoryLines),
		stdout:              stdout,
		stderr:              stderr,
		myPID:               os.Getpid(),
		proxyStdClient:      proxyStdClient,
		proxyInsecureClient: proxyInsecureClient,
		ptyCols:             80,
		ptyRows:             24,
		daemonCtx:           ctx,
	}

	r.cronSched = NewCronScheduler(CronSchedulerOptions{
		StorageFile: filepath.Join(cfgDir, "cron.json"),
		HistoryFile: filepath.Join(cfgDir, "schedule", "history.json"),
		CacheDir:    filepath.Join(cfgDir, "scripts", "cache"),
		TaskManager: tm,
		GetScriptContent: func(name string) (string, error) {
			cEnv := &client.ClientEnv{Server: opts.Server, Key: opts.Key, Store: store}
			resp, err := cEnv.Request(context.Background(), http.MethodGet, "/api/scripts/"+url.PathEscape(name), nil)
			if err != nil {
				return "", err
			}
			if resp.Data != nil {
				if dataObj, ok := resp.Data["data"].(map[string]any); ok {
					if content, ok := dataObj["content"].(string); ok {
						return content, nil
					}
				}
			}
			return "", errors.New(resp.ErrorText())
		},
	})
	r.cronSched.OnReport(func(rec CronExecutionRecord) {
		r.sendControl(map[string]any{
			"type":   "cron_report",
			"record": rec,
		}, rec.JobID)
	})
	r.cronSched.Start()
	defer r.cronSched.Stop()

	fmt.Fprintln(stdout, "---------------------------------------------------------")
	fmt.Fprintln(stdout, " Gemini Proxy Terminal Reverse Agent (gt agent)")
	fmt.Fprintf(stdout, " Host ID   : %s\n", hostID)
	fmt.Fprintf(stdout, " Host Name : %s (%s)\n", hostName, hostname)
	fmt.Fprintf(stdout, " IP / OS   : %s / %s\n", r.localIP, runtime.GOOS)
	fmt.Fprintf(stdout, " Target Hub: %s\n", opts.Server)
	fmt.Fprintf(stdout, " Perm Mode : %s\n", permMode)
	fmt.Fprintln(stdout, "---------------------------------------------------------")

	r.spawnMainPTY(ctx)
	defer r.closeMainPTY()

	for {
		if ctx.Err() != nil {
			r.exiting.Store(true)
			return nil
		}

		rejectedErr, err := r.connectAndServe(ctx)
		if rejectedErr != nil {
			r.exiting.Store(true)
			return rejectedErr
		}
		if ctx.Err() != nil {
			r.exiting.Store(true)
			return nil
		}

		r.reconnectCount++
		if err != nil {
			r.lastConnErr = err.Error()
		}
		if !opts.Embedded {
			dm.UpdateStatusForPID(r.myPID, map[string]any{
				"connectionState":   "reconnecting",
				"reconnectAttempts": r.reconnectCount,
				"lastError":         r.lastConnErr,
			})
		}

		exp := math.Min(float64(r.reconnectCount), 8)
		delay := time.Duration(float64(agentBaseReconnectDelay) * math.Pow(1.5, exp))
		if delay > maxReconnectDelay {
			delay = maxReconnectDelay
		}
		fmt.Fprintf(stdout, "[Agent] Reconnecting in %.1fs (attempt #%d)...\n", delay.Seconds(), r.reconnectCount)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			r.exiting.Store(true)
			return nil
		case <-timer.C:
		}
	}
}

func newConnAsyncWriter(conn *protocol.Conn, writeTimeout time.Duration, onAbortOrErr func()) *protocol.AsyncWriter {
	if writeTimeout <= 0 {
		writeTimeout = 15 * time.Second
	}
	wd := protocol.NewWriteWatchdog(writeTimeout, func() {
		_ = conn.CloseNow()
	})
	writeCtx := context.Background()
	return protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes:             protocol.DefaultWSQueueMaxBytes,
		EnablePriority:       true,
		HighPriorityMaxBytes: 4 * 1024 * 1024,
		WriteFn: func(frame protocol.AsyncFrame) error {
			wd.Arm()
			defer wd.Disarm()
			if frame.Binary {
				return conn.SendBinary(writeCtx, frame.Data)
			}
			return conn.SendTextBytes(writeCtx, frame.Data)
		},
		OnAbort: onAbortOrErr,
		OnError: func(error) {
			if onAbortOrErr != nil {
				onAbortOrErr()
			}
		},
	})
}

func encodeControlFrame(conn *protocol.Conn, payload map[string]any, id string) (protocol.AsyncFrame, error) {
	if conn.Caps().BinaryControl {
		pkt, err := protocol.EncodeControlJSONPacket(payload, protocol.ClampPacketID(id))
		if err != nil {
			return protocol.AsyncFrame{}, err
		}
		return protocol.AsyncFrame{Binary: true, Data: pkt}, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return protocol.AsyncFrame{}, err
	}
	return protocol.AsyncFrame{Binary: false, Data: []byte(protocol.WSPrefixJSON + string(raw))}, nil
}

func enqueueConnControl(conn *protocol.Conn, writer *protocol.AsyncWriter, payload map[string]any, id string) bool {
	if conn == nil || writer == nil {
		return false
	}
	frame, err := encodeControlFrame(conn, payload, id)
	if err != nil {
		return false
	}
	typ, _ := payload["type"].(string)
	if protocol.ShouldPrioritizeControlType(typ) {
		return writer.EnqueuePriorityOwned(frame)
	}
	return writer.EnqueueOwned(frame)
}

func isPriorityBinaryPacket(pkt []byte) bool {
	if len(pkt) == 0 {
		return false
	}
	switch pkt[0] {
	case protocol.MsgTerminalRaw, protocol.MsgStreamInput, protocol.MsgStreamOutput, protocol.MsgHistorySync, protocol.MsgControlJSON:
		return true
	default:
		return false
	}
}

func (r *agentRunner) activeConn() (*protocol.Conn, *protocol.AsyncWriter) {
	r.mu.Lock()
	c := r.conn
	w := r.connWriter
	r.mu.Unlock()
	return c, w
}

func (r *agentRunner) sendControl(payload map[string]any, id string) {
	c, w := r.activeConn()
	enqueueConnControl(c, w, payload, id)
}

func (r *agentRunner) sendBinary(pkt []byte) {
	if len(pkt) == 0 {
		return
	}
	_, w := r.activeConn()
	if w == nil {
		return
	}
	frame := protocol.AsyncFrame{Binary: true, Data: pkt}
	if isPriorityBinaryPacket(pkt) {
		_ = w.EnqueuePriority(frame)
	} else {
		_ = w.Enqueue(frame)
	}
}

func (r *agentRunner) sendMainTerminalChunk(c *protocol.Conn, w *protocol.AsyncWriter, chunk []byte) error {
	if c == nil || w == nil {
		return errors.New("agent connection not active")
	}
	payload := chunk
	if c.Caps().FramedTerminal {
		var err error
		payload, err = protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, "main", chunk)
		if err != nil {
			return err
		}
	}
	if !w.EnqueuePriority(protocol.AsyncFrame{Binary: true, Data: payload}) {
		return errors.New("agent high-priority queue full or closed")
	}
	return nil
}

func (r *agentRunner) writeMainPTY(data []byte) {
	if len(data) == 0 {
		return
	}
	r.mu.Lock()
	sw := r.ptyStdinWriter
	r.mu.Unlock()
	if sw != nil {
		_ = sw.Enqueue(protocol.AsyncFrame{Binary: true, Data: data})
	}
}

func (r *agentRunner) flushPendingOutput() {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	r.mu.Lock()
	c := r.conn
	w := r.connWriter
	settled := r.handshakeSettled
	queue := r.pendingOut
	if c == nil || w == nil || !settled || len(queue) == 0 {
		r.mu.Unlock()
		return
	}
	r.pendingOut = nil
	r.pendingOutBytes = 0
	r.mu.Unlock()

	for i, chunk := range queue {
		if err := r.sendMainTerminalChunk(c, w, chunk); err != nil {
			rem := queue[i:]
			remBytes := 0
			for _, b := range rem {
				remBytes += len(b)
			}
			r.mu.Lock()
			r.pendingOut = append(rem, r.pendingOut...)
			r.pendingOutBytes += remBytes
			for r.pendingOutBytes > maxPendingQueue && len(r.pendingOut) > 0 {
				dropped := r.pendingOut[0]
				r.pendingOut = r.pendingOut[1:]
				r.pendingOutBytes -= len(dropped)
			}
			r.mu.Unlock()
			return
		}
	}
}

func (r *agentRunner) sendHistorySync(replyIfEmpty bool) {
	histBuf := r.mainHist.Bytes()
	if len(histBuf) == 0 {
		if replyIfEmpty {
			r.sendControl(map[string]any{
				"type":    "history_sync",
				"history": "",
			}, r.hostID)
		}
		return
	}
	if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgHistorySync, protocol.ClampPacketID(r.hostID), histBuf); err == nil {
		r.sendBinary(pkt)
	}
}

func (r *agentRunner) closeMainPTY() {
	r.mu.Lock()
	b := r.ptyBatcher
	r.ptyBatcher = nil
	sw := r.ptyStdinWriter
	r.ptyStdinWriter = nil
	p := r.ptyProc
	r.ptyProc = nil
	r.mu.Unlock()

	if sw != nil {
		sw.Close(false)
	}
	if b != nil {
		b.Close()
	}
	if p != nil {
		_ = p.Kill("SIGTERM")
	}
}

func (r *agentRunner) spawnMainPTY(ctx context.Context) {
	r.closeMainPTY()
	r.mainHist.Reset()

	r.mu.Lock()
	r.ptyGen++
	gen := r.ptyGen
	cols := r.ptyCols
	rows := r.ptyRows
	r.mu.Unlock()

	sh := DefaultShell("")
	cwd := ResolveWorkingDir("")

	batcher := NewStreamBatcher(func(batch []byte) {
		r.mainHist.Push(batch)

		r.flushMu.Lock()
		defer r.flushMu.Unlock()

		r.mu.Lock()
		c := r.conn
		w := r.connWriter
		settled := r.handshakeSettled
		hasPending := len(r.pendingOut) > 0
		if c != nil && w != nil && settled && !hasPending {
			r.mu.Unlock()
			if err := r.sendMainTerminalChunk(c, w, batch); err == nil {
				return
			}
			r.mu.Lock()
		}
		r.pendingOut = append(r.pendingOut, append([]byte(nil), batch...))
		r.pendingOutBytes += len(batch)
		for r.pendingOutBytes > maxPendingQueue && len(r.pendingOut) > 0 {
			dropped := r.pendingOut[0]
			r.pendingOut = r.pendingOut[1:]
			r.pendingOutBytes -= len(dropped)
		}
		r.mu.Unlock()
	}, 8*time.Millisecond, 64*1024, 4096)

	proc, _, err := SpawnPTY(SpawnOptions{
		Command: sh,
		Shell:   sh,
		Cwd:     cwd,
		Env:     buildTaskEnv(map[string]string{"TERM_PROGRAM": "gemini-proxy-agent"}),
		Cols:    cols,
		Rows:    rows,
		TTY:     true,
	})
	if err != nil {
		batcher.Close()
		return
	}

	stdinWriter := protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes: protocol.DefaultStreamQueueMaxBytes,
		WriteFn: func(frame protocol.AsyncFrame) error {
			_, err := proc.Write(frame.Data)
			return err
		},
	})

	r.mu.Lock()
	r.ptyProc = proc
	r.ptyStdinWriter = stdinWriter
	r.ptyBatcher = batcher
	r.mu.Unlock()

	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rErr := proc.Read(buf)
			if n > 0 {
				batcher.Push(buf[:n])
			}
			if rErr != nil {
				break
			}
		}
		_, _ = proc.Wait()
		stdinWriter.Close(false)
		batcher.Close()

		r.mu.Lock()
		same := r.ptyGen == gen
		if same {
			r.ptyProc = nil
			r.ptyStdinWriter = nil
			r.ptyBatcher = nil
		}
		r.mu.Unlock()

		if same && !r.exiting.Load() && ctx.Err() == nil {
			r.mainHist.Reset()
			time.Sleep(500 * time.Millisecond)
			if !r.exiting.Load() && ctx.Err() == nil {
				r.spawnMainPTY(ctx)
			}
		}
	}()
}

func (r *agentRunner) connectAndServe(ctx context.Context) (rejectedErr error, err error) {
	isReconnection := r.reconnectCount > 0
	r.activeFileRPC.Store(0)

	wsURL, err := client.ResolveWsEndpointURL(r.opts.Server, "/api/terminal/agent-ws", map[string]string{
		"hostId":            r.hostID,
		"name":              r.hostName,
		"hostname":          r.hostname,
		"ip":                r.localIP,
		"platform":          runtime.GOOS,
		"machineId":         r.machineID,
		"version":           version.Get().Version,
		"startTime":         strconv.FormatInt(r.startMs, 10),
		"protocolVersion":   strconv.Itoa(protocol.ProtocolVersion),
		"binaryControl":     "1",
		"binaryFile":        "1",
		"framedTerminal":    "1",
		"proxyDataChannels": "1",
		"maxProxyChunk":     strconv.Itoa(protocol.MaxProxyChunkBytes),
	})
	if err != nil {
		return nil, err
	}

	headers := http.Header{}
	if r.opts.Key != "" {
		headers.Set("x-admin-key", r.opts.Key)
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, HandshakeTimeout)
	conn, _, err := protocol.Dial(dialCtx, wsURL, headers, true)
	dialCancel()
	if err != nil {
		return nil, err
	}

	r.reconnectCount = 0
	r.lastConnErr = ""
	r.lastPong.Store(time.Now().UnixMilli())
	if !r.opts.Embedded {
		r.dm.UpdateStatusForPID(r.myPID, map[string]any{
			"connectionState":   "online",
			"reconnectAttempts": 0,
			"lastError":         nil,
			"lastConnectedAt":   time.Now().UTC().Format(time.RFC3339Nano),
		})
	}

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	hbInterval, hbTimeout, _ := agentHeartbeatInterval, agentHeartbeatTimeout, agentHeartbeatWriteTimeout
	connWriter := newConnAsyncWriter(conn, 15*time.Second, func() {
		connCancel()
		_ = conn.CloseNow()
	})

	proxyHandler := NewProxyHandler(ProxyHandlerOptions{
		Enabled:        !r.opts.NoProxy,
		MaxChunkBytes:  protocol.DefaultProxyChunkBytes,
		StdClient:      r.proxyStdClient,
		InsecureClient: r.proxyInsecureClient,
		SendControl: func(msg map[string]any, id string) {
			enqueueConnControl(conn, connWriter, msg, id)
		},
		SendBinary: func(pkt []byte) {
			_ = connWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt})
		},
		SendBinaryWait: func(sendCtx context.Context, pkt []byte) bool {
			return connWriter.EnqueueWait(sendCtx, protocol.AsyncFrame{Binary: true, Data: pkt}, 512*1024)
		},
		SendBinaryWaitOwned: func(sendCtx context.Context, pkt []byte, release func()) bool {
			return connWriter.EnqueueWaitOwned(sendCtx, protocol.AsyncFrame{Binary: true, Data: pkt, Release: release}, 512*1024)
		},
		OnActivity: func() {
			r.lastPong.Store(time.Now().UnixMilli())
		},
	})

	streamMgr := NewStreamSessionManager(
		func(pkt []byte) {
			_ = connWriter.EnqueuePriority(protocol.AsyncFrame{Binary: true, Data: pkt})
		},
		func(ctrl map[string]any) {
			id := strVal(ctrl, "taskId")
			if id == "" {
				id = strVal(ctrl, "paneId")
			}
			enqueueConnControl(conn, connWriter, ctrl, id)
		},
		DefaultMaxHistoryBytes,
	)

	r.mu.Lock()
	r.conn = conn
	r.connWriter = connWriter
	r.handshakeSettled = false
	r.proxyHandler = proxyHandler
	r.streamMgr = streamMgr
	r.mu.Unlock()

	defer func() {
		r.closeDataChannels()
		proxyHandler.CloseAll()
		streamMgr.CloseAll()
		connWriter.Close(false)
		r.mu.Lock()
		if r.conn == conn {
			r.conn = nil
			r.connWriter = nil
			r.handshakeSettled = false
			r.proxyHandler = nil
			r.streamMgr = nil
		}
		r.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		connWriter.Wait()
	}()

	// Registration grace timer (3s fallback if legacy Hub doesn't send registered)
	graceTimer := time.AfterFunc(3*time.Second, func() {
		r.mu.Lock()
		if r.conn == conn && !r.handshakeSettled {
			r.handshakeSettled = true
			cols, rows := r.ptyCols, r.ptyRows
			r.mu.Unlock()
			enqueueConnControl(conn, connWriter, map[string]any{"type": "resize", "cols": cols, "rows": rows}, r.hostID)
			r.flushPendingOutput()
			return
		}
		r.mu.Unlock()
	})
	defer graceTimer.Stop()

	// Heartbeat loop (non-blocking enqueue to connWriter, immediate timeout detection on stalled connections)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				lastPong := time.UnixMilli(r.lastPong.Load())
				if IsHeartbeatTimedOut(time.Now(), lastPong, int(r.activeFileRPC.Load()), hbTimeout) {
					connCancel()
					_ = conn.CloseNow()
					return
				}
				if !enqueueConnControl(conn, connWriter, map[string]any{"type": "ping"}, r.hostID) {
					connCancel()
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	defer func() {
		connCancel()
		<-hbDone
	}()

	for {
		isBin, data, readErr := conn.ReadMessage(connCtx)
		if readErr != nil {
			var closeErr websocket.CloseError
			if errors.As(readErr, &closeErr) && closeErr.Code == 4009 {
				return fmt.Errorf("registration rejected by server: %s", closeErr.Reason), nil
			}
			return nil, readErr
		}
		r.lastPong.Store(time.Now().UnixMilli())

		if rej := r.handleWSFrame(connCtx, conn, isBin, data, graceTimer, isReconnection, proxyHandler, streamMgr); rej != nil {
			return rej, nil
		}
	}
}

func (r *agentRunner) handleWSFrame(
	connCtx context.Context,
	conn *protocol.Conn,
	isBin bool,
	data []byte,
	graceTimer *time.Timer,
	isReconnection bool,
	proxyHandler *ProxyHandler,
	streamMgr *StreamSessionManager,
) error {
	var control map[string]any

	if isBin && len(data) > 0 {
		switch data[0] {
		case protocol.MsgFileChunkReq:
			if pkt, ok := protocol.DecodeBinaryJSONBufferPacket(data); ok {
				r.activeFileRPC.Add(1)
				params, _ := pkt.Meta["params"].(map[string]any)
				reqCtrl := map[string]any{
					"type":   "file_rpc",
					"reqId":  pkt.ID,
					"action": pkt.Meta["action"],
					"path":   pkt.Meta["path"],
					"params": params,
				}
				go func() {
					defer r.activeFileRPC.Add(-1)
					HandleFileRPC(reqCtrl, pkt.RawData, FileRPCOptions{
						DefaultPermissionMode: r.permMode,
						DefaultWorkspace:      r.opts.Workspace,
						BinaryFile:            conn.Caps().BinaryFile,
						SendControl: func(msg map[string]any, id string) {
							r.sendControl(msg, id)
						},
						SendBinary: func(b []byte) { r.sendBinary(b) },
						OnActivity: func() { r.lastPong.Store(time.Now().UnixMilli()) },
					})
				}()
				return nil
			}

		case protocol.MsgControlJSON:
			if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
				control = ctrl
			} else {
				return nil
			}

		case protocol.MsgStreamInput:
			if dec, ok := protocol.DecodeBinaryPacket(data); ok {
				streamMgr.WriteInput(dec.ID, dec.Payload)
				return nil
			}

		case protocol.MsgTerminalRaw:
			if dec, ok := protocol.DecodeBinaryPacket(data); ok {
				if dec.ID == "main" {
					r.writeMainPTY(dec.Payload)
				} else {
					ensureLegacyPaneStream(streamMgr, dec.ID, 80, 24)
					streamMgr.WriteInput("pane-"+dec.ID, dec.Payload)
				}
				return nil
			}

		case protocol.MsgProxyHTTPReqBody, protocol.MsgProxyTCPData, protocol.MsgProxyHTTPResBody:
			if dec, ok := protocol.DecodeBinaryPacket(data); ok {
				if proxyHandler.HandleBinaryFrame(dec) {
					return nil
				}
			}
		}
		if control == nil && conn.Caps().FramedTerminal {
			return nil
		}
	}

	if control == nil {
		msgStr := string(data)
		if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &parsed); err == nil {
				control = parsed
			}
		} else if strings.HasPrefix(msgStr, "{") {
			var parsed map[string]any
			if err := json.Unmarshal(data, &parsed); err == nil && protocol.IsValidControlPayload(parsed) {
				control = parsed
			}
		}
		if control == nil {
			r.writeMainPTY(data)
			return nil
		}
	}

	if proxyHandler.HandleControlMessage(control) {
		return nil
	}

	typ := strVal(control, "type")
	switch typ {
	case "rejected":
		reason := strVal(control, "reason")
		if reason == "" {
			reason = "Registration conflict"
		}
		return fmt.Errorf("registration rejected by server: %s", reason)

	case "ping":
		r.sendControl(map[string]any{"type": "pong"}, r.hostID)

	case "pong":
		r.lastPong.Store(time.Now().UnixMilli())

	case "registered":
		if graceTimer != nil {
			graceTimer.Stop()
		}
		r.mu.Lock()
		if caps, ok := control["capabilities"].(map[string]any); ok {
			cur := conn.Caps()
			if b, ok := caps["binaryControl"].(bool); ok {
				cur.BinaryControl = b
			}
			if b, ok := caps["binaryFile"].(bool); ok {
				cur.BinaryFile = b
			}
			if b, ok := caps["framedTerminal"].(bool); ok {
				cur.FramedTerminal = b
			}
			if chunkN, ok := int64Val(caps, "maxProxyChunk"); ok && chunkN >= int64(protocol.DefaultProxyChunkBytes) {
				n := int(chunkN)
				if n > protocol.MaxProxyChunkBytes {
					n = protocol.MaxProxyChunkBytes
				}
				cur.MaxProxyChunk = n
				proxyHandler.SetMaxChunkBytes(n)
			}
			conn.SetCaps(cur)
		}
		r.handshakeSettled = true
		cols, rows := r.ptyCols, r.ptyRows
		r.mu.Unlock()

		r.sendControl(map[string]any{"type": "resize", "cols": cols, "rows": rows}, r.hostID)
		r.flushPendingOutput()
		if isReconnection && r.mainHist.Size() > 0 {
			r.sendHistorySync(false)
		}
		streamMgr.SendAllPaneHistorySync()

		if sessionID := strVal(control, "proxyDataSessionId"); sessionID != "" && !r.opts.NoProxy {
			count := 4
			if rec, ok := int64Val(control, "recommendedDataChannels"); ok && rec > 0 {
				count = int(rec)
			}
			if count > 16 {
				count = 16
			}
			r.openDataChannels(connCtx, sessionID, count, conn.Caps().BinaryControl, proxyHandler)
		}

	case "file_rpc":
		sanitizedCtrl := make(map[string]any, len(control))
		for k, v := range control {
			sanitizedCtrl[k] = v
		}
		delete(sanitizedCtrl, "permissionMode")
		delete(sanitizedCtrl, "workspace")
		r.activeFileRPC.Add(1)
		go func() {
			defer r.activeFileRPC.Add(-1)
			HandleFileRPC(sanitizedCtrl, nil, FileRPCOptions{
				DefaultPermissionMode: r.permMode,
				DefaultWorkspace:      r.opts.Workspace,
				TrustCallerPolicy:     false,
				BinaryFile:            conn.Caps().BinaryFile,
				SendControl:           func(msg map[string]any, id string) { r.sendControl(msg, id) },
				SendBinary:            func(b []byte) { r.sendBinary(b) },
				OnActivity:            func() { r.lastPong.Store(time.Now().UnixMilli()) },
			})
		}()

	case "cmd_exec":
		if strVal(control, "action") == "start_stream" {
			cols, rows := 80, 24
			if c, ok := int64Val(control, "cols"); ok {
				cols = int(c)
			}
			if rw, ok := int64Val(control, "rows"); ok {
				rows = int(rw)
			}
			timeoutMs := 0
			if to, ok := int64Val(control, "timeoutMs"); ok {
				timeoutMs = int(to)
			}
			tty, hasTTY := boolVal(control, "tty")
			if !hasTTY {
				tty = true
			}
			interactive, _ := boolVal(control, "interactive")
			stdinEOF, _ := boolVal(control, "stdinEof")
			envMap := map[string]string{}
			if rawEnv, ok := control["env"].(map[string]any); ok {
				for k, v := range rawEnv {
					if v != nil {
						envMap[k] = fmt.Sprint(v)
					}
				}
			}
			streamMgr.StartStreamAsync(StreamStartOpts{
				TaskID:      strVal(control, "taskId"),
				Command:     strVal(control, "command"),
				Cwd:         strVal(control, "cwd"),
				Env:         envMap,
				Cols:        cols,
				Rows:        rows,
				TimeoutMs:   timeoutMs,
				TTY:         tty,
				Interactive: interactive,
				StdinEOF:    stdinEOF,
			})
			return nil
		}
		go HandleCmdExec(control, r.taskMgr, func(msg map[string]any, id string) { r.sendControl(msg, id) })

	case "cmd_stream_input":
		if b64 := strVal(control, "data"); b64 != "" {
			if raw, err := decodeBase64Any(b64); err == nil {
				streamMgr.WriteInput(strVal(control, "taskId"), raw)
			}
		}

	case "cmd_stream_resize":
		cols, _ := int64Val(control, "cols")
		rows, _ := int64Val(control, "rows")
		streamMgr.Resize(strVal(control, "taskId"), int(cols), int(rows))

	case "cmd_stream_kill":
		streamMgr.Kill(strVal(control, "taskId"), strVal(control, "signal"))

	case "cmd_stream_eof":
		streamMgr.SendEOF(strVal(control, "taskId"))

	case "cron_sync", "cron_trigger", "cron_list", "cron_history":
		go HandleCronControl(control, r.cronSched, func(msg map[string]any, id string) { r.sendControl(msg, id) })

	case "resize":
		paneID := strVal(control, "paneId")
		colsRaw, _ := int64Val(control, "cols")
		rowsRaw, _ := int64Val(control, "rows")
		cols, rows := ClampTermSize(int(colsRaw), int(rowsRaw))
		if paneID != "" && paneID != "main" {
			ensureLegacyPaneStream(streamMgr, paneID, cols, rows)
			streamMgr.Resize("pane-"+paneID, cols, rows)
			return nil
		}
		r.mu.Lock()
		r.ptyCols = cols
		r.ptyRows = rows
		p := r.ptyProc
		r.mu.Unlock()
		if p != nil {
			_ = p.Resize(cols, rows)
		}

	case "reset":
		paneID := strVal(control, "paneId")
		if paneID != "" && paneID != "main" {
			streamMgr.Kill("pane-"+paneID, "SIGTERM")
			ensureLegacyPaneStream(streamMgr, paneID, 80, 24)
			return nil
		}
		r.mu.Lock()
		dCtx := r.daemonCtx
		r.mu.Unlock()
		if dCtx == nil {
			dCtx = context.Background()
		}
		r.spawnMainPTY(dCtx)
		r.mu.Lock()
		cols, rows := r.ptyCols, r.ptyRows
		r.mu.Unlock()
		r.sendControl(map[string]any{"type": "resize", "cols": cols, "rows": rows}, r.hostID)

	case "history_req":
		paneID := strVal(control, "paneId")
		if paneID != "" && paneID != "main" {
			streamID := "pane-" + paneID
			if streamMgr.HasSession(streamID) {
				streamMgr.SendHistorySync(streamID, paneID, true)
			} else {
				r.sendControl(map[string]any{"type": "history_sync", "paneId": paneID, "history": ""}, r.hostID)
			}
			return nil
		}
		r.sendHistorySync(true)

	case "pane_close":
		paneID := strVal(control, "paneId")
		if paneID != "" && paneID != "main" {
			streamMgr.Kill("pane-"+paneID, "SIGTERM")
		}
	}
	return nil
}

func (r *agentRunner) closeDataChannels() {
	r.mu.Lock()
	if r.dataCancel != nil {
		r.dataCancel()
		r.dataCancel = nil
	}
	conns := make([]*protocol.Conn, 0, len(r.dataConns))
	for _, c := range r.dataConns {
		if c != nil {
			conns = append(conns, c)
		}
	}
	r.dataConns = nil
	r.mu.Unlock()

	for _, c := range conns {
		_ = c.CloseNow()
	}
	r.dataWG.Wait()
}

func (r *agentRunner) openDataChannels(parentCtx context.Context, sessionID string, count int, binaryControl bool, proxyHandler *ProxyHandler) {
	r.closeDataChannels()
	dataCtx, dataCancel := context.WithCancel(parentCtx)
	r.mu.Lock()
	r.dataCancel = dataCancel
	r.dataConns = make(map[string]*protocol.Conn, count)
	r.mu.Unlock()

	for i := 0; i < count; i++ {
		channelID := strconv.Itoa(i)
		r.dataWG.Add(1)
		go func(cid string) {
			defer r.dataWG.Done()
			r.runDataChannel(dataCtx, sessionID, cid, binaryControl, proxyHandler)
		}(channelID)
	}
}

func (r *agentRunner) runDataChannel(ctx context.Context, sessionID, channelID string, binaryControl bool, ph *ProxyHandler) {
	bcVal := "0"
	if binaryControl {
		bcVal = "1"
	}
	wsURL, err := client.ResolveWsEndpointURL(r.opts.Server, "/api/terminal/agent-data-ws", map[string]string{
		"hostId":        r.hostID,
		"sessionId":     sessionID,
		"channelId":     channelID,
		"binaryControl": bcVal,
		"maxProxyChunk": strconv.Itoa(protocol.MaxProxyChunkBytes),
	})
	if err != nil {
		return
	}
	headers := http.Header{}
	if r.opts.Key != "" {
		headers.Set("x-admin-key", r.opts.Key)
	}

	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		fatalReject, readErr := r.serveSingleDataChannel(ctx, wsURL, headers, channelID, attempt, binaryControl, ph)
		if fatalReject || ctx.Err() != nil {
			return
		}
		if readErr == nil {
			attempt = 0
		}
		delays := agentDataReconnectDelays
		if len(delays) == 0 {
			delays = []time.Duration{time.Second}
		}
		idx := attempt
		if idx >= len(delays) {
			idx = len(delays) - 1
		}
		delay := delays[idx]
		attempt++

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *agentRunner) serveSingleDataChannel(
	ctx context.Context,
	wsURL string,
	headers http.Header,
	channelID string,
	attempt int,
	binaryControl bool,
	ph *ProxyHandler,
) (fatalReject bool, err error) {
	dialCtx, dialCancel := context.WithTimeout(ctx, HandshakeTimeout)
	dc, resp, err := protocol.Dial(dialCtx, wsURL, headers, false) // compression disabled
	dialCancel()
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return true, err
			}
			_ = resp.Body.Close()
		}
		return false, err
	}
	dcCaps := dc.Caps()
	dcCaps.BinaryControl = binaryControl
	dc.SetCaps(dcCaps)

	connKey := channelID + "#" + strconv.Itoa(attempt)
	r.mu.Lock()
	if r.dataConns != nil {
		r.dataConns[connKey] = dc
	}
	r.mu.Unlock()

	dcWriter := newConnAsyncWriter(dc, 15*time.Second, func() {
		_ = dc.CloseNow()
	})
	sinkID := "dc-" + connKey
	sink := NewProxySinkWithWaitOwned(
		func(msg map[string]any, id string) {
			enqueueConnControl(dc, dcWriter, msg, id)
		},
		func(pkt []byte) {
			_ = dcWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt})
		},
		func(sendCtx context.Context, pkt []byte) bool {
			return dcWriter.EnqueueWait(sendCtx, protocol.AsyncFrame{Binary: true, Data: pkt}, 512*1024)
		},
		func(sendCtx context.Context, pkt []byte, release func()) bool {
			return dcWriter.EnqueueWaitOwned(sendCtx, protocol.AsyncFrame{Binary: true, Data: pkt, Release: release}, 512*1024)
		},
	)

	defer func() {
		ph.CloseForSink(sinkID)
		dcWriter.Close(false)
		r.mu.Lock()
		delete(r.dataConns, connKey)
		r.mu.Unlock()
		_ = dc.Close(websocket.StatusNormalClosure, "")
		dcWriter.Wait()
	}()

	for {
		isBin, data, readErr := dc.ReadMessage(ctx)
		if readErr != nil {
			var ce websocket.CloseError
			if errors.As(readErr, &ce) && (ce.Code == websocket.StatusPolicyViolation || ce.Code == 4009 || ce.Code == websocket.StatusNormalClosure) {
				return true, readErr
			}
			return false, readErr
		}
		if isBin && len(data) > 0 {
			if data[0] == protocol.MsgControlJSON {
				if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
					if strVal(ctrl, "type") == "ping" {
						enqueueConnControl(dc, dcWriter, map[string]any{"type": "pong"}, r.hostID)
					} else {
						ph.HandleControlMessageWithSink(ctrl, sinkID, sink)
					}
				}
				continue
			}
			if dec, ok := protocol.DecodeBinaryPacket(data); ok {
				ph.HandleBinaryFrame(dec)
			}
			continue
		}
		msgStr := string(data)
		if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
			var ctrl map[string]any
			if json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &ctrl) == nil {
				if strVal(ctrl, "type") == "ping" {
					enqueueConnControl(dc, dcWriter, map[string]any{"type": "pong"}, r.hostID)
				} else {
					ph.HandleControlMessageWithSink(ctrl, sinkID, sink)
				}
			}
		}
	}
}

func ensureLegacyPaneStream(streamMgr *StreamSessionManager, paneID string, cols, rows int) {
	if paneID == "" || paneID == "main" || streamMgr == nil {
		return
	}
	streamID := "pane-" + paneID
	if streamMgr.HasSession(streamID) {
		return
	}
	validCols, validRows := ClampTermSize(cols, rows)
	streamMgr.StartStreamAsync(StreamStartOpts{
		TaskID:      streamID,
		Command:     DefaultShell(""),
		Env:         map[string]string{"TERM_PROGRAM": "gemini-proxy-agent"},
		Cols:        validCols,
		Rows:        validRows,
		TTY:         true,
		Interactive: true,
	})
}

func decodeBase64Any(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
