package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Tonyogo/gt-hub/internal/security"
)

const (
	defaultMaxTasks       = 100
	defaultMaxTaskBuffer  = 5 * 1024 * 1024
	defaultTaskTTL        = 24 * time.Hour
	chunkCoalesceMaxBytes = 32 * 1024
)

func ResolveWorkingDir(cwd string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.Getenv("HOME")
	}
	if home == "" {
		home, _ = os.Getwd()
	}
	trimmed := strings.TrimSpace(cwd)
	if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" {
		return home
	}
	if trimmed == "~" {
		return home
	}
	if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		abs, err := filepath.Abs(filepath.Join(home, trimmed[2:]))
		if err == nil {
			return abs
		}
		return filepath.Join(home, trimmed[2:])
	}
	abs, err := filepath.Abs(trimmed)
	if err == nil {
		return abs
	}
	return filepath.Clean(trimmed)
}

func SliceUTF8Safe(buf []byte, startOffset int) string {
	if startOffset < 0 {
		startOffset = 0
	}
	if startOffset >= len(buf) {
		return ""
	}
	idx := startOffset
	for idx < len(buf) && (buf[idx]&0b11000000) == 0b10000000 {
		idx++
	}
	if idx >= len(buf) {
		return ""
	}
	return string(buf[idx:])
}

func sliceStringTailUTF8(s string, maxBytes int) string {
	if s == "" || maxBytes <= 0 {
		return ""
	}
	b := []byte(s)
	if len(b) <= maxBytes {
		return s
	}
	return SliceUTF8Safe(b, len(b)-maxBytes)
}

type TaskChunk struct {
	Type        string
	Text        string
	Bytes       int
	StartOffset int
	EndOffset   int
}

type TaskFinishedEvent struct {
	TaskID     string `json:"taskId"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exitCode"`
	StartTime  int64  `json:"startTime"`
	EndTime    int64  `json:"endTime"`
	DurationMs int64  `json:"durationMs"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Output     string `json:"output"`
	TotalBytes int    `json:"totalBytes"`
}

type TaskStartOpts struct {
	TaskID               string
	Command              string
	Cwd                  string
	TimeoutMs            int
	Env                  map[string]string
	Stdin                string
	HasStdin             bool
	OnFinish             func(TaskFinishedEvent)
	IncludeFinishOutput  bool
	FinishMaxOutputBytes int
}

type taskRecord struct {
	TaskID       string
	Command      string
	Cwd          string
	Status       string
	ExitCode     *int
	StartTime    int64
	EndTime      *int64
	TotalBytes   int
	Chunks       []TaskChunk
	PID          int
	Notified     bool
	Callbacks    []func(TaskFinishedEvent)
	IncludeOut   bool
	MaxOutBytes  int
	TimeoutTimer *time.Timer
	KillTimer    *time.Timer
	LogFile      *os.File
	LogBytes     int
}

type persistedTaskMeta struct {
	TaskID     string `json:"taskId"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exitCode"`
	StartTime  int64  `json:"startTime"`
	EndTime    *int64 `json:"endTime"`
	PID        int    `json:"pid"`
	TotalBytes int    `json:"totalBytes"`
}

type TaskManager struct {
	mu              sync.Mutex
	tasks           map[string]*taskRecord
	storageDir      string
	maxTasks        int
	maxBufferSize   int
	taskTTL         time.Duration
	finishListeners []func(TaskFinishedEvent)
	reconcileStop   chan struct{}
	closed          bool
}

func NewTaskManager(storageDir string, persist bool) *TaskManager {
	tm := &TaskManager{
		tasks:         map[string]*taskRecord{},
		maxTasks:      defaultMaxTasks,
		maxBufferSize: defaultMaxTaskBuffer,
		taskTTL:       defaultTaskTTL,
		reconcileStop: make(chan struct{}),
	}
	if storageDir != "" || persist {
		if storageDir == "" {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				home = "."
			}
			storageDir = filepath.Join(home, ".gt", "tasks")
		}
		tm.storageDir = storageDir
		_ = os.MkdirAll(filepath.Join(storageDir, "logs"), 0o700)
		tm.loadFromDisk()
	}
	return tm
}

func (tm *TaskManager) OnTaskFinished(fn func(TaskFinishedEvent)) {
	if fn == nil {
		return
	}
	tm.mu.Lock()
	tm.finishListeners = append(tm.finishListeners, fn)
	tm.mu.Unlock()
}

func (tm *TaskManager) tasksJSONPath() string {
	if tm.storageDir == "" {
		return ""
	}
	return filepath.Join(tm.storageDir, "tasks.json")
}

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func validateTaskID(id string) error {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") || !taskIDPattern.MatchString(id) {
		return fmt.Errorf("Invalid taskId: %q", id)
	}
	return nil
}

func (tm *TaskManager) logFilePath(taskID string) string {
	if tm.storageDir == "" || validateTaskID(taskID) != nil {
		return ""
	}
	logsDir := filepath.Join(tm.storageDir, "logs")
	candidate := filepath.Join(logsDir, taskID+".log")
	if !security.IsSubpath(logsDir, candidate) {
		return ""
	}
	return candidate
}

func (tm *TaskManager) loadFromDisk() {
	jp := tm.tasksJSONPath()
	if jp == "" {
		return
	}
	raw, err := os.ReadFile(jp)
	if err != nil {
		return
	}
	var items []persistedTaskMeta
	if err := json.Unmarshal(raw, &items); err != nil {
		return
	}
	changed := false
	for _, it := range items {
		if it.TaskID == "" {
			continue
		}
		rec := &taskRecord{
			TaskID:     it.TaskID,
			Command:    it.Command,
			Cwd:        it.Cwd,
			Status:     it.Status,
			ExitCode:   it.ExitCode,
			StartTime:  it.StartTime,
			EndTime:    it.EndTime,
			PID:        it.PID,
			TotalBytes: it.TotalBytes,
		}
		if rec.Status == "" {
			rec.Status = "completed"
		}
		if rec.Status == "running" {
			if IsPIDAlive(rec.PID) {
				go tm.watchOrphanProcess(rec.TaskID, rec.PID)
			} else {
				rec.Status = "completed"
				if rec.ExitCode == nil {
					z := 0
					rec.ExitCode = &z
				}
				if rec.EndTime == nil {
					now := time.Now().UnixMilli()
					rec.EndTime = &now
				}
				changed = true
			}
		}
		tm.tasks[rec.TaskID] = rec
	}
	if changed {
		tm.saveToDiskLocked()
	}
}

func (tm *TaskManager) watchOrphanProcess(taskID string, pid int) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-tm.reconcileStop:
			return
		case <-ticker.C:
			alive := IsPIDAlive(pid)
			tm.mu.Lock()
			rec := tm.tasks[taskID]
			if rec == nil || rec.Status != "running" {
				tm.mu.Unlock()
				return
			}
			if lp := tm.logFilePath(taskID); lp != "" {
				if st, err := os.Stat(lp); err == nil {
					rec.TotalBytes = int(st.Size())
				}
			}
			if !alive {
				rec.Status = "completed"
				if rec.ExitCode == nil {
					z := 0
					rec.ExitCode = &z
				}
				now := time.Now().UnixMilli()
				rec.EndTime = &now
				tm.saveToDiskLocked()
				tm.emitFinishLocked(rec)
				tm.mu.Unlock()
				return
			}
			tm.mu.Unlock()
		}
	}
}

func (tm *TaskManager) saveToDiskLocked() {
	jp := tm.tasksJSONPath()
	if jp == "" {
		return
	}
	_ = os.MkdirAll(filepath.Join(tm.storageDir, "logs"), 0o700)
	list := make([]persistedTaskMeta, 0, len(tm.tasks))
	for _, t := range tm.tasks {
		list = append(list, persistedTaskMeta{
			TaskID:     t.TaskID,
			Command:    t.Command,
			Cwd:        t.Cwd,
			Status:     t.Status,
			ExitCode:   t.ExitCode,
			StartTime:  t.StartTime,
			EndTime:    t.EndTime,
			PID:        t.PID,
			TotalBytes: t.TotalBytes,
		})
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.tmp", jp, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, jp)
	}
}

func (tm *TaskManager) pruneOldTasksLocked() {
	nowMs := time.Now().UnixMilli()
	ttlMs := tm.taskTTL.Milliseconds()
	var removed []string

	for id, t := range tm.tasks {
		if t.Status != "running" && nowMs-t.StartTime > ttlMs {
			delete(tm.tasks, id)
			if t.LogFile != nil {
				_ = t.LogFile.Close()
				t.LogFile = nil
			}
			removed = append(removed, id)
		}
	}

	if len(tm.tasks) > tm.maxTasks {
		var done []*taskRecord
		for _, t := range tm.tasks {
			if t.Status != "running" {
				done = append(done, t)
			}
		}
		sort.Slice(done, func(i, j int) bool {
			return done[i].StartTime < done[j].StartTime
		})
		for len(tm.tasks) > tm.maxTasks && len(done) > 0 {
			victim := done[0]
			done = done[1:]
			delete(tm.tasks, victim.TaskID)
			if victim.LogFile != nil {
				_ = victim.LogFile.Close()
				victim.LogFile = nil
			}
			removed = append(removed, victim.TaskID)
		}
	}

	if len(removed) > 0 && tm.storageDir != "" {
		for _, id := range removed {
			if lp := tm.logFilePath(id); lp != "" {
				_ = os.Remove(lp)
			}
		}
		tm.saveToDiskLocked()
	}
}

func extractOutputFromRecord(rec *taskRecord, maxBytes int) (stdout, stderr, output string) {
	if len(rec.Chunks) == 0 {
		return "", "", ""
	}
	if maxBytes <= 0 {
		var so, se, all strings.Builder
		for _, c := range rec.Chunks {
			all.WriteString(c.Text)
			if c.Type == "stdout" {
				so.WriteString(c.Text)
			} else {
				se.WriteString(c.Text)
			}
		}
		return so.String(), se.String(), all.String()
	}

	soBudget, seBudget, allBudget := maxBytes, maxBytes, maxBytes
	var soParts, seParts, allParts []string
	for i := len(rec.Chunks) - 1; i >= 0; i-- {
		if soBudget <= 0 && seBudget <= 0 && allBudget <= 0 {
			break
		}
		c := rec.Chunks[i]
		cBytes := c.Bytes
		if allBudget > 0 {
			if cBytes <= allBudget {
				allParts = append(allParts, c.Text)
				allBudget -= cBytes
			} else {
				allParts = append(allParts, sliceStringTailUTF8(c.Text, allBudget))
				allBudget = 0
			}
		}
		if c.Type == "stdout" && soBudget > 0 {
			if cBytes <= soBudget {
				soParts = append(soParts, c.Text)
				soBudget -= cBytes
			} else {
				soParts = append(soParts, sliceStringTailUTF8(c.Text, soBudget))
				soBudget = 0
			}
		} else if c.Type == "stderr" && seBudget > 0 {
			if cBytes <= seBudget {
				seParts = append(seParts, c.Text)
				seBudget -= cBytes
			} else {
				seParts = append(seParts, sliceStringTailUTF8(c.Text, seBudget))
				seBudget = 0
			}
		}
	}
	reverseStrings(soParts)
	reverseStrings(seParts)
	reverseStrings(allParts)
	return strings.Join(soParts, ""), strings.Join(seParts, ""), strings.Join(allParts, "")
}

func reverseStrings(s []string) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

func (tm *TaskManager) emitFinishLocked(rec *taskRecord) {
	if rec.Notified || rec.Status == "running" {
		return
	}
	rec.Notified = true
	endMs := time.Now().UnixMilli()
	if rec.EndTime != nil {
		endMs = *rec.EndTime
	} else {
		rec.EndTime = &endMs
	}
	dur := endMs - rec.StartTime
	if dur < 0 {
		dur = 0
	}

	hasGlobals := len(tm.finishListeners) > 0
	var so, se, all string
	if rec.IncludeOut || hasGlobals {
		maxB := rec.MaxOutBytes
		if hasGlobals {
			maxB = 0
		}
		so, se, all = extractOutputFromRecord(rec, maxB)
	}

	var exitCopy *int
	if rec.ExitCode != nil {
		v := *rec.ExitCode
		exitCopy = &v
	}

	cbEv := TaskFinishedEvent{
		TaskID:     rec.TaskID,
		Command:    rec.Command,
		Cwd:        rec.Cwd,
		Status:     rec.Status,
		ExitCode:   exitCopy,
		StartTime:  rec.StartTime,
		EndTime:    endMs,
		DurationMs: dur,
		Stdout:     ifStr(rec.IncludeOut, so),
		Stderr:     ifStr(rec.IncludeOut, se),
		Output:     ifStr(rec.IncludeOut, all),
		TotalBytes: rec.TotalBytes,
	}

	callbacks := append([]func(TaskFinishedEvent){}, rec.Callbacks...)
	globals := append([]func(TaskFinishedEvent){}, tm.finishListeners...)
	globalEv := cbEv
	if !rec.IncludeOut && hasGlobals {
		globalEv.Stdout = so
		globalEv.Stderr = se
		globalEv.Output = all
	}

	go func() {
		for _, cb := range callbacks {
			if cb != nil {
				cb(cbEv)
			}
		}
		for _, g := range globals {
			if g != nil {
				g(globalEv)
			}
		}
	}()
}

func ifStr(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

func (tm *TaskManager) StartTask(opts TaskStartOpts) (map[string]any, error) {
	if err := validateTaskID(opts.TaskID); err != nil {
		return map[string]any{"success": false, "error": err.Error()}, err
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.closed {
		return map[string]any{"success": false, "error": "TaskManager is shut down"}, nil
	}
	tm.pruneOldTasksLocked()

	if existing, ok := tm.tasks[opts.TaskID]; ok {
		if opts.OnFinish != nil {
			if existing.Status == "running" {
				existing.Callbacks = append(existing.Callbacks, opts.OnFinish)
				if opts.IncludeFinishOutput {
					existing.IncludeOut = true
				}
			} else {
				so, se, all := "", "", ""
				if opts.IncludeFinishOutput {
					so, se, all = extractOutputFromRecord(existing, opts.FinishMaxOutputBytes)
					if all == "" && tm.storageDir != "" {
						if b, err := os.ReadFile(tm.logFilePath(existing.TaskID)); err == nil {
							all = string(b)
							if opts.FinishMaxOutputBytes > 0 {
								all = sliceStringTailUTF8(all, opts.FinishMaxOutputBytes)
							}
							so = all
						}
					}
				}
				endMs := time.Now().UnixMilli()
				if existing.EndTime != nil {
					endMs = *existing.EndTime
				}
				dur := endMs - existing.StartTime
				if dur < 0 {
					dur = 0
				}
				ev := TaskFinishedEvent{
					TaskID:     existing.TaskID,
					Command:    existing.Command,
					Cwd:        existing.Cwd,
					Status:     existing.Status,
					ExitCode:   existing.ExitCode,
					StartTime:  existing.StartTime,
					EndTime:    endMs,
					DurationMs: dur,
					Stdout:     so,
					Stderr:     se,
					Output:     all,
					TotalBytes: existing.TotalBytes,
				}
				cb := opts.OnFinish
				go cb(ev)
			}
		}
		return map[string]any{
			"success":   true,
			"taskId":    opts.TaskID,
			"status":    existing.Status,
			"startTime": existing.StartTime,
		}, nil
	}

	workingDir := ResolveWorkingDir(opts.Cwd)
	if opts.Cwd != "" {
		st, err := os.Stat(workingDir)
		if err != nil {
			return map[string]any{"success": false, "error": fmt.Sprintf("Working directory does not exist: %s", workingDir)}, nil
		}
		if !st.IsDir() {
			return map[string]any{"success": false, "error": fmt.Sprintf("Working directory is not a directory: %s", workingDir)}, nil
		}
	} else if _, err := os.Stat(workingDir); err != nil {
		workingDir, _ = os.Getwd()
	}

	shell := DefaultShell(opts.Env["SHELL"])
	cmd := newShellCmd(shell, opts.Command)
	cmd.Dir = workingDir
	cmd.Env = buildTaskEnv(opts.Env)
	SetChildProcessAttr(cmd)

	if opts.HasStdin || opts.Stdin != "" {
		cmd.Stdin = strings.NewReader(opts.Stdin)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return map[string]any{"success": false, "error": fmt.Sprintf("Failed to spawn process: %v", err)}, nil
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return map[string]any{"success": false, "error": fmt.Sprintf("Failed to spawn process: %v", err)}, nil
	}

	if err := cmd.Start(); err != nil {
		return map[string]any{"success": false, "error": fmt.Sprintf("Failed to spawn process: %v", err)}, nil
	}

	startMs := time.Now().UnixMilli()
	rec := &taskRecord{
		TaskID:      opts.TaskID,
		Command:     opts.Command,
		Cwd:         workingDir,
		Status:      "running",
		StartTime:   startMs,
		PID:         cmd.Process.Pid,
		IncludeOut:  opts.IncludeFinishOutput,
		MaxOutBytes: opts.FinishMaxOutputBytes,
	}
	if opts.OnFinish != nil {
		rec.Callbacks = []func(TaskFinishedEvent){opts.OnFinish}
	}

	if opts.TimeoutMs > 0 {
		timeoutDur := time.Duration(opts.TimeoutMs) * time.Millisecond
		rec.TimeoutTimer = time.AfterFunc(timeoutDur, func() {
			tm.handleTimeout(opts.TaskID, opts.TimeoutMs)
		})
	}

	tm.tasks[opts.TaskID] = rec
	tm.saveToDiskLocked()

	go tm.runTaskIO(rec, cmd, stdoutPipe, stderrPipe)

	return map[string]any{
		"success":   true,
		"taskId":    opts.TaskID,
		"status":    "running",
		"command":   opts.Command,
		"cwd":       workingDir,
		"startTime": startMs,
	}, nil
}

func buildTaskEnv(overrides map[string]string) []string {
	return buildTaskEnvForOS(os.Environ(), overrides, runtime.GOOS == "windows")
}

func buildTaskEnvForOS(base []string, overrides map[string]string, caseInsensitive bool) []string {
	norm := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}
	merged := map[string]string{}
	index := map[string]string{}
	setKey := func(k, v string) {
		nk := norm(k)
		if prev, ok := index[nk]; ok && prev != k {
			delete(merged, prev)
		}
		index[nk] = k
		merged[k] = v
	}
	delKey := func(k string) {
		nk := norm(k)
		if prev, ok := index[nk]; ok {
			delete(merged, prev)
			delete(index, nk)
		}
	}
	getKey := func(k string) string {
		if prev, ok := index[norm(k)]; ok {
			return merged[prev]
		}
		return ""
	}

	for _, entry := range base {
		if k, v, ok := strings.Cut(entry, "="); ok {
			setKey(k, v)
		}
	}
	for k, v := range overrides {
		setKey(k, v)
	}
	for _, stripped := range []string{"TMUX", "TMUX_PANE", "STY", "WINDOW", "TERM_SESSION_ID"} {
		delKey(stripped)
	}

	if getKey("TERM") == "" {
		setKey("TERM", "xterm-256color")
	}
	if getKey("COLORTERM") == "" {
		setKey("COLORTERM", "truecolor")
	}
	locale := resolveUTF8Locale(merged)
	setKey("LANG", locale)
	setKey("LC_CTYPE", locale)

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func resolveUTF8Locale(env map[string]string) string {
	for _, k := range []string{"LANG", "LC_ALL"} {
		if v := env[k]; strings.Contains(strings.ToLower(v), "utf") {
			return v
		}
	}
	if runtime.GOOS == "linux" {
		return "C.UTF-8"
	}
	return "en_US.UTF-8"
}

func (tm *TaskManager) appendOutputLocked(rec *taskRecord, streamType, text string) {
	if text == "" {
		return
	}
	byteLen := len(text)
	startOffset := rec.TotalBytes
	endOffset := startOffset + byteLen
	rec.TotalBytes = endOffset

	keptText := text
	keptBytes := byteLen
	chunkStartOffset := startOffset
	if byteLen > tm.maxBufferSize {
		keptText = sliceStringTailUTF8(text, tm.maxBufferSize)
		keptBytes = len(keptText)
		chunkStartOffset = endOffset - keptBytes
	}

	n := len(rec.Chunks)
	if n > 0 && rec.Chunks[n-1].Type == streamType && rec.Chunks[n-1].Bytes+keptBytes <= chunkCoalesceMaxBytes {
		rec.Chunks[n-1].Text += keptText
		rec.Chunks[n-1].Bytes += keptBytes
		rec.Chunks[n-1].EndOffset = endOffset
	} else {
		rec.Chunks = append(rec.Chunks, TaskChunk{
			Type:        streamType,
			Text:        keptText,
			Bytes:       keptBytes,
			StartOffset: chunkStartOffset,
			EndOffset:   endOffset,
		})
	}

	for len(rec.Chunks) > 1 && rec.TotalBytes-rec.Chunks[0].StartOffset > tm.maxBufferSize {
		rec.Chunks = rec.Chunks[1:]
	}

	if tm.storageDir != "" {
		tm.appendLogLocked(rec, text)
	}
}

func (tm *TaskManager) appendLogLocked(rec *taskRecord, text string) {
	lp := tm.logFilePath(rec.TaskID)
	if lp == "" {
		return
	}
	if rec.LogFile == nil {
		_ = os.MkdirAll(filepath.Dir(lp), 0o700)
		f, err := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		if st, err := f.Stat(); err == nil {
			rec.LogBytes = int(st.Size())
		}
		rec.LogFile = f
	}
	n, _ := rec.LogFile.WriteString(text)
	rec.LogBytes += n
	if rec.LogBytes > tm.maxBufferSize*3/2 {
		_ = rec.LogFile.Close()
		rec.LogFile = nil
		if data, err := os.ReadFile(lp); err == nil && len(data) > tm.maxBufferSize {
			trimmed := SliceUTF8Safe(data, len(data)-tm.maxBufferSize)
			tmp := lp + ".trim.tmp"
			if os.WriteFile(tmp, []byte(trimmed), 0o600) == nil {
				_ = os.Rename(tmp, lp)
				rec.LogBytes = len(trimmed)
			}
		}
	}
}

func (tm *TaskManager) runTaskIO(rec *taskRecord, cmd *exec.Cmd, stdoutPipe, stderrPipe io.ReadCloser) {
	var wg sync.WaitGroup
	readPipe := func(streamType string, r io.ReadCloser) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		var carry []byte
		for {
			n, err := r.Read(buf)
			if n > 0 {
				combined := append(carry, buf[:n]...)
				carry = nil
				validLen := trimIncompleteUTF8Tail(combined)
				if validLen < len(combined) {
					carry = append([]byte(nil), combined[validLen:]...)
				}
				if validLen > 0 {
					tm.mu.Lock()
					tm.appendOutputLocked(rec, streamType, string(combined[:validLen]))
					tm.mu.Unlock()
				}
			}
			if err != nil {
				if len(carry) > 0 {
					tm.mu.Lock()
					tm.appendOutputLocked(rec, streamType, string(carry))
					tm.mu.Unlock()
				}
				return
			}
		}
	}

	wg.Add(2)
	go readPipe("stdout", stdoutPipe)
	go readPipe("stderr", stderrPipe)
	wg.Wait()

	waitErr := cmd.Wait()

	tm.mu.Lock()
	defer tm.mu.Unlock()

	if rec.TimeoutTimer != nil {
		rec.TimeoutTimer.Stop()
		rec.TimeoutTimer = nil
	}
	if rec.KillTimer != nil {
		rec.KillTimer.Stop()
		rec.KillTimer = nil
	}
	if rec.LogFile != nil {
		_ = rec.LogFile.Close()
		rec.LogFile = nil
	}

	endMs := time.Now().UnixMilli()
	rec.EndTime = &endMs

	code := exitCodeFromError(waitErr)
	if rec.Status == "running" {
		if waitErr == nil {
			z := 0
			rec.ExitCode = &z
			rec.Status = "completed"
		} else {
			rec.ExitCode = &code
			rec.Status = "failed"
		}
	} else {
		rec.ExitCode = &code
	}

	tm.saveToDiskLocked()
	tm.emitFinishLocked(rec)
}

func trimIncompleteUTF8Tail(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	// Check up to the last 3 bytes for an incomplete multi-byte UTF-8 sequence.
	check := len(b)
	start := check - 3
	if start < 0 {
		start = 0
	}
	for i := check - 1; i >= start; i-- {
		c := b[i]
		if c < 0x80 {
			return check
		}
		if (c & 0xc0) == 0xc0 {
			need := 0
			switch {
			case c&0xe0 == 0xc0:
				need = 2
			case c&0xf0 == 0xe0:
				need = 3
			case c&0xf8 == 0xf0:
				need = 4
			default:
				return check
			}
			if check-i < need {
				return i
			}
			return check
		}
	}
	return check
}

func (tm *TaskManager) handleTimeout(taskID string, timeoutMs int) {
	tm.mu.Lock()
	rec := tm.tasks[taskID]
	if rec == nil || rec.Status != "running" {
		tm.mu.Unlock()
		return
	}
	rec.Status = "timeout"
	tm.appendOutputLocked(rec, "stderr", fmt.Sprintf("\n[Agent] Process timed out after %dms. Terminating...\n", timeoutMs))
	pid := rec.PID
	if rec.KillTimer != nil {
		rec.KillTimer.Stop()
	}
	rec.KillTimer = time.AfterFunc(time.Second, func() {
		_ = KillProcessTree(pid, "SIGKILL")
	})
	tm.saveToDiskLocked()
	tm.mu.Unlock()

	_ = KillProcessTree(pid, "SIGTERM")
}

func (tm *TaskManager) GetTask(taskID string, offset int) (map[string]any, error) {
	if err := validateTaskID(taskID); err != nil {
		return map[string]any{"success": false, "error": err.Error()}, nil
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	rec, ok := tm.tasks[taskID]
	if !ok {
		return map[string]any{"success": false, "error": fmt.Sprintf("No such task: %s", taskID)}, nil
	}
	if offset < 0 {
		offset = 0
	}
	totalBytes := rec.TotalBytes
	var incStdout, incStderr, incOutput string

	if len(rec.Chunks) > 0 {
		var so, se, all strings.Builder
		for _, c := range rec.Chunks {
			if c.EndOffset <= offset {
				continue
			}
			text := c.Text
			if c.StartOffset < offset {
				text = SliceUTF8Safe([]byte(c.Text), offset-c.StartOffset)
			}
			if c.Type == "stdout" {
				so.WriteString(text)
			} else {
				se.WriteString(text)
			}
			all.WriteString(text)
		}
		incStdout = so.String()
		incStderr = se.String()
		incOutput = all.String()
	} else if lp := tm.logFilePath(taskID); lp != "" {
		if data, err := os.ReadFile(lp); err == nil {
			totalBytes = len(data)
			rec.TotalBytes = totalBytes
			if offset < totalBytes {
				incOutput = SliceUTF8Safe(data, offset)
				incStdout = incOutput
			}
		}
	}

	endMs := time.Now().UnixMilli()
	if rec.EndTime != nil {
		endMs = *rec.EndTime
	}
	dur := endMs - rec.StartTime
	if dur < 0 {
		dur = 0
	}

	var exitAny any
	if rec.ExitCode != nil {
		exitAny = *rec.ExitCode
	}
	var endAny any
	if rec.EndTime != nil {
		endAny = *rec.EndTime
	}

	return map[string]any{
		"success":      true,
		"taskId":       rec.TaskID,
		"status":       rec.Status,
		"exitCode":     exitAny,
		"stdout":       incStdout,
		"stderr":       incStderr,
		"output":       incOutput,
		"offset":       totalBytes,
		"outputOffset": totalBytes,
		"totalBytes":   totalBytes,
		"durationMs":   dur,
		"startTime":    rec.StartTime,
		"endTime":      endAny,
	}, nil
}

func (tm *TaskManager) KillTask(taskID, signal string) (map[string]any, error) {
	if err := validateTaskID(taskID); err != nil {
		return map[string]any{"success": false, "error": err.Error()}, nil
	}
	tm.mu.Lock()
	rec, ok := tm.tasks[taskID]
	if !ok {
		tm.mu.Unlock()
		return map[string]any{"success": false, "error": fmt.Sprintf("No such task: %s", taskID)}, nil
	}
	if rec.Status != "running" || rec.PID <= 0 {
		status := rec.Status
		tm.mu.Unlock()
		return map[string]any{"success": true, "taskId": taskID, "status": status, "message": "Task is not running"}, nil
	}

	if signal == "" {
		signal = "SIGTERM"
	}
	rec.Status = "killed"
	pid := rec.PID
	if rec.KillTimer != nil {
		rec.KillTimer.Stop()
	}
	rec.KillTimer = time.AfterFunc(time.Second, func() {
		_ = KillProcessTree(pid, "SIGKILL")
	})
	tm.saveToDiskLocked()
	tm.mu.Unlock()

	_ = KillProcessTree(pid, signal)
	return map[string]any{
		"success": true,
		"taskId":  taskID,
		"status":  "killed",
		"message": fmt.Sprintf("Signal %s sent", signal),
	}, nil
}

func (tm *TaskManager) ListTasks(limit int) map[string]any {
	if limit <= 0 {
		limit = 20
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	all := make([]*taskRecord, 0, len(tm.tasks))
	for _, t := range tm.tasks {
		all = append(all, t)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].StartTime > all[j].StartTime
	})
	if len(all) > limit {
		all = all[:limit]
	}

	nowMs := time.Now().UnixMilli()
	out := make([]map[string]any, 0, len(all))
	for _, t := range all {
		endMs := nowMs
		if t.EndTime != nil {
			endMs = *t.EndTime
		}
		dur := endMs - t.StartTime
		if dur < 0 {
			dur = 0
		}
		var exitAny any
		if t.ExitCode != nil {
			exitAny = *t.ExitCode
		}
		var endAny any
		if t.EndTime != nil {
			endAny = *t.EndTime
		}
		out = append(out, map[string]any{
			"taskId":     t.TaskID,
			"command":    t.Command,
			"cwd":        t.Cwd,
			"status":     t.Status,
			"exitCode":   exitAny,
			"durationMs": dur,
			"startTime":  t.StartTime,
			"endTime":    endAny,
		})
	}
	return map[string]any{"success": true, "tasks": out}
}

func (tm *TaskManager) Shutdown() {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return
	}
	tm.closed = true
	close(tm.reconcileStop)

	var runningPIDs []int
	for _, rec := range tm.tasks {
		if rec.TimeoutTimer != nil {
			rec.TimeoutTimer.Stop()
			rec.TimeoutTimer = nil
		}
		if rec.KillTimer != nil {
			rec.KillTimer.Stop()
			rec.KillTimer = nil
		}
		if rec.LogFile != nil {
			_ = rec.LogFile.Close()
			rec.LogFile = nil
		}
		if rec.Status == "running" && rec.PID > 0 {
			runningPIDs = append(runningPIDs, rec.PID)
		}
	}
	tm.mu.Unlock()

	for _, pid := range runningPIDs {
		_ = KillProcessTree(pid, "SIGTERM")
	}
}

var _ = bytes.Compare
