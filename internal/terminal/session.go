package terminal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/agent"
	"github.com/Tonyogo/gt-hub/internal/protocol"
)

const (
	sessionIdleEvictionTimeout = 10 * time.Minute
	sessionHistoryChunkSize    = 64 * 1024
	sessionMaxPendingInput     = 4 * 1024
	slowClientBufferedLimit    = 2 * 1024 * 1024
)

type PeerConn interface {
	SendControl(ctx context.Context, payload map[string]any, id string) error
	SendBinary(ctx context.Context, payload []byte) error
	SendText(ctx context.Context, text string) error
	Close(code websocket.StatusCode, reason string) error
	IsOpen() bool
	Caps() protocol.Capabilities
	BufferedAmount() int64
}

// WaitingPeerConn is optionally implemented by PeerConn implementations backed by
// protocol.AsyncWriter (such as server.wsPeer) to provide zero-copy ownership transfer
// and event-driven backpressure without polling sleeps.
//
// Ownership contract matches protocol.AsyncWriter: when nil is returned, release
// (if non-nil) is invoked exactly once by the peer; when an error is returned,
// release is NOT invoked and remains the caller's responsibility.
type WaitingPeerConn interface {
	PeerConn
	SendBinaryOwned(ctx context.Context, payload []byte, release func()) error
	SendBinaryWaitOwned(ctx context.Context, payload []byte, reserveBytes int64, release func()) error
}

var (
	terminalQueryRe = regexp.MustCompile(`\x1b(?:\](?:4|10|11|12);\?(?:\x1b\\|\x07)|\[[>?=]?(?:0)?c|\[\??6n|\[\??\d+\$p|\[>0?q|\[(?:14|18|19|20|21)t)`)
	decModeRe       = regexp.MustCompile(`\x1b\[\?([0-9;]+)([hl])|\x1bc`)
	altEnterRe      = regexp.MustCompile(`\x1b\[\?(?:[0-9;]*;)?(?:1049|1047|47)(?:;[0-9;]*)?h`)
	csiTailRe       = regexp.MustCompile(`^\[[0-9;:?<>! "'*]*$`)
)

func hasTrailingIncompleteAnsi(text string) bool {
	if text == "" {
		return false
	}
	searchStart := len(text) - 64
	if searchStart < 0 {
		searchStart = 0
	}
	lastEsc := strings.LastIndexByte(text, 0x1b)
	if lastEsc == -1 || lastEsc < searchStart {
		return false
	}
	rem := text[lastEsc:]
	if len(rem) == 1 {
		return true
	}
	if rem[1] == '[' {
		return csiTailRe.MatchString(rem[1:])
	}
	if rem[1] == ']' {
		return !strings.Contains(rem, "\x07") && !strings.Contains(rem, "\x1b\\")
	}
	return false
}

func FindSafeAnsiSplitIndex(text string, maxBytes int) int {
	if len(text) <= maxBytes {
		return len(text)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	if cut == 0 {
		cut = maxBytes
	}
	candidate := text[:cut]
	if hasTrailingIncompleteAnsi(candidate) {
		if lastEsc := strings.LastIndexByte(candidate, 0x1b); lastEsc > 0 {
			cut = lastEsc
		}
	}
	if cut <= 0 {
		return maxBytes
	}
	return cut
}

func StripTerminalQuerySequences(stream string) string {
	if stream == "" {
		return ""
	}
	stripped := terminalQueryRe.ReplaceAllString(stream, "")
	if stripped == "" {
		return ""
	}

	inAlt := false
	activeMouseOrFocus := map[string]bool{}
	matches := decModeRe.FindAllStringSubmatch(stripped, -1)
	for _, m := range matches {
		if m[0] == "\x1bc" {
			inAlt = false
			activeMouseOrFocus = map[string]bool{}
			continue
		}
		params := strings.Split(m[1], ";")
		action := m[2]
		for _, p := range params {
			switch p {
			case "47", "1047", "1049":
				inAlt = action == "h"
			case "9", "1000", "1002", "1003", "1004", "1006", "1016":
				if action == "h" {
					activeMouseOrFocus[p] = true
				} else {
					delete(activeMouseOrFocus, p)
				}
			}
		}
	}

	if !inAlt && len(activeMouseOrFocus) > 0 {
		stripped += "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l"
	}

	return "\x1b[0m\x1b[?25h" + stripped
}

type TerminalSession struct {
	HostID string
	PaneID string

	mu                      sync.Mutex
	utf8Carry               []byte
	agentPeer               PeerConn
	activeSockets           map[PeerConn]struct{}
	replayedSockets         map[PeerConn]bool
	fragmentReplayedSockets map[PeerConn]bool
	history                 *agent.HistoryBuffer
	historyGen              uint64
	sanitizedHist           string
	sanitizedHistValid      bool
	sanitizedHistGen        uint64
	broadcastBatcher        *agent.StreamBatcher
	currentCols             int
	currentRows             int
	pendingAttachRefresh    bool
	nudgeTimer              *time.Timer
	idleEvictionTimer       *time.Timer
	pendingHistorySyncTimer *time.Timer
	pendingInputBuffer      [][]byte
	pendingInputBytes       int
	streamStarted           bool
	historyNeedsAgentSync   bool
	hasReceivedHistorySync  bool
}

func NewTerminalSession(hostID string, agentPeer PeerConn, paneID string) *TerminalSession {
	if paneID == "" {
		paneID = "main"
	}
	s := &TerminalSession{
		HostID:                  hostID,
		PaneID:                  paneID,
		agentPeer:               agentPeer,
		activeSockets:           make(map[PeerConn]struct{}),
		replayedSockets:         make(map[PeerConn]bool),
		fragmentReplayedSockets: make(map[PeerConn]bool),
		history:                 agent.NewHistoryBuffer(agent.DefaultMaxHistoryBytes, false, agent.DefaultMaxHistoryLines),
	}
	s.broadcastBatcher = agent.NewStreamBatcher(func(batch []byte) {
		s.broadcastToClients(batch)
	}, 1*time.Millisecond, 64*1024, 4096)
	return s
}

func utf8ValidPrefixLen(b []byte) int {
	n := len(b)
	for i := 1; i <= 3 && i <= n; i++ {
		if utf8.RuneStart(b[n-i]) {
			if !utf8.FullRune(b[n-i:]) {
				return n - i
			}
			return n
		}
	}
	return n
}

func peerUsesBinaryTerminal(ws PeerConn) bool {
	if ws == nil {
		return false
	}
	c := ws.Caps()
	return c.BinaryControl && c.FramedTerminal
}

func (s *TerminalSession) broadcastToClients(batch []byte) {
	if len(batch) == 0 {
		return
	}
	s.mu.Lock()
	framedPeers := make([]PeerConn, 0, len(s.activeSockets))
	textPeers := make([]PeerConn, 0, len(s.activeSockets))
	var dead []PeerConn
	for ws := range s.activeSockets {
		if ws == nil || !ws.IsOpen() {
			dead = append(dead, ws)
			continue
		}
		if ws.BufferedAmount() > slowClientBufferedLimit {
			continue
		}
		if peerUsesBinaryTerminal(ws) {
			framedPeers = append(framedPeers, ws)
		} else {
			textPeers = append(textPeers, ws)
		}
	}
	for _, d := range dead {
		delete(s.activeSockets, d)
		delete(s.replayedSockets, d)
		delete(s.fragmentReplayedSockets, d)
	}

	var textData []byte
	if len(textPeers) > 0 {
		if len(s.utf8Carry) > 0 {
			textData = make([]byte, len(s.utf8Carry)+len(batch))
			copy(textData, s.utf8Carry)
			copy(textData[len(s.utf8Carry):], batch)
			s.utf8Carry = nil
		} else {
			textData = batch
		}
		validEnd := utf8ValidPrefixLen(textData)
		if validEnd < len(textData) {
			s.utf8Carry = append([]byte(nil), textData[validEnd:]...)
			textData = textData[:validEnd]
		}
	} else {
		s.utf8Carry = nil
	}
	paneID := s.PaneID
	s.mu.Unlock()

	if len(framedPeers) == 0 && len(textData) == 0 {
		return
	}

	var failed []PeerConn
	if len(framedPeers) > 0 {
		if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, protocol.ClampPacketID(paneID), batch); err == nil {
			for _, ws := range framedPeers {
				if err := ws.SendBinary(context.Background(), pkt); err != nil {
					failed = append(failed, ws)
				}
			}
		}
	}
	if len(textPeers) > 0 && len(textData) > 0 {
		txt := string(textData)
		for _, ws := range textPeers {
			if err := ws.SendText(context.Background(), txt); err != nil {
				failed = append(failed, ws)
			}
		}
	}
	if len(failed) > 0 {
		s.mu.Lock()
		for _, ws := range failed {
			delete(s.activeSockets, ws)
			delete(s.replayedSockets, ws)
			delete(s.fragmentReplayedSockets, ws)
		}
		s.mu.Unlock()
	}
}

func (s *TerminalSession) StreamTaskID() string {
	return "pane-" + s.PaneID
}

func (s *TerminalSession) AgentPeer() PeerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agentPeer
}

func (s *TerminalSession) ensurePaneStreamStarted(cols, rows int) {
	s.mu.Lock()
	if s.PaneID == "main" || s.streamStarted || s.agentPeer == nil || !s.agentPeer.IsOpen() {
		s.mu.Unlock()
		return
	}
	s.streamStarted = true
	if cols > 0 && s.currentCols == 0 {
		s.currentCols = cols
	}
	if rows > 0 && s.currentRows == 0 {
		s.currentRows = rows
	}
	useCols := cols
	if useCols <= 0 {
		useCols = s.currentCols
	}
	if useCols <= 0 {
		useCols = 80
	}
	useRows := rows
	if useRows <= 0 {
		useRows = s.currentRows
	}
	if useRows <= 0 {
		useRows = 24
	}
	peer := s.agentPeer
	taskID := s.StreamTaskID()
	hostID := s.HostID
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = peer.SendControl(ctx, map[string]any{
		"type":        "cmd_exec",
		"action":      "start_stream",
		"taskId":      taskID,
		"command":     `unset TMUX TMUX_PANE STY WINDOW TERM_SESSION_ID GOOGLE_BASHRC_SOURCED; exec "${SHELL:-/bin/sh}" -l`,
		"env":         map[string]string{"TMUX": "", "TMUX_PANE": "", "STY": "", "WINDOW": "", "TERM_SESSION_ID": ""},
		"tty":         true,
		"interactive": true,
		"cols":        useCols,
		"rows":        useRows,
	}, hostID)
}

func (s *TerminalSession) UpdateAgentPeer(agentPeer PeerConn) {
	s.mu.Lock()
	if s.agentPeer == agentPeer {
		pending := s.pendingInputBuffer
		s.pendingInputBuffer = nil
		s.pendingInputBytes = 0
		isOpen := s.agentPeer != nil && s.agentPeer.IsOpen()
		s.mu.Unlock()
		if isOpen && len(pending) > 0 {
			for _, item := range pending {
				s.sendInputToAgent(item)
			}
		}
		return
	}

	if s.nudgeTimer != nil {
		s.nudgeTimer.Stop()
		s.nudgeTimer = nil
	}
	prevCols := s.currentCols
	prevRows := s.currentRows
	s.agentPeer = agentPeer
	s.currentCols = 0
	s.currentRows = 0
	s.streamStarted = false
	hasClients := len(s.activeSockets) > 0
	isOpen := agentPeer != nil && agentPeer.IsOpen()
	pending := s.pendingInputBuffer
	if isOpen {
		s.pendingInputBuffer = nil
		s.pendingInputBytes = 0
	} else {
		pending = nil
	}
	s.mu.Unlock()

	if isOpen {
		if hasClients && prevCols > 0 && prevRows > 0 {
			s.Resize(prevCols, prevRows, false)
		} else if hasClients && s.PaneID != "main" {
			c, r := prevCols, prevRows
			if c <= 0 {
				c = 80
			}
			if r <= 0 {
				r = 24
			}
			s.ensurePaneStreamStarted(c, r)
		}
		for _, item := range pending {
			s.sendInputToAgent(item)
		}
	}
}

func (s *TerminalSession) sendHistoryChunks(ws PeerConn, sanitized string) {
	if sanitized == "" {
		return
	}
	binaryMode := peerUsesBinaryTerminal(ws)
	paneID := protocol.ClampPacketID(s.PaneID)
	sendChunk := func(chunk string) {
		if binaryMode {
			if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, paneID, []byte(chunk)); err == nil {
				_ = ws.SendBinary(context.Background(), pkt)
			}
			return
		}
		_ = ws.SendText(context.Background(), chunk)
	}
	if len(sanitized) <= sessionHistoryChunkSize {
		sendChunk(sanitized)
		return
	}
	offset := 0
	for offset < len(sanitized) {
		rem := len(sanitized) - offset
		if rem <= sessionHistoryChunkSize {
			sendChunk(sanitized[offset:])
			break
		}
		windowSlice := sanitized[offset : offset+sessionHistoryChunkSize]
		step := FindSafeAnsiSplitIndex(windowSlice, sessionHistoryChunkSize)
		if step <= 0 {
			step = sessionHistoryChunkSize
		}
		sendChunk(sanitized[offset : offset+step])
		offset += step
	}
}

func (s *TerminalSession) sanitizedHistoryWithUnlock() string {
	if s.sanitizedHistValid && s.sanitizedHistGen == s.historyGen {
		sanitized := s.sanitizedHist
		s.mu.Unlock()
		return sanitized
	}
	gen := s.historyGen
	rawHist := s.history.Bytes()
	s.mu.Unlock()

	if len(rawHist) == 0 {
		return ""
	}
	sanitized := StripTerminalQuerySequences(string(rawHist))
	s.mu.Lock()
	if s.historyGen == gen {
		s.sanitizedHist = sanitized
		s.sanitizedHistGen = gen
		s.sanitizedHistValid = true
	}
	s.mu.Unlock()
	return sanitized
}

func (s *TerminalSession) requestAgentHistorySync() {
	s.mu.Lock()
	peer := s.agentPeer
	paneID := s.PaneID
	hostID := s.HostID
	streamStarted := s.streamStarted
	needsSync := s.historyNeedsAgentSync
	hasPendingTimer := s.pendingHistorySyncTimer != nil
	if peer == nil || !peer.IsOpen() {
		s.mu.Unlock()
		return
	}
	if needsSync && !hasPendingTimer {
		s.pendingHistorySyncTimer = time.AfterFunc(1500*time.Millisecond, func() {
			s.mu.Lock()
			s.pendingHistorySyncTimer = nil
			if !s.historyNeedsAgentSync {
				s.mu.Unlock()
				return
			}
			s.historyNeedsAgentSync = false
			var targets []PeerConn
			if s.history.Size() > 0 {
				for ws := range s.activeSockets {
					if ws != nil && ws.IsOpen() && !s.replayedSockets[ws] {
						targets = append(targets, ws)
						s.replayedSockets[ws] = true
					}
				}
			}
			if len(targets) > 0 {
				fallbackSanitized := s.sanitizedHistoryWithUnlock()
				if fallbackSanitized != "" {
					for _, ws := range targets {
						s.sendHistoryChunks(ws, fallbackSanitized)
					}
				}
				return
			}
			s.mu.Unlock()
		})
	}
	s.mu.Unlock()

	if paneID == "main" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = peer.SendControl(ctx, map[string]any{"type": "history_req"}, hostID)
		cancel()
	} else if streamStarted {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = peer.SendControl(ctx, map[string]any{"type": "history_req", "paneId": paneID}, hostID)
		cancel()
	} else {
		s.ensurePaneStreamStarted(0, 0)
	}
}

func (s *TerminalSession) Attach(ws PeerConn) {
	if ws == nil {
		return
	}
	s.mu.Lock()
	for client := range s.activeSockets {
		if client == nil || !client.IsOpen() {
			delete(s.activeSockets, client)
			delete(s.replayedSockets, client)
			delete(s.fragmentReplayedSockets, client)
		}
	}
	s.activeSockets[ws] = struct{}{}
	if s.idleEvictionTimer != nil {
		s.idleEvictionTimer.Stop()
		s.idleEvictionTimer = nil
	}
	if s.currentCols > 0 && s.currentRows > 0 && (s.history.Size() > 0 || s.historyNeedsAgentSync) {
		s.pendingAttachRefresh = true
	}

	histSize := s.history.Size()
	needsSync := s.historyNeedsAgentSync
	hasSync := s.hasReceivedHistorySync
	agentOpen := s.agentPeer != nil && s.agentPeer.IsOpen()
	isOpen := ws.IsOpen()
	if !needsSync && histSize > 0 && isOpen {
		s.replayedSockets[ws] = true
		if !hasSync {
			s.fragmentReplayedSockets[ws] = true
		}
		if sanitized := s.sanitizedHistoryWithUnlock(); sanitized != "" {
			s.sendHistoryChunks(ws, sanitized)
		}
		return
	}
	if needsSync && agentOpen {
		s.mu.Unlock()
		s.requestAgentHistorySync()
		return
	}
	if histSize == 0 && agentOpen {
		s.mu.Unlock()
		s.requestAgentHistorySync()
		return
	}
	if needsSync && histSize > 0 && isOpen {
		s.replayedSockets[ws] = true
		if sanitized := s.sanitizedHistoryWithUnlock(); sanitized != "" {
			s.sendHistoryChunks(ws, sanitized)
		}
		return
	}
	s.mu.Unlock()
}

func (s *TerminalSession) Detach(ws PeerConn) {
	s.mu.Lock()
	delete(s.activeSockets, ws)
	delete(s.replayedSockets, ws)
	delete(s.fragmentReplayedSockets, ws)
	empty := len(s.activeSockets) == 0
	if empty && s.idleEvictionTimer == nil {
		s.idleEvictionTimer = time.AfterFunc(sessionIdleEvictionTimeout, func() {
			s.mu.Lock()
			s.idleEvictionTimer = nil
			if len(s.activeSockets) == 0 && (s.history.Size() > 0 || s.hasReceivedHistorySync) {
				s.history.Reset()
				s.historyGen++
				s.sanitizedHist = ""
				s.sanitizedHistValid = false
				s.historyNeedsAgentSync = true
			}
			s.mu.Unlock()
		})
	}
	s.mu.Unlock()
}

func (s *TerminalSession) sendInputToAgent(data []byte) {
	s.mu.Lock()
	peer := s.agentPeer
	paneID := s.PaneID
	hostID := s.HostID
	taskID := s.StreamTaskID()
	s.mu.Unlock()

	if peer == nil || !peer.IsOpen() {
		return
	}
	caps := peer.Caps()
	ctx := context.Background()

	if paneID == "main" {
		if caps.FramedTerminal {
			if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, "main", data); err == nil {
				_ = peer.SendBinary(ctx, pkt)
			}
		} else {
			_ = peer.SendText(ctx, string(data))
		}
		return
	}

	s.ensurePaneStreamStarted(0, 0)
	if caps.FramedTerminal {
		if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgStreamInput, taskID, data); err == nil {
			_ = peer.SendBinary(ctx, pkt)
		}
	} else {
		_ = peer.SendControl(ctx, map[string]any{
			"type":   "cmd_stream_input",
			"taskId": taskID,
			"data":   base64.StdEncoding.EncodeToString(data),
		}, hostID)
	}
}

func (s *TerminalSession) Write(data []byte) {
	if s.PaneID != "main" {
		s.ensurePaneStreamStarted(0, 0)
	}
	s.mu.Lock()
	peer := s.agentPeer
	if peer != nil && peer.IsOpen() {
		s.mu.Unlock()
		s.sendInputToAgent(data)
		return
	}
	copied := append([]byte(nil), data...)
	s.pendingInputBuffer = append(s.pendingInputBuffer, copied)
	s.pendingInputBytes += len(copied)
	for s.pendingInputBytes > sessionMaxPendingInput && len(s.pendingInputBuffer) > 0 {
		head := s.pendingInputBuffer[0]
		s.pendingInputBuffer = s.pendingInputBuffer[1:]
		s.pendingInputBytes -= len(head)
	}
	s.mu.Unlock()
}

func (s *TerminalSession) Resize(cols, rows int, force bool) {
	if cols <= 0 || rows <= 0 {
		return
	}
	s.mu.Lock()
	isSame := s.currentCols == cols && s.currentRows == rows
	if isSame && !force && !s.pendingAttachRefresh {
		s.mu.Unlock()
		return
	}
	shouldNudge := isSame && (force || s.pendingAttachRefresh)
	s.pendingAttachRefresh = false
	if s.nudgeTimer != nil {
		s.nudgeTimer.Stop()
		s.nudgeTimer = nil
	}
	s.currentCols = cols
	s.currentRows = rows
	peer := s.agentPeer
	paneID := s.PaneID
	hostID := s.HostID
	taskID := s.StreamTaskID()
	s.mu.Unlock()

	if peer == nil || !peer.IsOpen() {
		return
	}

	if paneID == "main" {
		if shouldNudge {
			nudgeCols := cols - 1
			if cols <= 10 {
				nudgeCols = cols + 1
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = peer.SendControl(ctx, map[string]any{"type": "resize", "cols": nudgeCols, "rows": rows}, hostID)
			cancel()

			s.mu.Lock()
			s.nudgeTimer = time.AfterFunc(60*time.Millisecond, func() {
				s.mu.Lock()
				s.nudgeTimer = nil
				curPeer := s.agentPeer
				curCols, curRows := s.currentCols, s.currentRows
				s.mu.Unlock()
				if curPeer != nil && curPeer.IsOpen() {
					c2, can2 := context.WithTimeout(context.Background(), 5*time.Second)
					_ = curPeer.SendControl(c2, map[string]any{"type": "resize", "cols": curCols, "rows": curRows}, hostID)
					can2()
				}
			})
			s.mu.Unlock()
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = peer.SendControl(ctx, map[string]any{"type": "resize", "cols": cols, "rows": rows}, hostID)
			cancel()
		}
		return
	}

	s.ensurePaneStreamStarted(cols, rows)
	if shouldNudge {
		nudgeCols := cols - 1
		if cols <= 10 {
			nudgeCols = cols + 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = peer.SendControl(ctx, map[string]any{"type": "cmd_stream_resize", "taskId": taskID, "cols": nudgeCols, "rows": rows}, hostID)
		cancel()

		s.mu.Lock()
		s.nudgeTimer = time.AfterFunc(60*time.Millisecond, func() {
			s.mu.Lock()
			s.nudgeTimer = nil
			curPeer := s.agentPeer
			curCols, curRows := s.currentCols, s.currentRows
			s.mu.Unlock()
			if curPeer != nil && curPeer.IsOpen() {
				c2, can2 := context.WithTimeout(context.Background(), 5*time.Second)
				_ = curPeer.SendControl(c2, map[string]any{"type": "cmd_stream_resize", "taskId": taskID, "cols": curCols, "rows": curRows}, hostID)
				can2()
			}
		})
		s.mu.Unlock()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = peer.SendControl(ctx, map[string]any{"type": "cmd_stream_resize", "taskId": taskID, "cols": cols, "rows": rows}, hostID)
		cancel()
	}
}

func (s *TerminalSession) HandleHistorySync(raw string) {
	s.mu.Lock()
	if s.pendingHistorySyncTimer != nil {
		s.pendingHistorySyncTimer.Stop()
		s.pendingHistorySyncTimer = nil
	}
	wasNeedingSync := s.historyNeedsAgentSync
	wasFirstSync := !s.hasReceivedHistorySync
	s.historyNeedsAgentSync = false

	if raw == "" {
		var fallbackTargets []PeerConn
		if wasNeedingSync && s.history.Size() > 0 {
			for ws := range s.activeSockets {
				if ws != nil && ws.IsOpen() && !s.replayedSockets[ws] {
					fallbackTargets = append(fallbackTargets, ws)
					s.replayedSockets[ws] = true
				}
			}
		}
		if len(fallbackTargets) > 0 {
			if sanitized := s.sanitizedHistoryWithUnlock(); sanitized != "" {
				for _, ws := range fallbackTargets {
					s.sendHistoryChunks(ws, sanitized)
				}
			}
			return
		}
		s.mu.Unlock()
		return
	}

	s.hasReceivedHistorySync = true
	sanitized := StripTerminalQuerySequences(raw)
	s.history.Reset()
	s.history.Push([]byte(sanitized))
	s.historyGen++
	s.sanitizedHist = ""
	s.sanitizedHistValid = false
	hasAltScreenEnter := altEnterRe.MatchString(sanitized)

	var targets []PeerConn
	for ws := range s.activeSockets {
		if ws == nil || !ws.IsOpen() {
			continue
		}
		needsReplay := !s.replayedSockets[ws] || (wasFirstSync && hasAltScreenEnter && s.fragmentReplayedSockets[ws])
		if needsReplay {
			targets = append(targets, ws)
			s.replayedSockets[ws] = true
			delete(s.fragmentReplayedSockets, ws)
		}
	}
	s.mu.Unlock()

	for _, ws := range targets {
		s.sendHistoryChunks(ws, sanitized)
	}
}

func (s *TerminalSession) NotifyAgentDisconnected() {
	s.mu.Lock()
	peers := make([]PeerConn, 0, len(s.activeSockets))
	for ws := range s.activeSockets {
		peers = append(peers, ws)
	}
	s.activeSockets = make(map[PeerConn]struct{})
	s.replayedSockets = make(map[PeerConn]bool)
	s.fragmentReplayedSockets = make(map[PeerConn]bool)
	hostID := s.HostID
	paneID := s.PaneID
	s.mu.Unlock()

	payload := map[string]any{"type": "agent_offline", "hostId": hostID, "paneId": paneID}
	for _, ws := range peers {
		if ws == nil {
			continue
		}
		if ws.IsOpen() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = ws.SendControl(ctx, payload, hostID)
			cancel()
		}
		_ = ws.Close(1012, "Agent disconnected")
	}
}

func (s *TerminalSession) NotifyPaneExited(exitCode int) {
	s.mu.Lock()
	peers := make([]PeerConn, 0, len(s.activeSockets))
	for ws := range s.activeSockets {
		if ws != nil && ws.IsOpen() {
			peers = append(peers, ws)
		}
	}
	if s.pendingHistorySyncTimer != nil {
		s.pendingHistorySyncTimer.Stop()
		s.pendingHistorySyncTimer = nil
	}
	s.historyNeedsAgentSync = false
	s.hasReceivedHistorySync = false
	s.history.Reset()
	s.historyGen++
	s.sanitizedHist = ""
	s.sanitizedHistValid = false
	paneID := s.PaneID
	hostID := s.HostID
	s.mu.Unlock()

	s.broadcastBatcher.Flush()

	payload := map[string]any{"type": "pane_exit", "paneId": paneID, "exitCode": exitCode}
	for _, ws := range peers {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = ws.SendControl(ctx, payload, hostID)
		cancel()
	}
}

func (s *TerminalSession) Reset(notifyClients, resetAgentPty bool) {
	s.mu.Lock()
	if s.idleEvictionTimer != nil {
		s.idleEvictionTimer.Stop()
		s.idleEvictionTimer = nil
	}
	if s.pendingHistorySyncTimer != nil {
		s.pendingHistorySyncTimer.Stop()
		s.pendingHistorySyncTimer = nil
	}
	if s.nudgeTimer != nil {
		s.nudgeTimer.Stop()
		s.nudgeTimer = nil
	}
	s.mu.Unlock()

	s.broadcastBatcher.Flush()

	s.mu.Lock()
	s.history.Reset()
	s.historyGen++
	s.sanitizedHist = ""
	s.sanitizedHistValid = false
	s.historyNeedsAgentSync = false
	s.hasReceivedHistorySync = false
	s.replayedSockets = make(map[PeerConn]bool)
	s.fragmentReplayedSockets = make(map[PeerConn]bool)
	s.pendingInputBuffer = nil
	s.pendingInputBytes = 0
	prevCols := s.currentCols
	prevRows := s.currentRows
	s.currentCols = 0
	s.currentRows = 0
	peer := s.agentPeer
	paneID := s.PaneID
	hostID := s.HostID
	taskID := s.StreamTaskID()
	if !resetAgentPty && paneID != "main" {
		s.streamStarted = false
	}
	var clients []PeerConn
	if notifyClients {
		for ws := range s.activeSockets {
			if ws != nil && ws.IsOpen() {
				clients = append(clients, ws)
			}
		}
	}
	s.mu.Unlock()

	if resetAgentPty && peer != nil && peer.IsOpen() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if paneID == "main" {
			_ = peer.SendControl(ctx, map[string]any{"type": "reset"}, hostID)
		} else {
			_ = peer.SendControl(ctx, map[string]any{
				"type":   "cmd_stream_kill",
				"taskId": taskID,
				"signal": "SIGTERM",
			}, hostID)
			s.mu.Lock()
			s.streamStarted = false
			s.mu.Unlock()
			c, r := prevCols, prevRows
			if c <= 0 {
				c = 80
			}
			if r <= 0 {
				r = 24
			}
			s.ensurePaneStreamStarted(c, r)
		}
		cancel()
	}

	for _, ws := range clients {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = ws.SendControl(ctx, map[string]any{"type": "reset"}, hostID)
		if peerUsesBinaryTerminal(ws) {
			if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, protocol.ClampPacketID(paneID), []byte("\x1b[2J\x1b[H\x1b[3J")); err == nil {
				_ = ws.SendBinary(ctx, pkt)
			}
		} else {
			_ = ws.SendText(ctx, "\x1b[2J\x1b[H\x1b[3J")
		}
		cancel()
	}
}

func (s *TerminalSession) Destroy() {
	s.mu.Lock()
	if s.idleEvictionTimer != nil {
		s.idleEvictionTimer.Stop()
		s.idleEvictionTimer = nil
	}
	if s.pendingHistorySyncTimer != nil {
		s.pendingHistorySyncTimer.Stop()
		s.pendingHistorySyncTimer = nil
	}
	if s.nudgeTimer != nil {
		s.nudgeTimer.Stop()
		s.nudgeTimer = nil
	}
	s.mu.Unlock()

	s.broadcastBatcher.Close()

	s.mu.Lock()
	s.activeSockets = make(map[PeerConn]struct{})
	s.replayedSockets = make(map[PeerConn]bool)
	s.fragmentReplayedSockets = make(map[PeerConn]bool)
	s.history.Reset()
	s.historyGen++
	s.sanitizedHist = ""
	s.sanitizedHistValid = false
	s.historyNeedsAgentSync = false
	s.hasReceivedHistorySync = false
	s.pendingInputBuffer = nil
	s.pendingInputBytes = 0
	s.agentPeer = nil
	s.currentCols = 0
	s.currentRows = 0
	s.streamStarted = false
	s.mu.Unlock()
}

func (s *TerminalSession) HandleData(data []byte) {
	if len(data) == 0 {
		return
	}
	if len(data) >= 5 && string(data[:5]) == protocol.WSPrefixJSON {
		var parsed map[string]any
		if json.Unmarshal(data[5:], &parsed) == nil && protocol.IsValidControlPayload(parsed) {
			return
		}
	}
	s.mu.Lock()
	s.history.Push(data)
	s.historyGen++
	s.sanitizedHist = ""
	s.sanitizedHistValid = false
	s.mu.Unlock()
	s.broadcastBatcher.Push(data)
}

func (s *TerminalSession) GetHistory() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.history.Bytes())
}
