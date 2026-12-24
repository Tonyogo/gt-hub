package agent

import (
	"bytes"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestClampTermSize(t *testing.T) {
	cases := []struct {
		inCols, inRows     int
		wantCols, wantRows int
	}{
		{0, 0, 80, 24},
		{-5, -10, 80, 24},
		{2, 1, 10, 5},
		{999, 999, 500, 200},
		{120, 40, 120, 40},
	}
	for _, tc := range cases {
		gotCols, gotRows := ClampTermSize(tc.inCols, tc.inRows)
		if gotCols != tc.wantCols || gotRows != tc.wantRows {
			t.Fatalf("ClampTermSize(%d, %d) = (%d, %d), want (%d, %d)",
				tc.inCols, tc.inRows, gotCols, gotRows, tc.wantCols, tc.wantRows)
		}
	}
}

func TestIsPIDAlive(t *testing.T) {
	if !IsPIDAlive(os.Getpid()) {
		t.Fatalf("expected current PID %d to be alive", os.Getpid())
	}
	if IsPIDAlive(0) {
		t.Fatal("expected PID 0 not to be alive")
	}
	if IsPIDAlive(-1) {
		t.Fatal("expected PID -1 not to be alive")
	}
}

func TestSpawnPipeEchoAndExitCode(t *testing.T) {
	p, err := SpawnPipe(SpawnOptions{
		Command: "echo pipe-out && echo pipe-err >&2 && exit 7",
		TTY:     false,
	})
	if err != nil {
		t.Fatalf("SpawnPipe: %v", err)
	}
	out, readErr := io.ReadAll(p)
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	code, waitErr := p.Wait()
	if waitErr != nil {
		t.Fatalf("Wait: %v", waitErr)
	}
	if code != 7 {
		t.Fatalf("exit code = %d, want 7 (out=%q)", code, string(out))
	}
	s := string(out)
	if !strings.Contains(s, "pipe-out") || !strings.Contains(s, "pipe-err") {
		t.Fatalf("expected merged stdout/stderr, got %q", s)
	}
}

func readAllWithTimeout(t *testing.T, p PtyProcess, timeout time.Duration) []byte {
	t.Helper()
	type res struct {
		data []byte
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(p)
		ch <- res{data: b, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("ReadAll: %v", r.err)
		}
		return r.data
	case <-time.After(timeout):
		_ = p.Kill("SIGKILL")
		t.Fatalf("timed out after %v waiting for pipe EOF (pid=%d)", timeout, p.PID())
		return nil
	}
}

func TestSpawnPipeStdinCloseAndNormalization(t *testing.T) {
	catCmd, catEnv := testCatCmd()

	// 1. CloseStdin triggers EOF on cat
	p, err := SpawnPipe(SpawnOptions{
		Command: catCmd,
		Env:     catEnv,
		TTY:     false,
	})
	if err != nil {
		t.Fatalf("SpawnPipe(cat): %v", err)
	}
	if _, err := p.Write([]byte("hello-stdin\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin: %v", err)
	}
	out := readAllWithTimeout(t, p, 5*time.Second)
	code, err := p.Wait()
	if err != nil || code != 0 {
		t.Fatalf("Wait = (%d, %v), want (0, nil)", code, err)
	}
	if strings.TrimSpace(string(out)) != "hello-stdin" {
		t.Fatalf("got %q, want hello-stdin", string(out))
	}

	// 2. TTY=true && RawBinaryStdin=false normalizes \r -> \n and closes on 0x04
	pTTY, err := SpawnPipe(SpawnOptions{
		Command:        catCmd,
		Env:            catEnv,
		TTY:            true,
		RawBinaryStdin: false,
	})
	if err != nil {
		t.Fatalf("SpawnPipe(tty pipe): %v", err)
	}
	if _, err := pTTY.Write([]byte("line1\r")); err != nil {
		t.Fatalf("Write line1: %v", err)
	}
	if _, err := pTTY.Write([]byte{0x04}); err != nil {
		t.Fatalf("Write 0x04: %v", err)
	}
	outTTY := readAllWithTimeout(t, pTTY, 5*time.Second)
	_, _ = pTTY.Wait()
	if !bytes.Contains(outTTY, []byte("line1\n")) {
		t.Fatalf("expected \\r normalized to \\n, got %q", outTTY)
	}

	// 3. RawBinaryStdin=true preserves \r intact and does not close on 0x04
	pRaw, err := SpawnPipe(SpawnOptions{
		Command:        catCmd,
		Env:            catEnv,
		TTY:            false,
		RawBinaryStdin: true,
	})
	if err != nil {
		t.Fatalf("SpawnPipe(raw): %v", err)
	}
	payload := []byte{'a', '\r', 0x04, 'b'}
	if _, err := pRaw.Write(payload); err != nil {
		t.Fatalf("Write raw: %v", err)
	}
	if err := pRaw.CloseStdin(); err != nil {
		t.Fatalf("CloseStdin raw: %v", err)
	}
	outRaw := readAllWithTimeout(t, pRaw, 5*time.Second)
	_, _ = pRaw.Wait()
	if !bytes.Equal(outRaw, payload) {
		t.Fatalf("raw stdin mismatch: got %x, want %x", outRaw, payload)
	}
}

func TestSpawnPipeCtrlC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT pipe signal test is Unix-specific")
	}
	p, err := SpawnPipe(SpawnOptions{
		Command:        "sleep 10",
		TTY:            true,
		RawBinaryStdin: false,
	})
	if err != nil {
		t.Fatalf("SpawnPipe(sleep): %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := p.Write([]byte{0x03}); err != nil {
		t.Fatalf("Write Ctrl+C: %v", err)
	}
	done := make(chan int, 1)
	go func() {
		_, _ = io.ReadAll(p)
		code, _ := p.Wait()
		done <- code
	}()
	select {
	case code := <-done:
		if code == 0 {
			t.Fatalf("expected non-zero exit code after SIGINT, got %d", code)
		}
	case <-time.After(3 * time.Second):
		_ = p.Kill("SIGKILL")
		t.Fatal("timed out waiting for SIGINT termination")
	}
}

func TestSpawnPTYUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix PTY test")
	}
	p, driver, err := SpawnPTY(SpawnOptions{
		Command: "/bin/sh",
		Cols:    80,
		Rows:    24,
		TTY:     true,
	})
	if err != nil {
		t.Fatalf("SpawnPTY: %v", err)
	}
	if driver != "pty" {
		t.Fatalf("driver = %q, want pty", driver)
	}
	if err := p.Resize(120, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if _, err := p.Write([]byte("echo pty-ok\nexit\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		tmp := make([]byte, 1024)
		for {
			n, rErr := p.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
			}
			if rErr != nil {
				done <- rErr
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = p.Kill("SIGKILL")
		t.Fatalf("timed out reading PTY output; got so far: %q", buf.String())
	}

	code, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("PTY exit code = %d, want 0", code)
	}
	if !strings.Contains(buf.String(), "pty-ok") {
		t.Fatalf("expected pty-ok in output, got %q", buf.String())
	}
}

func TestBuildWindowsShellCmdLine(t *testing.T) {
	cases := []struct {
		name    string
		shell   string
		command string
		want    string
	}{
		{
			name:    "empty command cmd.exe",
			shell:   "cmd.exe",
			command: "",
			want:    "cmd.exe",
		},
		{
			name:    "whitespace command with spaces in shell path",
			shell:   `C:\Program Files\Git\cmd.exe`,
			command: "   ",
			want:    `"C:\Program Files\Git\cmd.exe"`,
		},
		{
			name:    "already quoted shell path with empty command",
			shell:   `"C:\Program Files\Git\cmd.exe"`,
			command: "",
			want:    `"C:\Program Files\Git\cmd.exe"`,
		},
		{
			name:    "cmd.exe preserves internal double quotes",
			shell:   "cmd.exe",
			command: `echo "a b" & echo "c"`,
			want:    `cmd.exe /s /c "echo "a b" & echo "c""`,
		},
		{
			name:    "pwsh path with spaces and empty command",
			shell:   `C:\Program Files\PowerShell\7\pwsh.exe`,
			command: "",
			want:    `"C:\Program Files\PowerShell\7\pwsh.exe"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildWindowsShellCmdLine(tc.shell, tc.command); got != tc.want {
				t.Fatalf("buildWindowsShellCmdLine(%q, %q) = %q, want %q", tc.shell, tc.command, got, tc.want)
			}
		})
	}

	prog, args := buildShellCmdAndArgsForOS(`Write-Host "hi"`, "powershell.exe", "windows")
	if prog != "powershell.exe" || len(args) != 2 || args[0] != "-Command" || args[1] != `Write-Host "hi"` {
		t.Fatalf("powershell command args = (%q, %#v), want (powershell.exe, [-Command Write-Host \"hi\"])", prog, args)
	}
	prog, args = buildShellCmdAndArgsForOS("", "powershell.exe", "windows")
	if prog != "powershell.exe" || args != nil {
		t.Fatalf("powershell interactive args = (%q, %#v), want (powershell.exe, nil)", prog, args)
	}
	prog, args = buildShellCmdAndArgsForOS("cmd.exe", "cmd.exe", "windows")
	if prog != "cmd.exe" || args != nil {
		t.Fatalf("cmd interactive args = (%q, %#v), want (cmd.exe, nil)", prog, args)
	}
}

func TestUnixPTYKillClosesPTMXWithChildHoldingSlave(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}
	p, drv, err := SpawnPTY(SpawnOptions{
		Command: "sleep 30 & exit 0",
		TTY:     true,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("SpawnPTY: %v", err)
	}
	if drv != "pty" {
		t.Skipf("got driver %s", drv)
	}
	time.Sleep(80 * time.Millisecond)
	_ = p.Kill("SIGKILL")

	readDone := make(chan struct{})
	go func() {
		buf := make([]byte, 128)
		for {
			if _, err := p.Read(buf); err != nil {
				close(readDone)
				return
			}
		}
	}()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ptmx Read did not unblock after Kill(SIGKILL)")
	}
}
