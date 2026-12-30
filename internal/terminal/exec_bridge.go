package terminal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

type activeExecSession struct {
	taskID    string
	hostID    string
	cliPeer   PeerConn
	createdAt int64
}

type ExecBridge struct {
	hm *HostManager

	mu             sync.Mutex
	activeSessions map[string]*activeExecSession
	hostToTasks    map[string]map[string]struct{}
}

func NewExecBridge(hm *HostManager) *ExecBridge {
	return &ExecBridge{
		hm:             hm,
		activeSessions: make(map[string]*activeExecSession),
		hostToTasks:    make(map[string]map[string]struct{}),
	}
}

type ExecCLISession struct {
	bridge         *ExecBridge
	cliPeer        PeerConn
	rawHostID      string
	canonicalHost  string
	mu             sync.Mutex
	assignedTaskID string
}

func (eb *ExecBridge) NewCLISession(cliPeer PeerConn, rawHostID string) *ExecCLISession {
	canonicalID := eb.hm.ResolveCanonicalHostID(rawHostID)
	host := (*ManagedHost)(nil)
	if canonicalID != "" {
		host = eb.hm.GetHost(canonicalID)
	}
	if canonicalID == "" || host == nil || host.Status != "online" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = cliPeer.SendText(ctx, fmt.Sprintf("\r\n\x1b[33m[Host Offline] Host %q is offline or unavailable.\x1b[0m\r\n", rawHostID))
		cancel()
		_ = cliPeer.Close(1008, "Host is offline or unavailable")
		return nil
	}
	return &ExecCLISession{
		bridge:        eb,
		cliPeer:       cliPeer,
		rawHostID:     rawHostID,
		canonicalHost: canonicalID,
	}
}

func isExecWSControlType(t string) bool {
	switch t {
	case "exec_start", "resize", "exec_stdin_eof", "exec_kill", "ping":
		return true
	default:
		return false
	}
}

func (s *ExecCLISession) HandleMessage(isBinary bool, data []byte) {
	s.mu.Lock()
	taskID := s.assignedTaskID
	s.mu.Unlock()

	if isBinary && taskID != "" {
		s.bridge.sendStreamInputToAgent(s.canonicalHost, taskID, data)
		return
	}

	var control map[string]any
	if !isBinary {
		msgStr := string(data)
		var parsed map[string]any
		if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
			_ = json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &parsed)
		} else if strings.HasPrefix(msgStr, "{") {
			_ = json.Unmarshal(data, &parsed)
		}
		if parsed != nil {
			if t, _ := parsed["type"].(string); isExecWSControlType(t) {
				control = parsed
			}
		}
	}

	if control == nil {
		if taskID != "" {
			s.bridge.sendStreamInputToAgent(s.canonicalHost, taskID, data)
		}
		return
	}

	typ, _ := control["type"].(string)
	switch typ {
	case "ping":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.cliPeer.SendText(ctx, `{"type":"pong"}`)
		cancel()

	case "exec_start":
		s.mu.Lock()
		already := s.assignedTaskID != ""
		s.mu.Unlock()
		if already {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.cliPeer.SendText(ctx, `{"type":"exec_error","error":"Execution session already started on this connection"}`)
			cancel()
			return
		}

		cmdStr, _ := control["command"].(string)
		if strings.TrimSpace(cmdStr) == "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.cliPeer.SendText(ctx, `{"type":"exec_error","error":"Field \"command\" is required"}`)
			cancel()
			_ = s.cliPeer.Close(1008, "Invalid exec_start payload")
			return
		}

		agentPeer := s.bridge.hm.GetAgentPeer(s.canonicalHost)
		if agentPeer == nil || !agentPeer.IsOpen() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			errJSON, _ := json.Marshal(map[string]any{
				"type":  "exec_error",
				"error": fmt.Sprintf("Host %q is offline or unavailable", s.rawHostID),
				"code":  "EHOSTUNREACH",
			})
			_ = s.cliPeer.SendText(ctx, string(errJSON))
			_ = s.cliPeer.SendText(ctx, fmt.Sprintf("\r\n\x1b[33m[Host Offline] Host %q is offline or unavailable.\x1b[0m\r\n", s.rawHostID))
			cancel()
			_ = s.cliPeer.Close(1008, "Host is offline or unavailable")
			return
		}

		var b [4]byte
		_, _ = rand.Read(b[:])
		newTaskID := fmt.Sprintf("exec-%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))

		s.mu.Lock()
		s.assignedTaskID = newTaskID
		s.mu.Unlock()

		s.bridge.mu.Lock()
		s.bridge.activeSessions[newTaskID] = &activeExecSession{
			taskID:    newTaskID,
			hostID:    s.canonicalHost,
			cliPeer:   s.cliPeer,
			createdAt: time.Now().UnixMilli(),
		}
		if s.bridge.hostToTasks[s.canonicalHost] == nil {
			s.bridge.hostToTasks[s.canonicalHost] = make(map[string]struct{})
		}
		s.bridge.hostToTasks[s.canonicalHost][newTaskID] = struct{}{}
		s.bridge.mu.Unlock()

		tty := true
		if v, ok := control["tty"].(bool); ok {
			tty = v
		}
		interactive := true
		if v, ok := control["interactive"].(bool); ok {
			interactive = v
		}
		cols := 80
		if c, ok := control["cols"].(float64); ok && c > 0 {
			cols = int(c)
		}
		rows := 24
		if r, ok := control["rows"].(float64); ok && r > 0 {
			rows = int(r)
		}

		payload := map[string]any{
			"type":        "cmd_exec",
			"action":      "start_stream",
			"taskId":      newTaskID,
			"command":     cmdStr,
			"cwd":         control["cwd"],
			"env":         control["env"],
			"timeoutMs":   control["timeoutMs"],
			"tty":         tty,
			"interactive": interactive,
			"cols":        cols,
			"rows":        rows,
			"stdinEof":    true,
		}
		if err := s.bridge.hm.SendControlToAgent(s.canonicalHost, payload); err != nil {
			s.bridge.mu.Lock()
			delete(s.bridge.activeSessions, newTaskID)
			if set := s.bridge.hostToTasks[s.canonicalHost]; set != nil {
				delete(set, newTaskID)
				if len(set) == 0 {
					delete(s.bridge.hostToTasks, s.canonicalHost)
				}
			}
			s.bridge.mu.Unlock()
			s.mu.Lock()
			if s.assignedTaskID == newTaskID {
				s.assignedTaskID = ""
			}
			s.mu.Unlock()
			errJSON, _ := json.Marshal(map[string]any{
				"type":  "exec_error",
				"error": err.Error(),
				"code":  "ECONNRESET",
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.cliPeer.SendText(ctx, string(errJSON))
			cancel()
			return
		}

		startedJSON, _ := json.Marshal(map[string]any{
			"type":            "exec_started",
			"taskId":          newTaskID,
			"protocolVersion": protocol.ProtocolVersion,
			"capabilities": map[string]any{
				"stdinEof":      true,
				"binaryStdin":   true,
				"binaryControl": false,
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.cliPeer.SendText(ctx, string(startedJSON))
		cancel()

	case "resize":
		if taskID != "" {
			_ = s.bridge.hm.SendControlToAgent(s.canonicalHost, map[string]any{
				"type":   "cmd_stream_resize",
				"taskId": taskID,
				"cols":   control["cols"],
				"rows":   control["rows"],
			})
		}

	case "exec_stdin_eof":
		if taskID != "" {
			_ = s.bridge.hm.SendControlToAgent(s.canonicalHost, map[string]any{
				"type":   "cmd_stream_eof",
				"taskId": taskID,
			})
		}

	case "exec_kill":
		if taskID != "" {
			sig, _ := control["signal"].(string)
			if sig == "" {
				sig = "SIGTERM"
			}
			_ = s.bridge.hm.SendControlToAgent(s.canonicalHost, map[string]any{
				"type":   "cmd_stream_kill",
				"taskId": taskID,
				"signal": sig,
			})
		}
	}
}

func (s *ExecCLISession) Cleanup() {
	s.mu.Lock()
	taskID := s.assignedTaskID
	s.assignedTaskID = ""
	s.mu.Unlock()
	if taskID == "" {
		return
	}

	s.bridge.mu.Lock()
	_, active := s.bridge.activeSessions[taskID]
	if active {
		delete(s.bridge.activeSessions, taskID)
		if set := s.bridge.hostToTasks[s.canonicalHost]; set != nil {
			delete(set, taskID)
			if len(set) == 0 {
				delete(s.bridge.hostToTasks, s.canonicalHost)
			}
		}
	}
	s.bridge.mu.Unlock()

	if active {
		_ = s.bridge.hm.SendControlToAgent(s.canonicalHost, map[string]any{
			"type":   "cmd_stream_kill",
			"taskId": taskID,
			"signal": "SIGHUP",
		})
	}
}

func (eb *ExecBridge) HandleAgentStreamBinary(hostID string, raw []byte) {
	pkt, ok := protocol.DecodeBinaryPacket(raw)
	if !ok || pkt.MsgType != protocol.MsgStreamOutput {
		return
	}

	eb.mu.Lock()
	sess := eb.activeSessions[pkt.ID]
	eb.mu.Unlock()
	if sess == nil || sess.cliPeer == nil || !sess.cliPeer.IsOpen() {
		return
	}
	if sess.hostID != hostID {
		canonicalID := eb.hm.ResolveCanonicalHostID(hostID)
		if canonicalID == "" || sess.hostID != canonicalID {
			return
		}
	}
	_ = sess.cliPeer.SendBinary(context.Background(), pkt.Payload)
}

func (eb *ExecBridge) HandleAgentStreamControl(hostID string, msg map[string]any) {
	if msg == nil {
		return
	}
	taskID, _ := msg["taskId"].(string)
	typ, _ := msg["type"].(string)
	if taskID == "" {
		return
	}

	eb.mu.Lock()
	sess := eb.activeSessions[taskID]
	eb.mu.Unlock()
	if sess == nil || sess.cliPeer == nil || !sess.cliPeer.IsOpen() {
		return
	}
	if sess.hostID != hostID {
		canonicalID := eb.hm.ResolveCanonicalHostID(hostID)
		if canonicalID == "" || sess.hostID != canonicalID {
			return
		}
	}

	eb.mu.Lock()
	sess = eb.activeSessions[taskID]
	if sess == nil || sess.cliPeer == nil || !sess.cliPeer.IsOpen() {
		eb.mu.Unlock()
		return
	}
	if typ == "cmd_stream_exit" {
		delete(eb.activeSessions, taskID)
		if set := eb.hostToTasks[sess.hostID]; set != nil {
			delete(set, taskID)
			if len(set) == 0 {
				delete(eb.hostToTasks, sess.hostID)
			}
		}
	}
	eb.mu.Unlock()

	if typ == "cmd_stream_data" {
		if b64, _ := msg["data"].(string); b64 != "" {
			if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
				_ = sess.cliPeer.SendBinary(context.Background(), raw)
			}
		}
		return
	}

	if typ == "cmd_stream_exit" {
		exitCode := 0
		switch v := msg["exitCode"].(type) {
		case float64:
			exitCode = int(v)
		case int:
			exitCode = v
		}
		var sig any = nil
		if s, ok := msg["signal"].(string); ok && s != "" {
			sig = s
		}
		payload, _ := json.Marshal(map[string]any{
			"type":     "exec_exit",
			"exitCode": exitCode,
			"signal":   sig,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = sess.cliPeer.SendText(ctx, string(payload))
		cancel()
		if gc, ok := sess.cliPeer.(interface {
			CloseGraceful(websocket.StatusCode, string, time.Duration) error
		}); ok {
			_ = gc.CloseGraceful(websocket.StatusNormalClosure, "Process exited", 2*time.Second)
		} else {
			_ = sess.cliPeer.Close(websocket.StatusNormalClosure, "Process exited")
		}
	}
}

func (eb *ExecBridge) HandleAgentDisconnected(hostID string) {
	canonicalID := eb.hm.ResolveCanonicalHostID(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	keys := []string{hostID}
	if canonicalID != hostID {
		keys = append(keys, canonicalID)
	}

	var toClose []*activeExecSession
	eb.mu.Lock()
	for _, k := range keys {
		set := eb.hostToTasks[k]
		if set == nil {
			continue
		}
		for taskID := range set {
			if sess, ok := eb.activeSessions[taskID]; ok {
				delete(eb.activeSessions, taskID)
				toClose = append(toClose, sess)
			}
		}
		delete(eb.hostToTasks, k)
	}
	eb.mu.Unlock()

	for _, sess := range toClose {
		if sess.cliPeer != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = sess.cliPeer.SendText(ctx, "\r\n\x1b[31m[Agent Disconnected] Remote host lost connection.\x1b[0m\r\n")
			cancel()
			_ = sess.cliPeer.Close(1012, "Agent disconnected")
		}
	}
}

func (eb *ExecBridge) sendStreamInputToAgent(hostID, taskID string, buf []byte) {
	peer := eb.hm.GetAgentPeer(hostID)
	if peer == nil || !peer.IsOpen() {
		return
	}
	pkt, err := protocol.EncodeBinaryPacket(protocol.MsgStreamInput, taskID, buf)
	if err != nil {
		return
	}
	_ = peer.SendBinary(context.Background(), pkt)
}
