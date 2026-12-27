package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestHistoryBufferNormalAltResetAndED3(t *testing.T) {
	// 1. Byte and line eviction
	hb := NewHistoryBuffer(64, true, 3)
	hb.Push([]byte("line1\nline2\nline3\nline4\n"))
	got := string(hb.Bytes())
	if strings.Contains(got, "line1\n") {
		t.Fatalf("expected line1 to be evicted by maxLines=3, got %q", got)
	}
	if !strings.Contains(got, "line2\nline3\nline4\n") {
		t.Fatalf("expected newest 3 lines, got %q", got)
	}

	hbSmall := NewHistoryBuffer(10, false, 100)
	hbSmall.Push([]byte("0123456789abcdef"))
	if len(hbSmall.Bytes()) > 10 {
		t.Fatalf("expected size <= 10, got %d", len(hbSmall.Bytes()))
	}
	if string(hbSmall.Bytes()) != "6789abcdef" {
		t.Fatalf("got %q, want 6789abcdef", string(hbSmall.Bytes()))
	}

	// 2. Alt-screen isolation: normal scrollback preserved while in alt-screen, alt capped at 64 KiB
	hbAlt := NewHistoryBuffer(DefaultMaxHistoryBytes, true, DefaultMaxHistoryLines)
	hbAlt.Push([]byte("normal-before\n"))
	hbAlt.Push([]byte("\x1b[?1049h"))
	// Flood >64 KiB in alt screen
	flood := bytes.Repeat([]byte("A"), 80*1024)
	hbAlt.Push(flood)
	altSnap := hbAlt.Bytes()
	if !bytes.Contains(altSnap, []byte("normal-before\n")) {
		t.Fatalf("expected normal-before to be preserved during alt screen")
	}
	if !bytes.Contains(altSnap, []byte("\x1b[?1049h")) {
		t.Fatalf("expected alt screen header in snapshot")
	}
	if len(altSnap) > len("normal-before\n")+64*1024+64 {
		t.Fatalf("expected alt screen capped around 64KiB, got %d", len(altSnap))
	}

	// Exit alt screen -> normal history intact, alt chunks cleared
	hbAlt.Push([]byte("\x1b[?1049l"))
	hbAlt.Push([]byte("normal-after\n"))
	if string(hbAlt.Bytes()) != "normal-before\nnormal-after\n" {
		t.Fatalf("got %q, want normal-before\\nnormal-after\\n", string(hbAlt.Bytes()))
	}

	// 3. Hardware reset \x1bc clears buffers
	hbAlt.Push([]byte("more\x1bcafter-ris"))
	if string(hbAlt.Bytes()) != "\x1bcafter-ris" {
		t.Fatalf("after RIS got %q, want \\x1bcafter-ris", string(hbAlt.Bytes()))
	}

	// 4. \x1b[3J clears normal buffer only when clearOnED3 == true
	hbED3 := NewHistoryBuffer(1024, true, 100)
	hbED3.Push([]byte("old\x1b[3Jnew"))
	if string(hbED3.Bytes()) != "\x1b[3Jnew" {
		t.Fatalf("clearOnED3=true got %q, want \\x1b[3Jnew", string(hbED3.Bytes()))
	}
	hbNoED3 := NewHistoryBuffer(1024, false, 100)
	hbNoED3.Push([]byte("old\x1b[3Jnew"))
	if string(hbNoED3.Bytes()) != "old\x1b[3Jnew" {
		t.Fatalf("clearOnED3=false got %q, want old\\x1b[3Jnew", string(hbNoED3.Bytes()))
	}
}

func TestStreamBatcher(t *testing.T) {
	var mu sync.Mutex
	var flushed [][]byte
	b := NewStreamBatcher(func(data []byte) {
		mu.Lock()
		flushed = append(flushed, append([]byte(nil), data...))
		mu.Unlock()
	}, 25*time.Millisecond, 100, 10)
	defer b.Close()

	// Immediate fast-path when idle and len <= immediateBytes (10)
	b.Push([]byte("hi"))
	mu.Lock()
	if len(flushed) != 1 || string(flushed[0]) != "hi" {
		mu.Unlock()
		t.Fatalf("expected immediate flush of 'hi', got %v", flushed)
	}
	mu.Unlock()

	// Subsequent small chunks within cooldown window should coalesce
	b.Push([]byte("foo"))
	b.Push([]byte("bar"))
	mu.Lock()
	if len(flushed) != 1 {
		mu.Unlock()
		t.Fatalf("expected coalescing during cooldown, got %d flushes", len(flushed))
	}
	mu.Unlock()

	// Exceeding maxBytes flushes immediately
	big := bytes.Repeat([]byte("X"), 120)
	b.Push(big)
	mu.Lock()
	if len(flushed) != 2 || !bytes.HasPrefix(flushed[1], []byte("foobar")) || len(flushed[1]) != 126 {
		mu.Unlock()
		t.Fatalf("expected immediate maxBytes flush, got %d flushes (last len=%d)", len(flushed), len(flushed[len(flushed)-1]))
	}
	mu.Unlock()
}

func TestSliceUTF8Safe(t *testing.T) {
	raw := []byte("a中b") // 'a' (1), '中' (3: E4 B8 AD), 'b' (1)
	if got := SliceUTF8Safe(raw, 0); got != "a中b" {
		t.Fatalf("offset 0 = %q", got)
	}
	if got := SliceUTF8Safe(raw, 1); got != "中b" {
		t.Fatalf("offset 1 = %q", got)
	}
	// Offset 2 and 3 land on continuation bytes of '中'; should advance to 'b'
	if got := SliceUTF8Safe(raw, 2); got != "b" {
		t.Fatalf("offset 2 = %q, want b", got)
	}
	if got := SliceUTF8Safe(raw, 3); got != "b" {
		t.Fatalf("offset 3 = %q, want b", got)
	}
	if got := SliceUTF8Safe(raw, 4); got != "b" {
		t.Fatalf("offset 4 = %q, want b", got)
	}
	if got := SliceUTF8Safe(raw, 99); got != "" {
		t.Fatalf("offset 99 = %q, want empty", got)
	}
}

func TestTaskManagerLifecycle(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager(dir, true)
	defer tm.Shutdown()

	// 1. StartTask + persistence + OnFinish
	printCmd, printEnv := testPrintCmd(`hello-1\nhello-2\n`)
	finishedCh := make(chan TaskFinishedEvent, 1)
	res, err := tm.StartTask(TaskStartOpts{
		TaskID:              "t1",
		Command:             printCmd,
		Env:                 printEnv,
		IncludeFinishOutput: true,
		OnFinish: func(ev TaskFinishedEvent) {
			finishedCh <- ev
		},
	})
	if err != nil || res["success"] != true {
		t.Fatalf("StartTask t1 failed: res=%v err=%v", res, err)
	}

	var ev TaskFinishedEvent
	select {
	case ev = <-finishedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t1 finish")
	}
	if ev.Status != "completed" || ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("unexpected finish event: %+v", ev)
	}
	if ev.Output != "hello-1\nhello-2\n" {
		t.Fatalf("output = %q, want hello-1\\nhello-2\\n", ev.Output)
	}

	// Verify log file and tasks.json persisted
	if _, err := os.Stat(filepath.Join(dir, "tasks.json")); err != nil {
		t.Fatalf("tasks.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs", "t1.log")); err != nil {
		t.Fatalf("t1.log missing: %v", err)
	}

	// 2. GetTask incremental offset slicing
	incRes, err := tm.GetTask("t1", len("hello-1\n"))
	if err != nil || incRes["success"] != true {
		t.Fatalf("GetTask failed: %v %v", incRes, err)
	}
	if incRes["output"] != "hello-2\n" {
		t.Fatalf("incremental output = %q, want hello-2\\n", incRes["output"])
	}

	sleepCmd, sleepEnv := testSleepCmd(false)

	// 3. TimeoutMs terminates sleep and sets status "timeout"
	toCh := make(chan TaskFinishedEvent, 1)
	_, err = tm.StartTask(TaskStartOpts{
		TaskID:    "t-timeout",
		Command:   sleepCmd,
		Env:       sleepEnv,
		TimeoutMs: 120,
		OnFinish: func(ev TaskFinishedEvent) {
			toCh <- ev
		},
	})
	if err != nil {
		t.Fatalf("StartTask t-timeout: %v", err)
	}
	select {
	case toEv := <-toCh:
		if toEv.Status != "timeout" {
			t.Fatalf("timeout status = %q, want timeout", toEv.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-timeout")
	}

	// 4. KillTask terminates running task and marks "killed"
	killCh := make(chan TaskFinishedEvent, 1)
	_, err = tm.StartTask(TaskStartOpts{
		TaskID:  "t-kill",
		Command: sleepCmd,
		Env:     sleepEnv,
		OnFinish: func(ev TaskFinishedEvent) {
			killCh <- ev
		},
	})
	if err != nil {
		t.Fatalf("StartTask t-kill: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	kRes, err := tm.KillTask("t-kill", "SIGTERM")
	if err != nil || kRes["success"] != true || kRes["status"] != "killed" {
		t.Fatalf("KillTask = (%v, %v)", kRes, err)
	}
	select {
	case kEv := <-killCh:
		if kEv.Status != "killed" {
			t.Fatalf("kill status = %q, want killed", kEv.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-kill finish")
	}

	// 5. ListTasks newest-first respecting limit
	listRes := tm.ListTasks(2)
	tasks, ok := listRes["tasks"].([]map[string]any)
	if !ok || len(tasks) != 2 {
		t.Fatalf("ListTasks(2) = %#v", listRes)
	}
	if tasks[0]["taskId"] != "t-kill" {
		t.Fatalf("expected newest task t-kill first, got %v", tasks[0]["taskId"])
	}
}

func TestStreamSessionManagerPipeAndHistorySync(t *testing.T) {
	var mu sync.Mutex
	var binPkts []protocol.BinaryPacket
	var ctrlMsgs []map[string]any
	exitCh := make(chan map[string]any, 1)

	mgr := NewStreamSessionManager(
		func(pkt []byte) {
			if dec, ok := protocol.DecodeBinaryPacket(pkt); ok {
				mu.Lock()
				binPkts = append(binPkts, dec)
				mu.Unlock()
			}
		},
		func(ctrl map[string]any) {
			mu.Lock()
			ctrlMsgs = append(ctrlMsgs, ctrl)
			mu.Unlock()
			if ctrl["type"] == "cmd_stream_exit" {
				exitCh <- ctrl
			}
		},
		1024*1024,
	)
	defer mgr.CloseAll()

	catCmd, _ := testCatCmd()
	var catEnvMap map[string]string
	if runtime.GOOS == "windows" {
		catEnvMap = map[string]string{"GT_TEST_HELPER": "1"}
	}
	err := mgr.StartStream(StreamStartOpts{
		TaskID:    "pane-p1",
		Command:   catCmd,
		Env:       catEnvMap,
		TTY:       false,
		ForcePipe: true,
	})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	if !mgr.HasSession("pane-p1") {
		t.Fatal("expected HasSession(pane-p1) true")
	}

	mgr.WriteInput("pane-p1", []byte("stream-line\n"))

	// Wait briefly for stream output to flush into history
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(binPkts)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if !mgr.SendHistorySync("pane-p1", "p1", false) {
		t.Fatal("expected SendHistorySync true")
	}

	mgr.SendEOF("pane-p1")

	select {
	case ev := <-exitCh:
		if code, _ := ev["exitCode"].(int); code != 0 {
			t.Fatalf("exitCode = %v, want 0", ev["exitCode"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cmd_stream_exit")
	}

	mu.Lock()
	defer mu.Unlock()
	var sawOutput, sawHist bool
	for _, pkt := range binPkts {
		if pkt.MsgType == protocol.MsgStreamOutput && pkt.ID == "pane-p1" && bytes.Contains(pkt.Payload, []byte("stream-line")) {
			sawOutput = true
		}
		if pkt.MsgType == protocol.MsgHistorySync && pkt.ID == "p1" && bytes.Contains(pkt.Payload, []byte("stream-line")) {
			sawHist = true
		}
	}
	if !sawOutput {
		t.Fatalf("expected STREAM_OUTPUT with stream-line; pkts=%+v", binPkts)
	}
	if !sawHist {
		t.Fatalf("expected HISTORY_SYNC with stream-line; pkts=%+v", binPkts)
	}
}

func TestSecondaryPanePtyManager(t *testing.T) {
	var mu sync.Mutex
	var binPkts []protocol.BinaryPacket
	var ctrlMsgs []map[string]any

	mgr := NewSecondaryPanePtyManager(
		"",
		"",
		nil,
		64*1024,
		func(pkt []byte) {
			if dec, ok := protocol.DecodeBinaryPacket(pkt); ok {
				mu.Lock()
				binPkts = append(binPkts, dec)
				mu.Unlock()
			}
		},
		func(ctrl map[string]any) {
			mu.Lock()
			ctrlMsgs = append(ctrlMsgs, ctrl)
			mu.Unlock()
		},
	)
	defer mgr.CloseAll()

	mgr.Write("sec-1", []byte("echo secondary-ok\n"))
	if !mgr.HasPane("sec-1") {
		t.Fatal("expected HasPane(sec-1) true")
	}
	mgr.Resize("sec-1", 100, 30)

	deadline := time.Now().Add(3 * time.Second)
	var combined bytes.Buffer
	for time.Now().Before(deadline) {
		mu.Lock()
		combined.Reset()
		for _, p := range binPkts {
			if p.MsgType == protocol.MsgTerminalRaw && p.ID == "sec-1" {
				combined.Write(p.Payload)
			}
		}
		mu.Unlock()
		if bytes.Contains(combined.Bytes(), []byte("secondary-ok")) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !bytes.Contains(combined.Bytes(), []byte("secondary-ok")) {
		t.Fatalf("expected TERMINAL_RAW output containing secondary-ok, got %q", combined.String())
	}

	mgr.ClosePane("sec-1")
	if mgr.HasPane("sec-1") {
		t.Fatal("expected HasPane(sec-1) false after ClosePane")
	}

	// Verify pane_exit emitted on ClosePane
	mu.Lock()
	rawCtrl, _ := json.Marshal(ctrlMsgs)
	mu.Unlock()
	if !strings.Contains(string(rawCtrl), `"type":"pane_exit"`) {
		t.Fatalf("expected pane_exit control message on ClosePane, got %s", rawCtrl)
	}
}

func TestTaskManagerRejectsTraversalTaskID(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager(dir, true)
	defer tm.Shutdown()

	badIDs := []string{"../../arbitrary", "../x", "a/b", `a\b`, "..", "."}
	for _, id := range badIDs {
		if res, err := tm.StartTask(TaskStartOpts{TaskID: id, Command: "echo hi"}); err == nil || res["success"] != false {
			t.Fatalf("StartTask(%q) expected error, got res=%v err=%v", id, res, err)
		}
		if res, _ := tm.GetTask(id, 0); res["success"] != false {
			t.Fatalf("GetTask(%q) expected success=false, got %v", id, res)
		}
		if res, _ := tm.KillTask(id, "SIGTERM"); res["success"] != false {
			t.Fatalf("KillTask(%q) expected success=false, got %v", id, res)
		}
		if lp := tm.logFilePath(id); lp != "" {
			t.Fatalf("logFilePath(%q) = %q, want empty", id, lp)
		}
	}
}

func TestStreamBatcherOrderedAndCloseWaits(t *testing.T) {
	inFlight := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	concurrent := 0
	maxConcurrent := 0

	b := NewStreamBatcher(func(data []byte) {
		mu.Lock()
		concurrent++
		if concurrent > maxConcurrent {
			maxConcurrent = concurrent
		}
		mu.Unlock()
		select {
		case inFlight <- struct{}{}:
		default:
		}
		<-release
		mu.Lock()
		concurrent--
		mu.Unlock()
	}, 10*time.Millisecond, 100, 10)

	go b.Push([]byte("hi"))
	<-inFlight
	doneClose := make(chan struct{})
	go func() {
		b.Close()
		close(doneClose)
	}()
	select {
	case <-doneClose:
		t.Fatal("Close() returned while flushFn was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-doneClose:
	case <-time.After(time.Second):
		t.Fatal("Close() did not return after flushFn finished")
	}
	mu.Lock()
	defer mu.Unlock()
	if maxConcurrent > 1 {
		t.Fatalf("flushFn ran concurrently (%d)", maxConcurrent)
	}
}

func TestBuildTaskEnvCaseInsensitiveDedupe(t *testing.T) {
	base := []string{"Path=C:\\old", "TERM=dumb", "Tmux=1", "TMUX_PANE=%0"}
	overrides := map[string]string{"PATH": "C:\\new"}

	winEnv := buildTaskEnvForOS(base, overrides, true)
	pathCount := 0
	var pathVal string
	hasTerm := false
	for _, entry := range winEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		uk := strings.ToUpper(k)
		if uk == "TMUX" || uk == "TMUX_PANE" || uk == "STY" || uk == "WINDOW" || uk == "TERM_SESSION_ID" {
			t.Fatalf("expected %s to be stripped on Windows, got %q", k, entry)
		}
		if uk == "PATH" {
			pathCount++
			pathVal = v
		}
		if k == "TERM" && v == "dumb" {
			hasTerm = true
		}
	}
	if pathCount != 1 || pathVal != "C:\\new" {
		t.Fatalf("windows PATH entries = count:%d val:%q, want count:1 val:C:\\new (env=%v)", pathCount, pathVal, winEnv)
	}
	if !hasTerm {
		t.Fatalf("expected TERM=dumb to be preserved, env=%v", winEnv)
	}

	unixEnv := buildTaskEnvForOS([]string{"Path=/old", "TERM=dumb"}, map[string]string{"PATH": "/new"}, false)
	seen := map[string]string{}
	for _, entry := range unixEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			seen[k] = v
		}
	}
	if seen["Path"] != "/old" || seen["PATH"] != "/new" {
		t.Fatalf("unix case-sensitive env = %v, want both Path=/old and PATH=/new", seen)
	}
}

func TestStreamSessionManagerRegistersBeforeTimer(t *testing.T) {
	exitCh := make(chan map[string]any, 1)
	mgr := NewStreamSessionManager(nil, func(ctrl map[string]any) {
		if ctrl["type"] == "cmd_stream_exit" {
			exitCh <- ctrl
		}
	}, 64*1024)
	defer mgr.CloseAll()

	sleepCmd, sleepEnv := testSleepCmd(false)
	if err := mgr.StartStream(StreamStartOpts{
		TaskID:    "fast-to",
		Command:   sleepCmd,
		Env:       sleepEnv,
		TTY:       false,
		ForcePipe: true,
		TimeoutMs: 50,
	}); err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected timeout timer to terminate stream")
	}
}

func TestTaskManagerAsyncLogRotationAndShutdownFlush(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager(dir, true)
	tm.maxBufferSize = 256

	rec := &taskRecord{
		TaskID:    "rot-1",
		Command:   "echo rot",
		Cwd:       dir,
		Status:    "completed",
		StartTime: time.Now().UnixMilli(),
	}
	tm.mu.Lock()
	tm.tasks[rec.TaskID] = rec
	for i := 0; i < 40; i++ {
		tm.appendOutputLocked(rec, "stdout", fmt.Sprintf("line-%02d-payload\n", i))
	}
	// Clear in-memory Chunks to exercise disk fallback (.log.1 + .log) via GetTask + Flush.
	expectedTotal := rec.TotalBytes
	rec.Chunks = nil
	tm.mu.Unlock()

	res, err := tm.GetTask("rot-1", 0)
	if err != nil || res["success"] != true {
		t.Fatalf("GetTask after rotation failed: res=%+v err=%v", res, err)
	}
	out, _ := res["output"].(string)
	if !strings.Contains(out, "line-39-payload") {
		t.Fatalf("expected rotated tail to contain latest output, got %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs", "rot-1.log.1")); err != nil {
		t.Fatalf("expected rotated backup log rot-1.log.1: %v", err)
	}
	if gotBytes, _ := res["totalBytes"].(int); gotBytes <= 0 || gotBytes > expectedTotal {
		t.Fatalf("unexpected rotated disk byte count: got=%v expected<=%d", res["totalBytes"], expectedTotal)
	}

	// Enqueue debounced metadata and trailing log write, then call Shutdown() immediately and verify flush.
	tm.mu.Lock()
	tm.appendOutputLocked(rec, "stdout", "shutdown-tail\n")
	tm.enqueueSaveMetaDebouncedLocked()
	tm.mu.Unlock()
	tm.Shutdown()

	if rawMeta, err := os.ReadFile(filepath.Join(dir, "tasks.json")); err != nil || !strings.Contains(string(rawMeta), "rot-1") {
		t.Fatalf("expected tasks.json flushed on Shutdown, err=%v raw=%s", err, string(rawMeta))
	}
	if rawLog, err := os.ReadFile(filepath.Join(dir, "logs", "rot-1.log")); err != nil || !strings.Contains(string(rawLog), "shutdown-tail") {
		t.Fatalf("expected log flushed on Shutdown, err=%v raw=%s", err, string(rawLog))
	}
}

func BenchmarkTaskManagerAppendLogThroughput(b *testing.B) {
	dir := b.TempDir()
	tm := NewTaskManager(dir, true)
	defer tm.Shutdown()

	rec := &taskRecord{
		TaskID:    "bench-log",
		Command:   "bench",
		Cwd:       dir,
		Status:    "running",
		StartTime: time.Now().UnixMilli(),
	}
	tm.mu.Lock()
	tm.tasks[rec.TaskID] = rec
	tm.mu.Unlock()

	line := strings.Repeat("X", 256) + "\n"
	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tm.mu.Lock()
		tm.appendOutputLocked(rec, "stdout", line)
		tm.mu.Unlock()
	}
	b.StopTimer()
	tm.Flush()
}
