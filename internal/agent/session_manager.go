package agent

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

type StreamStartOpts struct {
	TaskID      string
	Command     string
	Cwd         string
	Env         map[string]string
	Cols        int
	Rows        int
	TimeoutMs   int
	TTY         bool
	Interactive bool
	StdinEOF    bool
	ForcePipe   bool
}

type streamSession struct {
	taskID       string
	proc         PtyProcess
	isPTY        bool
	batcher      *StreamBatcher
	history      *HistoryBuffer
	timeoutTimer *time.Timer
	mu           sync.Mutex
	superseded   bool
	exitEmitted  bool
}

type StreamSessionManager struct {
	mu                 sync.Mutex
	sessions           map[string]*streamSession
	sendBinary         func([]byte)
	sendControl        func(map[string]any)
	maxScrollbackBytes int
}

func NewStreamSessionManager(sendBinary func([]byte), sendControl func(map[string]any), maxScrollbackBytes int) *StreamSessionManager {
	if maxScrollbackBytes <= 0 {
		maxScrollbackBytes = DefaultMaxHistoryBytes
	}
	return &StreamSessionManager{
		sessions:           map[string]*streamSession{},
		sendBinary:         sendBinary,
		sendControl:        sendControl,
		maxScrollbackBytes: maxScrollbackBytes,
	}
}

func (m *StreamSessionManager) HasSession(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.sessions[taskID]
	return ok
}

func (m *StreamSessionManager) SendHistorySync(taskID, paneID string, replyIfEmpty bool) bool {
	m.mu.Lock()
	sess := m.sessions[taskID]
	m.mu.Unlock()
	if sess == nil || sess.history == nil {
		return false
	}

	targetPaneID := paneID
	if targetPaneID == "" {
		if strings.HasPrefix(taskID, "pane-") {
			targetPaneID = strings.TrimPrefix(taskID, "pane-")
		} else {
			targetPaneID = taskID
		}
	}

	histBuf := sess.history.Bytes()
	if len(histBuf) == 0 {
		if replyIfEmpty && m.sendControl != nil {
			m.sendControl(map[string]any{
				"type":    "history_sync",
				"paneId":  targetPaneID,
				"history": "",
			})
		}
		return true
	}

	if m.sendBinary != nil {
		if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgHistorySync, protocol.ClampPacketID(targetPaneID), histBuf); err == nil {
			m.sendBinary(pkt)
			return true
		}
	}
	return false
}

func (m *StreamSessionManager) SendAllPaneHistorySync() {
	m.mu.Lock()
	var paneIDs []string
	for id, sess := range m.sessions {
		if strings.HasPrefix(id, "pane-") && sess.history != nil && sess.history.Size() > 0 {
			paneIDs = append(paneIDs, id)
		}
	}
	m.mu.Unlock()

	for _, id := range paneIDs {
		m.SendHistorySync(id, strings.TrimPrefix(id, "pane-"), false)
	}
}

func (m *StreamSessionManager) StartStream(opts StreamStartOpts) error {
	workingDir := ResolveWorkingDir(opts.Cwd)
	if opts.Cwd != "" {
		if _, err := os.Stat(workingDir); err != nil {
			errMsg := fmt.Sprintf("\r\n\x1b[31m[Error] Working directory does not exist: %s\x1b[0m\r\n", workingDir)
			if m.sendControl != nil {
				m.sendControl(map[string]any{
					"type":   "cmd_stream_data",
					"taskId": opts.TaskID,
					"data":   base64.StdEncoding.EncodeToString([]byte(errMsg)),
				})
				m.sendControl(map[string]any{
					"type":     "cmd_stream_exit",
					"taskId":   opts.TaskID,
					"exitCode": 1,
					"signal":   nil,
				})
			}
			return err
		}
	}

	m.mu.Lock()
	var old *streamSession
	if existing, ok := m.sessions[opts.TaskID]; ok {
		old = existing
		delete(m.sessions, opts.TaskID)
	}
	m.mu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.superseded = true
		if old.timeoutTimer != nil {
			old.timeoutTimer.Stop()
			old.timeoutTimer = nil
		}
		old.mu.Unlock()
		if old.batcher != nil {
			old.batcher.Close()
		}
		_ = old.proc.Kill("SIGTERM")
	}

	isPaneStream := strings.HasPrefix(opts.TaskID, "pane-")
	var paneHistory *HistoryBuffer
	if isPaneStream {
		paneHistory = NewHistoryBuffer(m.maxScrollbackBytes, false, DefaultMaxHistoryLines)
	}

	immediate := 4096
	if !opts.TTY && !isPaneStream {
		immediate = 0
	}
	batcher := NewStreamBatcher(func(batch []byte) {
		if paneHistory != nil {
			paneHistory.Push(batch)
		}
		if m.sendBinary != nil {
			if pkt, err := protocol.EncodeBinaryPacket(protocol.MsgStreamOutput, protocol.ClampPacketID(opts.TaskID), batch); err == nil {
				m.sendBinary(pkt)
			}
		}
	}, 8*time.Millisecond, 64*1024, immediate)

	spawnOpts := SpawnOptions{
		Command:        opts.Command,
		Shell:          DefaultShell(""),
		Cwd:            workingDir,
		Env:            buildTaskEnv(opts.Env),
		Cols:           opts.Cols,
		Rows:           opts.Rows,
		TTY:            opts.TTY,
		RawBinaryStdin: !opts.TTY && opts.StdinEOF,
	}

	var proc PtyProcess
	var driverLabel string
	var err error
	if opts.TTY && !opts.ForcePipe {
		proc, driverLabel, err = SpawnPTY(spawnOpts)
	} else {
		proc, err = SpawnPipe(spawnOpts)
		driverLabel = "pipe"
	}
	if err != nil {
		batcher.Close()
		if m.sendControl != nil {
			m.sendControl(map[string]any{
				"type":     "cmd_stream_exit",
				"taskId":   opts.TaskID,
				"exitCode": 1,
				"signal":   nil,
			})
		}
		return err
	}

	sess := &streamSession{
		taskID:  opts.TaskID,
		proc:    proc,
		isPTY:   driverLabel == "pty" || driverLabel == "conpty",
		batcher: batcher,
		history: paneHistory,
	}

	m.mu.Lock()
	m.sessions[opts.TaskID] = sess
	m.mu.Unlock()

	if opts.TimeoutMs > 0 {
		timer := time.AfterFunc(time.Duration(opts.TimeoutMs)*time.Millisecond, func() {
			m.Kill(opts.TaskID, "SIGTERM")
		})
		sess.mu.Lock()
		if sess.superseded || sess.exitEmitted {
			timer.Stop()
		} else {
			sess.timeoutTimer = timer
		}
		sess.mu.Unlock()
	}

	go m.pumpSession(sess)
	return nil
}

func (m *StreamSessionManager) pumpSession(sess *streamSession) {
	buf := make([]byte, 32*1024)
	for {
		n, err := sess.proc.Read(buf)
		if n > 0 {
			sess.batcher.Push(buf[:n])
		}
		if err != nil {
			break
		}
	}
	code, _ := sess.proc.Wait()

	sess.mu.Lock()
	superseded := sess.superseded
	alreadyEmitted := sess.exitEmitted
	if !superseded && !alreadyEmitted {
		sess.exitEmitted = true
	}
	if sess.timeoutTimer != nil {
		sess.timeoutTimer.Stop()
		sess.timeoutTimer = nil
	}
	sess.mu.Unlock()

	if superseded || alreadyEmitted {
		return
	}

	sess.batcher.Close()
	if sess.history != nil {
		sess.history.Reset()
	}

	m.mu.Lock()
	if m.sessions[sess.taskID] == sess {
		delete(m.sessions, sess.taskID)
	}
	m.mu.Unlock()

	if m.sendControl != nil {
		m.sendControl(map[string]any{
			"type":     "cmd_stream_exit",
			"taskId":   sess.taskID,
			"exitCode": code,
			"signal":   nil,
		})
	}
}

func (m *StreamSessionManager) WriteInput(taskID string, data []byte) {
	m.mu.Lock()
	sess := m.sessions[taskID]
	m.mu.Unlock()
	if sess == nil || sess.proc == nil {
		return
	}
	_, _ = sess.proc.Write(data)
}

func (m *StreamSessionManager) Resize(taskID string, cols, rows int) {
	m.mu.Lock()
	sess := m.sessions[taskID]
	m.mu.Unlock()
	if sess == nil || sess.proc == nil {
		return
	}
	_ = sess.proc.Resize(cols, rows)
}

func (m *StreamSessionManager) SendEOF(taskID string) {
	m.mu.Lock()
	sess := m.sessions[taskID]
	m.mu.Unlock()
	if sess == nil || sess.proc == nil {
		return
	}
	_ = sess.proc.CloseStdin()
}

func (m *StreamSessionManager) Kill(taskID, signal string) {
	m.mu.Lock()
	sess := m.sessions[taskID]
	if sess != nil {
		delete(m.sessions, taskID)
	}
	m.mu.Unlock()
	if sess == nil {
		return
	}
	sess.mu.Lock()
	if sess.timeoutTimer != nil {
		sess.timeoutTimer.Stop()
		sess.timeoutTimer = nil
	}
	sess.mu.Unlock()
	if sess.batcher != nil {
		sess.batcher.Close()
	}
	if sess.history != nil {
		sess.history.Reset()
	}
	if sess.proc != nil {
		_ = sess.proc.Kill(signal)
	}
}

func (m *StreamSessionManager) CloseAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Kill(id, "SIGTERM")
	}
}
