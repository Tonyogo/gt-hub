package agent

import (
	"maps"
	"strings"
	"sync"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

// SecondaryPanePtyManager is a thin compatibility facade backed by StreamSessionManager.
// Callers should prefer StreamSessionManager directly using "pane-" prefixed task IDs.
type SecondaryPanePtyManager struct {
	mu                 sync.Mutex
	closedPanes        map[string]bool
	shell              string
	cwd                string
	env                map[string]string
	maxScrollbackBytes int
	sendControl        func(map[string]any)
	streamMgr          *StreamSessionManager
}

func NewSecondaryPanePtyManager(shell, cwd string, env map[string]string, maxScrollbackBytes int, sendBinary func([]byte), sendControl func(map[string]any)) *SecondaryPanePtyManager {
	if maxScrollbackBytes <= 0 {
		maxScrollbackBytes = DefaultMaxHistoryBytes
	}
	m := &SecondaryPanePtyManager{
		closedPanes:        map[string]bool{},
		shell:              shell,
		cwd:                cwd,
		env:                maps.Clone(env),
		maxScrollbackBytes: maxScrollbackBytes,
		sendControl:        sendControl,
	}

	wrappedSendBinary := func(pkt []byte) {
		if sendBinary == nil {
			return
		}
		if dec, ok := protocol.DecodeBinaryPacket(pkt); ok && dec.MsgType == protocol.MsgStreamOutput && strings.HasPrefix(dec.ID, "pane-") {
			paneID := strings.TrimPrefix(dec.ID, "pane-")
			if reEnc, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, protocol.ClampPacketID(paneID), dec.Payload); err == nil {
				sendBinary(reEnc)
			}
			return
		}
		sendBinary(pkt)
	}

	wrappedSendControl := func(ctrl map[string]any) {
		if ctrl["type"] == "cmd_stream_exit" {
			taskID, _ := ctrl["taskId"].(string)
			if strings.HasPrefix(taskID, "pane-") {
				paneID := strings.TrimPrefix(taskID, "pane-")
				m.mu.Lock()
				suppressed := m.closedPanes[paneID]
				if suppressed {
					delete(m.closedPanes, paneID)
				}
				m.mu.Unlock()
				if suppressed || sendControl == nil {
					return
				}
				sendControl(map[string]any{
					"type":     "pane_exit",
					"paneId":   paneID,
					"exitCode": ctrl["exitCode"],
				})
				return
			}
		}
		if sendControl != nil {
			sendControl(ctrl)
		}
	}

	m.streamMgr = NewStreamSessionManager(wrappedSendBinary, wrappedSendControl, maxScrollbackBytes)
	return m
}

func (m *SecondaryPanePtyManager) HasPane(paneID string) bool {
	return m.streamMgr.HasSession("pane-" + paneID)
}

func (m *SecondaryPanePtyManager) ensurePane(paneID string, cols, rows int) {
	streamID := "pane-" + paneID
	if m.streamMgr.HasSession(streamID) {
		return
	}
	m.mu.Lock()
	delete(m.closedPanes, paneID)
	m.mu.Unlock()

	validCols, validRows := ClampTermSize(cols, rows)
	sh := DefaultShell(m.shell)
	envMap := map[string]string{
		"TERM_PROGRAM": "gemini-proxy-agent",
	}
	maps.Copy(envMap, m.env)

	m.streamMgr.StartStreamAsync(StreamStartOpts{
		TaskID:      streamID,
		Command:     sh,
		Cwd:         m.cwd,
		Env:         envMap,
		Cols:        validCols,
		Rows:        validRows,
		TTY:         true,
		Interactive: true,
	})
}

func (m *SecondaryPanePtyManager) Write(paneID string, data []byte) {
	m.ensurePane(paneID, 80, 24)
	m.streamMgr.WriteInput("pane-"+paneID, data)
}

func (m *SecondaryPanePtyManager) Resize(paneID string, cols, rows int) {
	validCols, validRows := ClampTermSize(cols, rows)
	streamID := "pane-" + paneID
	if !m.streamMgr.HasSession(streamID) {
		m.ensurePane(paneID, validCols, validRows)
		return
	}
	m.streamMgr.Resize(streamID, validCols, validRows)
}

func (m *SecondaryPanePtyManager) Reset(paneID string) {
	m.ClosePane(paneID)
	m.ensurePane(paneID, 80, 24)
}

func (m *SecondaryPanePtyManager) SendHistorySync(paneID string, replyIfEmpty bool) bool {
	streamID := "pane-" + paneID
	if !m.streamMgr.HasSession(streamID) {
		m.ensurePane(paneID, 80, 24)
	}
	return m.streamMgr.SendHistorySync(streamID, paneID, replyIfEmpty)
}

func (m *SecondaryPanePtyManager) SendAllHistorySync() {
	m.streamMgr.SendAllPaneHistorySync()
}

func (m *SecondaryPanePtyManager) ClosePane(paneID string) {
	streamID := "pane-" + paneID
	if !m.streamMgr.HasSession(streamID) {
		return
	}
	m.mu.Lock()
	m.closedPanes[paneID] = true
	m.mu.Unlock()

	m.streamMgr.Kill(streamID, "SIGTERM")
	if m.sendControl != nil {
		m.sendControl(map[string]any{
			"type":     "pane_exit",
			"paneId":   paneID,
			"exitCode": 0,
		})
	}
}

func (m *SecondaryPanePtyManager) CloseAll() {
	m.streamMgr.CloseAll()
}
