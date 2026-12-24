package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/version"
)

type DaemonStatus struct {
	Running           bool   `json:"running,omitempty"`
	Stale             bool   `json:"stale,omitempty"`
	PID               int    `json:"pid"`
	Name              string `json:"name,omitempty"`
	ID                string `json:"id,omitempty"`
	Server            string `json:"server,omitempty"`
	StartTime         string `json:"startTime,omitempty"`
	LogFile           string `json:"logFile,omitempty"`
	Version           string `json:"version,omitempty"`
	ConnectionState   string `json:"connectionState,omitempty"`
	ReconnectAttempts int    `json:"reconnectAttempts,omitempty"`
	LastError         string `json:"lastError,omitempty"`
	LastConnectedAt   string `json:"lastConnectedAt,omitempty"`
}

type DaemonManager struct {
	store *config.Store
}

func NewDaemonManager(store *config.Store) *DaemonManager {
	if store == nil {
		store = config.DefaultStore()
	}
	return &DaemonManager{store: store}
}

func (m *DaemonManager) StatusFile() string {
	return filepath.Join(m.store.ConfigDir(), "agent.json")
}

func (m *DaemonManager) LogFile() string {
	return filepath.Join(m.store.ConfigDir(), "agent.log")
}

func (m *DaemonManager) RotateLogIfNeeded(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = 10 * 1024 * 1024
	}
	logFile := m.LogFile()
	st, err := os.Stat(logFile)
	if err != nil || st.Size() < maxBytes {
		return
	}
	backup := logFile + ".1"
	_ = os.Remove(backup)
	_ = os.Rename(logFile, backup)
}

func (m *DaemonManager) withStatusLock(fn func() error) error {
	file := m.StatusFile()
	dir := filepath.Dir(file)
	_ = os.MkdirAll(dir, 0o700)

	lockFile := file + ".lock"
	const maxWait = 500 * time.Millisecond
	const staleAge = 2 * time.Second

	start := time.Now()
	var lockF *os.File
	acquired := false
	for time.Since(start) < maxWait {
		f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			lockF = f
			acquired = true
			break
		}
		if os.IsExist(err) {
			if st, sErr := os.Stat(lockFile); sErr == nil && time.Since(st.ModTime()) > staleAge {
				_ = os.Remove(lockFile)
				continue
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		break
	}

	defer func() {
		if lockF != nil {
			_ = lockF.Close()
		}
		if acquired {
			_ = os.Remove(lockFile)
		}
	}()

	return fn()
}

func (m *DaemonManager) writeStatusAtomicUnlocked(rawMap map[string]any) error {
	file := m.StatusFile()
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rawMap, "", "  ")
	if err != nil {
		return err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	tmp := fmt.Sprintf("%s.%d.%s.tmp", file, os.Getpid(), hex.EncodeToString(rnd[:]))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(tmp, 0o600)
		_ = os.Chmod(dir, 0o700)
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		if err2 := os.WriteFile(file, data, 0o600); err2 != nil {
			return err2
		}
		if runtime.GOOS != "windows" {
			_ = os.Chmod(file, 0o600)
		}
	}
	return nil
}

func (m *DaemonManager) readRawStatusUnlocked() map[string]any {
	raw, err := os.ReadFile(m.StatusFile())
	if err != nil {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return parsed
}

func (m *DaemonManager) GetStatus() DaemonStatus {
	raw, err := os.ReadFile(m.StatusFile())
	if err != nil {
		return DaemonStatus{Running: false}
	}
	var st DaemonStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return DaemonStatus{Running: false}
	}
	alive := IsPIDAlive(st.PID)
	st.Running = alive
	st.Stale = !alive
	return st
}

func (m *DaemonManager) SaveStatus(st DaemonStatus) error {
	st.Running = false
	st.Stale = false
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err != nil {
		return err
	}
	delete(asMap, "running")
	delete(asMap, "stale")
	return m.withStatusLock(func() error {
		return m.writeStatusAtomicUnlocked(asMap)
	})
}

func (m *DaemonManager) UpdateStatusForPID(pid int, patch map[string]any) bool {
	if pid <= 0 {
		return false
	}
	updated := false
	_ = m.withStatusLock(func() error {
		cur := m.readRawStatusUnlocked()
		if cur == nil {
			return nil
		}
		curPID, ok := int64Val(cur, "pid")
		if !ok || int(curPID) != pid || !IsPIDAlive(int(curPID)) {
			return nil
		}
		for k, v := range patch {
			if v == nil {
				delete(cur, k)
			} else {
				cur[k] = v
			}
		}
		if err := m.writeStatusAtomicUnlocked(cur); err == nil {
			updated = true
		}
		return nil
	})
	return updated
}

func (m *DaemonManager) ClearStatusForPID(pid int) bool {
	if pid <= 0 {
		return false
	}
	cleared := false
	_ = m.withStatusLock(func() error {
		cur := m.readRawStatusUnlocked()
		if cur == nil {
			return nil
		}
		curPID, ok := int64Val(cur, "pid")
		if !ok || int(curPID) != pid {
			return nil
		}
		if err := os.Remove(m.StatusFile()); err == nil || os.IsNotExist(err) {
			cleared = true
		}
		return nil
	})
	return cleared
}

func (m *DaemonManager) EnsureStatusForPID(pid int, fallback DaemonStatus) bool {
	if pid <= 0 {
		return false
	}
	okOut := false
	_ = m.withStatusLock(func() error {
		cur := m.readRawStatusUnlocked()
		if cur != nil {
			if curPID, ok := int64Val(cur, "pid"); ok {
				if int(curPID) == pid {
					okOut = true
					return nil
				}
				if int(curPID) > 0 && IsPIDAlive(int(curPID)) {
					return nil
				}
			}
		}
		fallback.PID = pid
		raw, err := json.Marshal(fallback)
		if err != nil {
			return err
		}
		var asMap map[string]any
		_ = json.Unmarshal(raw, &asMap)
		delete(asMap, "running")
		delete(asMap, "stale")
		if err := m.writeStatusAtomicUnlocked(asMap); err == nil {
			okOut = true
		}
		return nil
	})
	return okOut
}

func (m *DaemonManager) ClearStatus() {
	_ = m.withStatusLock(func() error {
		_ = os.Remove(m.StatusFile())
		return nil
	})
}

func TerminatePID(pid int, timeout time.Duration) bool {
	if !IsPIDAlive(pid) {
		return true
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	_ = KillProcessTree(pid, "SIGTERM")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !IsPIDAlive(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = KillProcessTree(pid, "SIGKILL")
	return false
}

func (m *DaemonManager) Stop() (string, error) {
	cur := m.GetStatus()
	if !cur.Running {
		m.ClearStatus()
		return "Agent daemon is not running.", nil
	}
	pid := cur.PID
	clean := TerminatePID(pid, 3*time.Second)
	m.ClearStatusForPID(pid)
	if clean {
		return fmt.Sprintf("Agent daemon (PID: %d) stopped successfully.", pid), nil
	}
	return fmt.Sprintf("Agent daemon (PID: %d) forcibly terminated.", pid), nil
}

func (m *DaemonManager) PrintStatus(w io.Writer) {
	cur := m.GetStatus()
	if !cur.Running {
		fmt.Fprintln(w, "No background agent running.")
		return
	}
	fmt.Fprintln(w, "Status     : Running")
	if cur.ConnectionState != "" {
		connDetail := cur.ConnectionState
		if cur.ConnectionState == "reconnecting" && cur.ReconnectAttempts > 0 {
			connDetail = fmt.Sprintf("%s (attempt #%d)", cur.ConnectionState, cur.ReconnectAttempts)
		}
		fmt.Fprintf(w, "Connection : %s\n", connDetail)
		if cur.LastError != "" {
			fmt.Fprintf(w, "Last Error : %s\n", cur.LastError)
		}
	}
	fmt.Fprintf(w, "PID        : %d\n", cur.PID)
	cliVer := version.Get().Version
	if cur.Version != "" {
		suffix := ""
		if cur.Version != cliVer {
			suffix = fmt.Sprintf(" (Outdated, current CLI is %s)", cliVer)
		}
		fmt.Fprintf(w, "Version    : %s%s\n", cur.Version, suffix)
	} else {
		fmt.Fprintf(w, "Version    : legacy (Outdated, current CLI is %s)\n", cliVer)
	}
	fmt.Fprintf(w, "Agent Name : %s\n", cur.Name)
	fmt.Fprintf(w, "Target Hub : %s\n", cur.Server)
	if cur.StartTime != "" {
		fmt.Fprintf(w, "Started    : %s\n", cur.StartTime)
	}
	logFile := cur.LogFile
	if logFile == "" {
		logFile = m.LogFile()
	}
	fmt.Fprintf(w, "Log File   : %s\n", logFile)
}

func (m *DaemonManager) TailLogs(ctx context.Context, w io.Writer, lines int, follow bool) error {
	if lines <= 0 {
		lines = 50
	}
	logFile := m.LogFile()
	raw, err := os.ReadFile(logFile)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(w, "No agent daemon log file found.")
			return nil
		}
		return err
	}
	content := string(raw)
	allLines := strings.Split(content, "\n")
	if len(allLines) > 0 && allLines[len(allLines)-1] == "" {
		allLines = allLines[:len(allLines)-1]
	}
	start := 0
	if len(allLines) > lines {
		start = len(allLines) - lines
	}
	slice := allLines[start:]
	if len(slice) > 0 {
		fmt.Fprintln(w, strings.Join(slice, "\n"))
	}

	if !follow {
		return nil
	}

	var offset int64
	if st, err := os.Stat(logFile); err == nil {
		offset = st.Size()
	}

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			st, err := os.Stat(logFile)
			if err != nil {
				continue
			}
			newSize := st.Size()
			if newSize < offset {
				offset = 0
			}
			if newSize > offset {
				f, err := os.Open(logFile)
				if err != nil {
					continue
				}
				if _, err := f.Seek(offset, io.SeekStart); err == nil {
					n, _ := io.CopyN(w, f, newSize-offset)
					offset += n
				}
				_ = f.Close()
			}
		}
	}
}

func upsertEnv(base []string, overrides map[string]string) []string {
	caseInsensitive := runtime.GOOS == "windows"
	norm := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}
	overrideNorm := make(map[string]string, len(overrides))
	for k, v := range overrides {
		overrideNorm[norm(k)] = k + "=" + v
	}
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, entry := range base {
		k := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			k = entry[:idx]
		}
		nk := norm(k)
		if repl, ok := overrideNorm[nk]; ok {
			if !seen[nk] {
				out = append(out, repl)
				seen[nk] = true
			}
			continue
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		nk := norm(k)
		if !seen[nk] {
			out = append(out, k+"="+v)
			seen[nk] = true
		}
	}
	return out
}

func StartDaemonBackground(opts DaemonStartOpts) (int, error) {
	store := opts.Store
	if store == nil {
		store = config.DefaultStore()
	}
	dm := NewDaemonManager(store)
	dm.RotateLogIfNeeded(10 * 1024 * 1024)

	logFile := dm.LogFile()
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return 0, err
	}
	logF, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer logF.Close()

	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}

	args := []string{"agent", "start", "--internal-daemon", "--server=" + opts.Server}
	if opts.Context != "" {
		args = append(args, "--context="+opts.Context)
	}
	if opts.PermissionMode != "" {
		args = append(args, "--permission-mode="+opts.PermissionMode)
	}
	if opts.Workspace != "" {
		args = append(args, "--workspace="+opts.Workspace)
	}
	if opts.NoProxy {
		args = append(args, "--no-proxy")
	}
	if opts.HostID != "" {
		args = append(args, "--host-id="+opts.HostID)
	}

	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = logF
	cmd.Stderr = logF
	SetDetachedProcessAttr(cmd)

	overrides := map[string]string{
		"GT_SERVER": opts.Server,
		"GT_KEY":    opts.Key,
	}
	if opts.ReplacePID > 0 {
		overrides["GT_REPLACE_PID"] = fmt.Sprintf("%d", opts.ReplacePID)
	}
	cmd.Env = upsertEnv(os.Environ(), overrides)

	if err := cmd.Start(); err != nil {
		return 0, err
	}

	pid := cmd.Process.Pid
	_ = cmd.Process.Release()

	hostName := store.ResolveAgentName(currentEnvMap()).Name
	hostID := opts.HostID
	if hostID == "" {
		hostID, _ = store.GetMachineID()
	}

	_ = dm.SaveStatus(DaemonStatus{
		PID:             pid,
		Name:            hostName,
		ID:              hostID,
		Server:          opts.Server,
		StartTime:       time.Now().UTC().Format(time.RFC3339Nano),
		LogFile:         logFile,
		Version:         version.Get().Version,
		ConnectionState: "connecting",
	})

	return pid, nil
}

func currentEnvMap() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}
