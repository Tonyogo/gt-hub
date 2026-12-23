package agent

import (
	"sync"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

type managedPane struct {
	paneID    string
	proc      PtyProcess
	batcher   *StreamBatcher
	history   *HistoryBuffer
	cols      int
	rows      int
	isClosing bool
}

type SecondaryPanePtyManager struct {
	mu                 sync.Mutex
	panes              map[string]*managedPane
	shell              string
	cwd                string
	env                map[string]string
	maxScrollbackBytes int
	sendBinary         func([]byte)
	sendControl        func(map[string]any)
}

func NewSecondaryPanePtyManager(shell, cwd string, env map[string]string, maxScrollbackBytes int, sendBinary func([]byte), sendControl func(map[string]any)) *SecondaryPanePtyManager {
	if maxScrollbackBytes <= 0 {
		maxScrollbackBytes = DefaultMaxHistoryBytes
	}
	return &SecondaryPanePtyManager{
		panes:              map[string]*managedPane{},
		shell:              shell,
		cwd:                cwd,
		env:                env,
		maxScrollbackBytes: maxScrollbackBytes,
		sendBinary:         sendBinary,
		sendControl:        sendControl,
	}
}

func (m *SecondaryPanePtyManager) HasPane(paneID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.panes[paneID]
	return ok
}

func (m *SecondaryPanePtyManager) getOrCreatePaneLocked(paneID string, cols, rows int) *managedPane {
	if p, ok := m.panes[paneID]; ok {
		return p
	}
	return m.spawnPaneLocked(paneID, cols, rows)
}

func (m *SecondaryPanePtyManager) spawnPaneLocked(paneID string, initialCols, initialRows int) *managedPane {
	if existing, ok := m.panes[paneID]; ok {
		return existing
	}

	cols, rows := ClampTermSize(initialCols, initialRows)
	sh := DefaultShell(m.shell)
	cwd := ResolveWorkingDir(m.cwd)

	envMap := map[string]string{
		"TERM_PROGRAM": "gemini-proxy-agent",
	}
	for k, v := range m.env {
		envMap[k] = v
	}

	history := NewHistoryBuffer(m.maxScrollbackBytes, false, DefaultMaxHistoryLines)
	pane := &managedPane{
		paneID:  paneID,
		history: history,
		cols:    cols,
		rows:    rows,
	}

	pane.batcher = NewStreamBatcher(func(batch []byte) {
		history.Push(batch)
		if m.sendBinary != nil {
			if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgTerminalRaw, protocol.ClampPacketID(paneID), batch); err == nil {
				m.sendBinary(pkt)
			}
		}
	}, 8*time.Millisecond, 64*1024, 4096)

	proc, _, err := SpawnPTY(SpawnOptions{
		Command: sh,
		Shell:   sh,
		Cwd:     cwd,
		Env:     buildTaskEnv(envMap),
		Cols:    cols,
		Rows:    rows,
		TTY:     true,
	})
	if err != nil {
		m.panes[paneID] = pane
		return pane
	}
	pane.proc = proc
	m.panes[paneID] = pane

	go m.pumpPane(pane)
	return pane
}

func (m *SecondaryPanePtyManager) pumpPane(pane *managedPane) {
	buf := make([]byte, 32*1024)
	for {
		n, err := pane.proc.Read(buf)
		if n > 0 {
			pane.batcher.Push(buf[:n])
		}
		if err != nil {
			break
		}
	}
	code, _ := pane.proc.Wait()
	pane.batcher.Close()

	m.mu.Lock()
	wasClosing := pane.isClosing
	if m.panes[pane.paneID] == pane {
		delete(m.panes, pane.paneID)
	}
	m.mu.Unlock()

	pane.history.Reset()
	if !wasClosing && m.sendControl != nil {
		m.sendControl(map[string]any{
			"type":     "pane_exit",
			"paneId":   pane.paneID,
			"exitCode": code,
		})
	}
}

func (m *SecondaryPanePtyManager) Write(paneID string, data []byte) {
	m.mu.Lock()
	pane := m.getOrCreatePaneLocked(paneID, 80, 24)
	proc := pane.proc
	m.mu.Unlock()
	if proc != nil {
		_, _ = proc.Write(data)
	}
}

func (m *SecondaryPanePtyManager) Resize(paneID string, cols, rows int) {
	validCols, validRows := ClampTermSize(cols, rows)
	m.mu.Lock()
	pane, exists := m.panes[paneID]
	if !exists {
		m.spawnPaneLocked(paneID, validCols, validRows)
		m.mu.Unlock()
		return
	}
	if pane.cols == validCols && pane.rows == validRows {
		m.mu.Unlock()
		return
	}
	pane.cols = validCols
	pane.rows = validRows
	proc := pane.proc
	m.mu.Unlock()
	if proc != nil {
		_ = proc.Resize(validCols, validRows)
	}
}

func (m *SecondaryPanePtyManager) Reset(paneID string) {
	m.mu.Lock()
	cols, rows := 80, 24
	if existing, ok := m.panes[paneID]; ok {
		cols = existing.cols
		rows = existing.rows
	}
	m.mu.Unlock()
	m.ClosePane(paneID)

	m.mu.Lock()
	m.spawnPaneLocked(paneID, cols, rows)
	m.mu.Unlock()
}

func (m *SecondaryPanePtyManager) SendHistorySync(paneID string, replyIfEmpty bool) bool {
	m.mu.Lock()
	pane := m.getOrCreatePaneLocked(paneID, 80, 24)
	m.mu.Unlock()
	if pane == nil {
		return false
	}
	histBuf := pane.history.Bytes()
	if len(histBuf) == 0 {
		if replyIfEmpty && m.sendControl != nil {
			m.sendControl(map[string]any{
				"type":    "history_sync",
				"paneId":  paneID,
				"history": "",
			})
		}
		return true
	}
	if m.sendBinary != nil {
		if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgHistorySync, protocol.ClampPacketID(paneID), histBuf); err == nil {
			m.sendBinary(pkt)
			return true
		}
	}
	return false
}

func (m *SecondaryPanePtyManager) SendAllHistorySync() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.panes))
	for id, pane := range m.panes {
		if pane.history.Size() > 0 {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()

	for _, id := range ids {
		m.SendHistorySync(id, false)
	}
}

func (m *SecondaryPanePtyManager) ClosePane(paneID string) {
	m.mu.Lock()
	pane, ok := m.panes[paneID]
	if !ok {
		m.mu.Unlock()
		return
	}
	pane.isClosing = true
	delete(m.panes, paneID)
	m.mu.Unlock()

	if pane.batcher != nil {
		pane.batcher.Close()
	}
	if pane.proc != nil {
		_ = pane.proc.Kill("SIGTERM")
	}
	pane.history.Reset()
	if m.sendControl != nil {
		m.sendControl(map[string]any{
			"type":     "pane_exit",
			"paneId":   paneID,
			"exitCode": 0,
		})
	}
}

func (m *SecondaryPanePtyManager) CloseAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.panes))
	for id := range m.panes {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.ClosePane(id)
	}
}
