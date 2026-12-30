package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/terminal"
)

const (
	agentHeartbeatIntervalDefault = 30 * time.Second
	agentHeartbeatTimeoutDefault  = 75 * time.Second
)

var sensitiveWSQueryKeys = map[string]bool{
	"key":         true,
	"x-admin-key": true,
	"admin_key":   true,
	"ticket":      true,
}

func RedactWSURLSecrets(rawURL string) string {
	if rawURL == "" || !strings.Contains(rawURL, "?") {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		if idx := strings.IndexByte(rawURL, '?'); idx != -1 {
			return rawURL[:idx]
		}
		return rawURL
	}
	q := u.Query()
	mutated := false
	for k := range q {
		if sensitiveWSQueryKeys[strings.ToLower(k)] {
			q.Set(k, "***")
			mutated = true
		}
	}
	if !mutated {
		return rawURL
	}
	// Format cleanly keeping unescaped *** where convenient or standard encoded form.
	u.RawQuery = strings.ReplaceAll(q.Encode(), "%2A%2A%2A", "***")
	return u.String()
}

const wsPeerWriteTimeout = 15 * time.Second

var errWSQueueOverflow = errors.New("websocket outbound queue overflow")

type wsPeer struct {
	conn     *protocol.Conn
	caps     protocol.Capabilities
	endpoint string
	writer   *protocol.AsyncWriter

	mu     sync.Mutex
	closed bool
}

func newWSPeer(conn *protocol.Conn, caps protocol.Capabilities, endpoint string) *wsPeer {
	conn.SetCaps(caps)
	enablePriority := endpoint == "agent-ws" || endpoint == "agent-data-ws" || endpoint == "proxy-ws"
	highMaxBytes := int64(0)
	if enablePriority {
		highMaxBytes = 4 * 1024 * 1024
	}
	p := &wsPeer{
		conn:     conn,
		caps:     caps,
		endpoint: endpoint,
	}
	wd := protocol.NewWriteWatchdog(wsPeerWriteTimeout, func() {
		p.forceClose()
	})
	writeCtx := context.Background()
	p.writer = protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes:             protocol.DefaultWSQueueMaxBytes,
		EnablePriority:       enablePriority,
		HighPriorityMaxBytes: highMaxBytes,
		WriteFn: func(frame protocol.AsyncFrame) error {
			wd.Arm()
			defer wd.Disarm()
			if frame.Binary {
				return p.conn.SendBinary(writeCtx, frame.Data)
			}
			return p.conn.SendTextBytes(writeCtx, frame.Data)
		},
		OnAbort: func() {
			p.forceClose()
		},
		OnError: func(error) {
			p.forceClose()
		},
	})
	return p
}

func (p *wsPeer) forceClose() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	_ = p.conn.CloseNow()
}

func (p *wsPeer) enqueueFrame(ctx context.Context, frame protocol.AsyncFrame, priority bool, owned bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if !p.IsOpen() {
		return errors.New("websocket connection closed")
	}
	ok := false
	switch {
	case priority && owned:
		ok = p.writer.EnqueuePriorityOwned(frame)
	case priority:
		ok = p.writer.EnqueuePriority(frame)
	case owned:
		ok = p.writer.EnqueueOwned(frame)
	default:
		ok = p.writer.Enqueue(frame)
	}
	if !ok {
		if !p.IsOpen() {
			return errors.New("websocket connection closed")
		}
		go p.forceClose()
		return errWSQueueOverflow
	}
	return nil
}

func (p *wsPeer) SendControl(ctx context.Context, payload map[string]any, id string) error {
	typ, _ := payload["type"].(string)
	priority := protocol.ShouldPrioritizeControlType(typ)
	if p.conn.Caps().BinaryControl {
		safeID := protocol.ClampPacketID(id)
		pkt, err := protocol.EncodeControlJSONPacket(payload, safeID)
		if err != nil {
			return err
		}
		return p.enqueueFrame(ctx, protocol.AsyncFrame{Binary: true, Data: pkt}, priority, true)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	buf := make([]byte, len(protocol.WSPrefixJSON)+len(raw))
	copy(buf, protocol.WSPrefixJSON)
	copy(buf[len(protocol.WSPrefixJSON):], raw)
	return p.enqueueFrame(ctx, protocol.AsyncFrame{Binary: false, Data: buf}, priority, true)
}

func (p *wsPeer) isPriorityBinary(payload []byte) bool {
	if p.endpoint == "agent-ws" && len(payload) > 0 {
		switch payload[0] {
		case protocol.MsgTerminalRaw, protocol.MsgStreamInput, protocol.MsgStreamOutput, protocol.MsgHistorySync, protocol.MsgControlJSON:
			return true
		}
	}
	return false
}

func (p *wsPeer) SendBinary(ctx context.Context, payload []byte) error {
	return p.enqueueFrame(ctx, protocol.AsyncFrame{Binary: true, Data: payload}, p.isPriorityBinary(payload), false)
}

func (p *wsPeer) SendBinaryOwned(ctx context.Context, payload []byte, release func()) error {
	return p.enqueueFrame(ctx, protocol.AsyncFrame{Binary: true, Data: payload, Release: release}, p.isPriorityBinary(payload), true)
}

func (p *wsPeer) SendBinaryWaitOwned(ctx context.Context, payload []byte, reserveBytes int64, release func()) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if !p.IsOpen() {
		return errors.New("websocket connection closed")
	}
	if !p.writer.EnqueueWaitOwned(ctx, protocol.AsyncFrame{Binary: true, Data: payload, Release: release}, reserveBytes) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return errors.New("websocket connection closed")
	}
	return nil
}

func (p *wsPeer) SendText(ctx context.Context, text string) error {
	priority := p.endpoint == "agent-ws" && !strings.HasPrefix(text, protocol.WSPrefixJSON)
	return p.enqueueFrame(ctx, protocol.AsyncFrame{Binary: false, Data: []byte(text)}, priority, true)
}

func (p *wsPeer) ReadMessage(ctx context.Context) (bool, []byte, error) {
	return p.conn.ReadMessage(ctx)
}

func (p *wsPeer) Close(code websocket.StatusCode, reason string) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	if p.writer != nil {
		p.writer.Close(false)
	}
	return p.conn.Close(code, reason)
}

func (p *wsPeer) CloseGraceful(code websocket.StatusCode, reason string, timeout time.Duration) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	if p.writer != nil {
		p.writer.Close(true)
		done := make(chan struct{})
		go func() {
			p.writer.Wait()
			close(done)
		}()
		timer := time.NewTimer(timeout)
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			p.writer.Close(false)
		}
	}
	return p.conn.Close(code, reason)
}

func (p *wsPeer) closeWithDeadline(code websocket.StatusCode, reason string, timeout time.Duration) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	if p.writer != nil {
		p.writer.Close(false)
	}
	// coder/websocket.Close() acquires an internal closing flag via CAS, so a
	// subsequent CloseNow() cannot interrupt an in-flight Close() handshake
	// (which can wait up to 5s per phase). Wait up to timeout, then return.
	// Wait briefly for the close handshake inside a goroutine; in Shutdown,
	// we bound total wait with timeout and do not block forever on stalled peers.
	done := make(chan struct{})
	go func() {
		_ = p.conn.Close(code, reason)
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (p *wsPeer) IsOpen() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed
}

func (p *wsPeer) Caps() protocol.Capabilities {
	return p.caps
}

func (p *wsPeer) BufferedAmount() int64 {
	if p.writer == nil {
		return 0
	}
	return p.writer.BufferedBytes()
}

type wsHub struct {
	s *Server

	mu    sync.Mutex
	peers map[*wsPeer]struct{}
}

func newWSHub(s *Server) *wsHub {
	return &wsHub{
		s:     s,
		peers: make(map[*wsPeer]struct{}),
	}
}

func (h *wsHub) trackPeer(p *wsPeer) {
	h.mu.Lock()
	h.peers[p] = struct{}{}
	h.mu.Unlock()
}

func (h *wsHub) untrackPeer(p *wsPeer) {
	h.mu.Lock()
	delete(h.peers, p)
	h.mu.Unlock()
}

func (h *wsHub) CloseAllClients(code websocket.StatusCode, reason string) {
	h.mu.Lock()
	var clients []*wsPeer
	var agents []*wsPeer
	for p := range h.peers {
		if p.endpoint == "agent-ws" || p.endpoint == "agent-data-ws" {
			agents = append(agents, p)
		} else {
			clients = append(clients, p)
		}
	}
	h.peers = make(map[*wsPeer]struct{})
	h.mu.Unlock()

	// Close client sockets before agent tunnels so clients receive 1001 Going Away
	// instead of a cascading 1012 "Agent disconnected" frame.
	closeBatch := func(batch []*wsPeer) {
		var wg sync.WaitGroup
		for _, p := range batch {
			wg.Add(1)
			go func(peer *wsPeer) {
				defer wg.Done()
				peer.closeWithDeadline(code, reason, 2*time.Second)
			}(p)
		}
		wg.Wait()
	}
	closeBatch(clients)
	closeBatch(agents)
}

func (h *wsHub) RegisterRoutes(mux *http.ServeMux) {
	for _, prefix := range []string{"/api/terminal", "/api/admin/terminal"} {
		mux.HandleFunc(prefix+"/ws", h.makeUpgradeHandler("ws", true))
		mux.HandleFunc(prefix+"/agent-ws", h.makeUpgradeHandler("agent-ws", true))
		mux.HandleFunc(prefix+"/agent-data-ws", h.makeUpgradeHandler("agent-data-ws", false))
		mux.HandleFunc(prefix+"/exec-ws", h.makeUpgradeHandler("exec-ws", true))
		mux.HandleFunc(prefix+"/proxy-ws", h.makeUpgradeHandler("proxy-ws", false))
	}
}

func (h *wsHub) makeUpgradeHandler(endpoint string, deflate bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, status, retryAfter, reason := h.s.auth.AuthenticateWS(r)
		if !ok {
			if status == http.StatusTooManyRequests && retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			}
			log.Printf("[TerminalWS] Unauthorized WebSocket connection attempt rejected (%s)", RedactWSURLSecrets(r.URL.String()))
			http.Error(w, reason, status)
			return
		}

		conn, err := protocol.Accept(w, r, deflate)
		if err != nil {
			return
		}

		q := r.URL.Query()
		caps := protocol.NegotiateCapabilities(q)
		peer := newWSPeer(conn, caps, endpoint)
		h.trackPeer(peer)
		defer func() {
			h.untrackPeer(peer)
			_ = peer.Close(websocket.StatusNormalClosure, "")
		}()

		ctx := r.Context()
		switch endpoint {
		case "agent-ws":
			h.serveAgentWS(ctx, peer, r)
		case "agent-data-ws":
			h.s.proxyBridge.HandleAgentDataConnection(ctx, peer, r)
		case "exec-ws":
			h.serveExecWS(ctx, peer, r)
		case "proxy-ws":
			h.s.proxyBridge.HandleCLIConnection(ctx, peer, r)
		case "ws":
			h.serveBrowserWS(ctx, peer, r)
		}
	}
}

func (h *wsHub) serveAgentWS(ctx context.Context, peer *wsPeer, r *http.Request) {
	q := r.URL.Query()
	rawHostID := strings.TrimSpace(q.Get("hostId"))
	if rawHostID == "" {
		rawHostID = strings.TrimSpace(q.Get("id"))
	}
	if rawHostID == "" {
		rawHostID = fmt.Sprintf("agent-%d", time.Now().UnixMilli())
	}
	name := strings.TrimSpace(q.Get("name"))
	hostname := strings.TrimSpace(q.Get("hostname"))
	ip := ExtractClientIPWithHops(r, h.s.auth.trustProxy, h.s.auth.trustProxyHops)
	if ip == "unknown" || ip == "" {
		ip = strings.TrimSpace(q.Get("ip"))
	}
	platform := strings.TrimSpace(q.Get("platform"))
	machineID := strings.TrimSpace(q.Get("machineId"))
	if machineID == "" {
		machineID = rawHostID
	}
	versionStr := strings.TrimSpace(q.Get("version"))
	var startTimePtr *int64
	if rawST := strings.TrimSpace(q.Get("startTime")); rawST != "" {
		if st, err := strconv.ParseInt(rawST, 10, 64); err == nil && st > 0 {
			startTimePtr = &st
		}
	}

	meta := terminal.RegisterAgentOpts{
		HostID:    rawHostID,
		Name:      name,
		Hostname:  hostname,
		IP:        ip,
		Platform:  platform,
		MachineID: machineID,
		Version:   versionStr,
		StartTime: startTimePtr,
		AgentPeer: peer,
	}

	host, err := h.s.hm.RegisterAgent(meta)
	if err != nil {
		_ = peer.SendControl(ctx, map[string]any{
			"type":   "rejected",
			"reason": err.Error(),
			"code":   4009,
		}, rawHostID)
		_ = peer.Close(4009, err.Error())
		return
	}

	var proxySessionID string
	if peer.caps.ProxyDataChannels {
		var b [12]byte
		_, _ = rand.Read(b[:])
		proxySessionID = "pds-" + hex.EncodeToString(b[:])
	}
	h.s.proxyBridge.RegisterAgentSession(rawHostID, proxySessionID)

	regCaps := map[string]any{
		"binaryControl":  peer.caps.BinaryControl,
		"binaryFile":     peer.caps.BinaryFile,
		"framedTerminal": peer.caps.FramedTerminal,
		"maxProxyChunk":  peer.caps.MaxProxyChunk,
	}
	if peer.caps.ProxyDataChannels {
		regCaps["proxyDataChannels"] = true
	}
	regPayload := map[string]any{
		"type":            "registered",
		"hostId":          rawHostID,
		"name":            host.Name,
		"status":          "online",
		"protocolVersion": protocol.ProtocolVersion,
		"capabilities":    regCaps,
	}
	if proxySessionID != "" {
		regPayload["proxyDataSessionId"] = proxySessionID
		regPayload["recommendedDataChannels"] = 4
	}
	_ = peer.SendControl(ctx, regPayload, rawHostID)
	h.s.cronSvc.SyncOnConnect(rawHostID)

	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixMilli())
	var lastTouch int64

	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	go func() {
		ticker := time.NewTicker(agentHeartbeatIntervalDefault)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				idle := time.Since(time.UnixMilli(lastActivity.Load()))
				if idle > agentHeartbeatTimeoutDefault {
					_ = peer.Close(websocket.StatusGoingAway, "heartbeat timeout")
					return
				}
				if idle >= agentHeartbeatIntervalDefault {
					_ = peer.SendControl(hbCtx, map[string]any{"type": "ping"}, rawHostID)
				}
			}
		}
	}()

	defer func() {
		if h.s.hm.IsCurrentAgentPeer(rawHostID, peer) {
			h.s.execBridge.HandleAgentDisconnected(rawHostID)
			h.s.proxyBridge.HandleAgentDisconnected(rawHostID)
		}
		h.s.hm.UnregisterAgent(rawHostID, peer)
	}()

	dispatchControl := func(ctrl map[string]any) {
		if h.s.proxyBridge.HandleAgentControlMessage(rawHostID, ctrl) {
			return
		}
		typ, _ := ctrl["type"].(string)
		switch typ {
		case "ping":
			lastTouch = time.Now().UnixMilli()
			h.s.hm.TouchAgent(rawHostID, peer, &meta)
			_ = peer.SendControl(ctx, map[string]any{"type": "pong"}, rawHostID)
		case "pong":
			// activity timestamp updated on every incoming frame
		case "meta":
			var stPtr *int64
			if stF, ok := toFloat(ctrl["startTime"]); ok && stF > 0 {
				v := int64(stF)
				stPtr = &v
			} else {
				stPtr = startTimePtr
			}
			verStr, _ := ctrl["version"].(string)
			if verStr == "" {
				verStr = versionStr
			}
			mName, _ := ctrl["name"].(string)
			mHost, _ := ctrl["hostname"].(string)
			mIP, _ := ctrl["ip"].(string)
			mPlat, _ := ctrl["platform"].(string)
			if _, regErr := h.s.hm.RegisterAgent(terminal.RegisterAgentOpts{
				HostID:    rawHostID,
				Name:      mName,
				Hostname:  mHost,
				IP:        mIP,
				Platform:  mPlat,
				MachineID: machineID,
				Version:   verStr,
				StartTime: stPtr,
				AgentPeer: peer,
			}); regErr != nil {
				_ = peer.SendControl(ctx, map[string]any{"type": "rejected", "reason": regErr.Error(), "code": 4009}, rawHostID)
				_ = peer.Close(4009, regErr.Error())
			} else {
				h.s.cronSvc.SyncOnConnect(rawHostID)
			}
		case "file_rpc_res":
			h.s.hm.HandleAgentRPCResponse(ctrl)
		case "cmd_exec_res":
			h.s.hm.HandleAgentCmdRPCResponse(ctrl)
		case "cmd_task_finished":
			h.s.execSvc.HandleAgentTaskFinished(rawHostID, ctrl)
		case "cmd_stream_data", "cmd_stream_exit":
			taskID, _ := ctrl["taskId"].(string)
			if strings.HasPrefix(taskID, "pane-") {
				paneID := strings.TrimPrefix(taskID, "pane-")
				if typ == "cmd_stream_data" {
					if b64, _ := ctrl["data"].(string); b64 != "" {
						if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
							h.s.hm.HandleAgentPaneData(rawHostID, paneID, raw)
						}
					}
				} else {
					ec := 0
					if f, ok := toFloat(ctrl["exitCode"]); ok {
						ec = int(f)
					}
					h.s.hm.HandleAgentPaneExit(rawHostID, paneID, ec)
				}
				return
			}
			h.s.execBridge.HandleAgentStreamControl(rawHostID, ctrl)
		case "history_sync":
			hist, _ := ctrl["history"].(string)
			paneID, _ := ctrl["paneId"].(string)
			if paneID != "" && paneID != "main" {
				h.s.hm.HandleAgentPaneHistorySync(rawHostID, paneID, hist)
			} else {
				h.s.hm.HandleAgentHistorySync(rawHostID, hist)
			}
		case "cron_report":
			if recMap, ok := ctrl["record"].(map[string]any); ok {
				b, _ := json.Marshal(recMap)
				var rec terminal.CronExecutionRecord
				if err := json.Unmarshal(b, &rec); err == nil && rec.ExecutionID != "" {
					_ = h.s.cronSvc.RecordExecution(rawHostID, rec)
				}
			}
		case "reset":
			paneID, _ := ctrl["paneId"].(string)
			if paneID == "" {
				paneID = "main"
			}
			if sess := h.s.hm.GetSession(rawHostID, paneID); sess != nil {
				sess.Reset(true, false)
			}
		case "pane_exit":
			paneID, _ := ctrl["paneId"].(string)
			if paneID == "" {
				paneID = "split"
			}
			ec := 0
			if f, ok := toFloat(ctrl["exitCode"]); ok {
				ec = int(f)
			}
			h.s.hm.HandleAgentPaneExit(rawHostID, paneID, ec)
		}
	}

	for {
		isBinary, data, err := peer.ReadMessage(ctx)
		if err != nil {
			return
		}
		nowMs := time.Now().UnixMilli()
		lastActivity.Store(nowMs)
		if nowMs-lastTouch > 2000 {
			lastTouch = nowMs
			h.s.hm.TouchAgent(rawHostID, peer, &meta)
		}

		if isBinary && len(data) > 0 {
			tag := data[0]
			if tag == protocol.MsgControlJSON {
				if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
					dispatchControl(ctrl)
				}
				continue
			}
			if tag == protocol.MsgProxyHTTPResBody || tag == protocol.MsgProxyTCPData || tag == protocol.MsgProxyHTTPReqBody {
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					h.s.proxyBridge.HandleAgentBinaryFrame(rawHostID, pkt)
				}
				continue
			}
			if tag == protocol.MsgStreamOutput {
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					if strings.HasPrefix(pkt.ID, "pane-") {
						h.s.hm.HandleAgentPaneData(rawHostID, strings.TrimPrefix(pkt.ID, "pane-"), pkt.Payload)
					} else {
						h.s.execBridge.HandleAgentStreamBinary(rawHostID, data)
					}
				}
				continue
			}
			if tag == protocol.MsgTerminalRaw {
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					h.s.hm.HandleAgentPaneData(rawHostID, pkt.ID, pkt.Payload)
				}
				continue
			}
			if tag == protocol.MsgFileChunkRes {
				if pkt, ok := protocol.DecodeBinaryJSONBufferPacket(data); ok {
					payload := make(map[string]any, len(pkt.Meta)+1)
					for k, v := range pkt.Meta {
						payload[k] = v
					}
					payload["rawBuffer"] = pkt.RawData
					success := true
					if b, has := pkt.Meta["success"].(bool); has {
						success = b
					}
					h.s.hm.HandleAgentRPCResponse(map[string]any{
						"type":    "file_rpc_res",
						"reqId":   pkt.ID,
						"success": success,
						"data":    payload,
						"error":   pkt.Meta["error"],
					})
				}
				continue
			}
			if tag == protocol.MsgHistorySync {
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					if pkt.ID != "" && pkt.ID != rawHostID {
						h.s.hm.HandleAgentPaneHistorySync(rawHostID, pkt.ID, string(pkt.Payload))
					} else {
						h.s.hm.HandleAgentHistorySync(rawHostID, string(pkt.Payload))
					}
				}
				continue
			}
			if peer.caps.FramedTerminal {
				continue
			}
			h.s.hm.HandleAgentData(rawHostID, data)
			continue
		}

		msgStr := string(data)
		if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
			var ctrl map[string]any
			if err := json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &ctrl); err == nil && protocol.IsValidControlPayload(ctrl) {
				dispatchControl(ctrl)
				continue
			}
		}
		h.s.hm.HandleAgentData(rawHostID, data)
	}
}

func (h *wsHub) serveExecWS(ctx context.Context, peer *wsPeer, r *http.Request) {
	q := r.URL.Query()
	rawHostID := strings.TrimSpace(q.Get("hostId"))
	if rawHostID == "" {
		rawHostID = strings.TrimSpace(q.Get("id"))
	}
	sess := h.s.execBridge.NewCLISession(peer, rawHostID)
	if sess == nil {
		return
	}
	defer sess.Cleanup()

	for {
		isBinary, data, err := peer.ReadMessage(ctx)
		if err != nil {
			return
		}
		sess.HandleMessage(isBinary, data)
	}
}

func (h *wsHub) serveBrowserWS(ctx context.Context, peer *wsPeer, r *http.Request) {
	q := r.URL.Query()
	hostID := strings.TrimSpace(q.Get("hostId"))
	paneID := terminal.NormalizePaneID(q.Get("paneId"))

	if hostID == "" {
		_ = peer.SendText(ctx, "\r\n\x1b[33m[Host Offline] Host \"\" is offline or unavailable.\x1b[0m\r\n")
		_ = peer.Close(websocket.StatusPolicyViolation, "hostId query parameter is required")
		return
	}

	sess := h.s.hm.GetSession(hostID, paneID)
	if sess == nil {
		_ = peer.SendText(ctx, fmt.Sprintf("\r\n\x1b[33m[Host Offline] Host \"%s\" is offline or unavailable.\x1b[0m\r\n", hostID))
		_ = peer.Close(websocket.StatusPolicyViolation, "Host session unavailable")
		return
	}

	sess.Attach(peer)
	defer sess.Detach(peer)

	for {
		isBinary, data, err := peer.ReadMessage(ctx)
		if err != nil {
			return
		}

		var ctrl map[string]any
		if isBinary {
			if len(data) > 0 && data[0] == protocol.MsgControlJSON && (peer.caps.BinaryControl || peer.caps.FramedTerminal) {
				if decoded, ok := protocol.DecodeControlJSONPacket(data); ok {
					ctrl = decoded
				} else {
					continue
				}
			} else if len(data) > 0 && data[0] == protocol.MsgTerminalRaw && peer.caps.FramedTerminal {
				if dec, ok := protocol.DecodeBinaryPacket(data); ok {
					if len(dec.Payload) > 0 {
						sess.Write(dec.Payload)
					}
				}
				continue
			} else if peer.caps.BinaryControl || peer.caps.FramedTerminal {
				continue
			}
		}

		if ctrl == nil && !isBinary {
			msgStr := string(data)
			if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
				var parsed map[string]any
				if json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &parsed) == nil && protocol.IsValidControlPayload(parsed) {
					ctrl = parsed
				}
			}
		}

		if ctrl != nil {
			typ, _ := ctrl["type"].(string)
			switch typ {
			case "resize":
				colsF, hasC := toFloat(ctrl["cols"])
				rowsF, hasR := toFloat(ctrl["rows"])
				if hasC && hasR {
					cols := int(colsF)
					rows := int(rowsF)
					if cols < 10 {
						cols = 10
					} else if cols > 500 {
						cols = 500
					}
					if rows < 5 {
						rows = 5
					} else if rows > 200 {
						rows = 200
					}
					force, _ := ctrl["force"].(bool)
					sess.Resize(cols, rows, force)
				}
			case "reset":
				sess.Reset(true, true)
			case "pane_close":
				h.s.hm.DestroyPaneSession(hostID, paneID, true)
			case "ping":
				pongPayload := map[string]any{"type": "pong"}
				if peer.caps.FramedTerminal {
					pongPayload["framedTerminal"] = true
				}
				_ = peer.SendControl(ctx, pongPayload, hostID)
			}
			continue
		}

		if !isBinary || (!peer.caps.BinaryControl && !peer.caps.FramedTerminal) {
			sess.Write(data)
		}
	}
}
