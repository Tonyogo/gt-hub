package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

func TestExecParseArgs(t *testing.T) {
	// 1. Flags before host + command flags preserved verbatim
	parsed, err := ParseExecArgs([]string{"-it", "-w", "/app", "-e", "A=1", "node-1", "ls", "-la", "--color=never"}, "")
	if err != nil {
		t.Fatalf("ParseExecArgs 1: %v", err)
	}
	if !parsed.Options.Interactive || !parsed.Options.TTY || parsed.Options.Workdir != "/app" {
		t.Fatalf("unexpected opts: %+v", parsed.Options)
	}
	if parsed.Options.Env["A"] != "1" {
		t.Fatalf("unexpected env: %+v", parsed.Options.Env)
	}
	if parsed.Host != "node-1" || parsed.FullCommand != "ls -la --color=never" {
		t.Fatalf("host=%q cmd=%q", parsed.Host, parsed.FullCommand)
	}

	// 2. -- separator preserves -v as command
	parsed, err = ParseExecArgs([]string{"node-1", "--", "-v"}, "")
	if err != nil {
		t.Fatalf("ParseExecArgs 2: %v", err)
	}
	if parsed.Host != "node-1" || parsed.FullCommand != "-v" {
		t.Fatalf("host=%q cmd=%q", parsed.Host, parsed.FullCommand)
	}

	// 3. -d --poll
	parsed, err = ParseExecArgs([]string{"-d", "--poll", "node-1", "uptime"}, "")
	if err != nil {
		t.Fatalf("ParseExecArgs 3: %v", err)
	}
	if !parsed.Options.Detach || parsed.Options.Mode != "poll" || parsed.FullCommand != "uptime" {
		t.Fatalf("unexpected detach/poll: %+v", parsed)
	}

	// 4. envMode=poll overridden by --stream
	parsed, err = ParseExecArgs([]string{"node-1", "echo", "hi"}, "poll")
	if err != nil || parsed.Options.Mode != "poll" {
		t.Fatalf("expected mode poll, got %+v err=%v", parsed.Options, err)
	}
	parsed, err = ParseExecArgs([]string{"--stream", "node-1", "echo", "hi"}, "poll")
	if err != nil || parsed.Options.Mode != "stream" {
		t.Fatalf("expected mode stream override, got %+v err=%v", parsed.Options, err)
	}

	// 5. Unknown flag before host fails
	if _, err := ParseExecArgs([]string{"--bogus", "node-1", "ls"}, ""); err == nil {
		t.Fatal("expected error for unknown flag before host")
	}

	// 6. Global flags (-s, -k, -c, --json) before host are parsed cleanly
	parsed, err = ParseExecArgs([]string{"-s", "http://127.0.0.1:9999", "-k", "sec", "-c", "prod", "--json", "-v", "node-1", "id"}, "")
	if err == nil {
		t.Fatal("-v is not a valid exec flag")
	}
	parsed, err = ParseExecArgs([]string{"-s", "http://127.0.0.1:9999", "-k", "sec", "-c", "prod", "--json", "--verbose", "node-1", "id"}, "")
	if err != nil {
		t.Fatalf("ParseExecArgs global flags: %v", err)
	}
	if parsed.Host != "node-1" || parsed.FullCommand != "id" || !parsed.Options.Verbose {
		t.Fatalf("unexpected global flag parse: %+v", parsed)
	}
}

func TestExecRunStreamStdinEofCapabilities(t *testing.T) {
	runCase := func(t *testing.T, stdinEofCapable bool) {
		t.Helper()
		var gotStart map[string]any
		var gotInput bytes.Buffer
		var gotEOFText bool
		var gotEOFBinary bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/terminal/exec-ws" {
				http.NotFound(w, r)
				return
			}
			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			defer conn.Close(1000, "")

			ctx := r.Context()
			isBin, data, err := conn.ReadMessage(ctx)
			if err != nil || isBin {
				return
			}
			_ = json.Unmarshal(data, &gotStart)

			_ = conn.SendText(ctx, `{"type":"exec_started","capabilities":{"stdinEof":`+map[bool]string{true: "true", false: "false"}[stdinEofCapable]+`}}`)

			for {
				isBin, msg, err := conn.ReadMessage(ctx)
				if err != nil {
					return
				}
				if isBin {
					if len(msg) == 1 && msg[0] == 0x04 {
						gotEOFBinary = true
						break
					}
					gotInput.Write(msg)
				} else {
					var ctrl map[string]any
					if json.Unmarshal(msg, &ctrl) == nil && ctrl["type"] == "exec_stdin_eof" {
						gotEOFText = true
						break
					}
				}
			}

			_ = conn.SendBinary(ctx, []byte("remote-out\n"))
			_ = conn.SendText(ctx, `{"type":"exec_exit","exitCode":42}`)
		}))
		defer srv.Close()

		var out, errBuf bytes.Buffer
		env := &ClientEnv{
			Server: srv.URL,
			Key:    "k",
			Streams: IOStreams{
				In:  strings.NewReader("stdin-data"),
				Out: &out,
				Err: &errBuf,
			},
		}
		code, err := RunStreamExec(context.Background(), env, "h1", "cat", ExecOptions{
			Interactive: true,
			TimeoutMs:   5000,
			Verbose:     true,
			Mode:        "stream",
		}, time.Now())
		if err != nil {
			t.Fatalf("RunStreamExec: %v", err)
		}
		if code != 42 {
			t.Fatalf("exit code = %d, want 42", code)
		}
		if gotStart["type"] != "exec_start" || gotStart["protocolVersion"] != float64(2) {
			t.Fatalf("unexpected exec_start: %+v", gotStart)
		}
		if gotInput.String() != "stdin-data" {
			t.Fatalf("stdin = %q, want stdin-data", gotInput.String())
		}
		if stdinEofCapable && (!gotEOFText || gotEOFBinary) {
			t.Fatalf("expected JSON exec_stdin_eof, got text=%v bin=%v", gotEOFText, gotEOFBinary)
		}
		if !stdinEofCapable && (!gotEOFBinary || gotEOFText) {
			t.Fatalf("expected binary 0x04 EOF, got text=%v bin=%v", gotEOFText, gotEOFBinary)
		}
		if out.String() != "remote-out\n" {
			t.Fatalf("stdout = %q, want remote-out\\n", out.String())
		}
		if !strings.Contains(errBuf.String(), "Command failed with code 42") {
			t.Fatalf("expected verbose footer in stderr, got %q", errBuf.String())
		}
	}

	t.Run("stdinEof true", func(t *testing.T) { runCase(t, true) })
	t.Run("stdinEof false", func(t *testing.T) { runCase(t, false) })
}

func TestExecRunPollAndFallbackBehavior(t *testing.T) {
	t.Run("detach and poll", func(t *testing.T) {
		var pollCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/hosts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/terminal/exec/h1":
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "taskId": "t-99"})
			case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/exec/h1/t-99":
				pollCount++
				if pollCount == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "status": "running", "stdout": "part1\n", "outputOffset": 6})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "status": "completed", "exitCode": 7, "stdout": "part2\n", "outputOffset": 12})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// Detach
		env, out, _ := newTestClientEnv(t, srv.URL, "k")
		if err := RunExec(context.Background(), env, []string{"-d", "node-1", "uptime"}, false); err != nil {
			t.Fatalf("RunExec detach: %v", err)
		}
		if !strings.Contains(out.String(), "t-99") {
			t.Fatalf("expected taskId in detach out: %q", out.String())
		}

		// HTTP fallback from non-WS server returns remote exitCode 7
		out.Reset()
		err := RunExec(context.Background(), env, []string{"--poll-interval", "5", "node-1", "echo", "hi"}, false)
		if ExitCode(err) != 7 {
			t.Fatalf("expected exit code 7, got %v", err)
		}
		if out.String() != "part1\npart2\n" {
			t.Fatalf("stdout = %q, want part1\\npart2\\n", out.String())
		}
	})

	t.Run("no fallback after execution started", func(t *testing.T) {
		var postHits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/terminal/hosts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
				})
			case "/api/terminal/exec-ws":
				conn, err := protocol.Accept(w, r, false)
				if err != nil {
					return
				}
				_, _, _ = conn.ReadMessage(r.Context())
				_ = conn.SendText(r.Context(), `{"type":"exec_started","capabilities":{"stdinEof":true}}`)
				// Abrupt close without exec_exit after exec_started
				_ = conn.Close(1011, "boom")
			case "/api/terminal/exec/h1":
				postHits++
				http.Error(w, "should not fallback", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		env, _, _ := newTestClientEnv(t, srv.URL, "k")
		env.Streams.In = io.NopCloser(strings.NewReader(""))
		err := RunExec(context.Background(), env, []string{"node-1", "sleep", "5"}, false)
		if ExitCode(err) != 1 || postHits != 0 {
			t.Fatalf("must not fallback after exec_started: err=%v postHits=%d", err, postHits)
		}
	})
}

func TestPollExecChecksCtxOnLastRetry(t *testing.T) {
	var killed atomic.Bool
	var hits atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/kill") {
			killed.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
			return
		}
		if r.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "taskId": "t-retry"})
			return
		}
		if hits.Add(1) >= 1 {
			cancel()
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	env, _, _ := newTestClientEnv(t, srv.URL, "k")
	code, err := runPollExecWithStdin(ctx, env, "h1", "echo hi", ExecOptions{Mode: "poll", PollIntervalMs: 10}, nil, time.Now(), false)
	if err != nil || code != 130 {
		t.Fatalf("expected (130, nil), got (%d, %v)", code, err)
	}
	if !killed.Load() {
		t.Fatal("expected SIGTERM kill request on ctx cancel")
	}
}

func TestExecFirstSIGINTForwardsAndAllowsTrapExitZero(t *testing.T) {
	origNotify, origStop := execSignalNotify, execSignalStop
	defer func() {
		execSignalNotify = origNotify
		execSignalStop = origStop
	}()

	sigTargetCh := make(chan chan<- os.Signal, 1)
	execSignalNotify = func(c chan<- os.Signal, _ ...os.Signal) {
		select {
		case sigTargetCh <- c:
		default:
		}
	}
	execSignalStop = func(chan<- os.Signal) {}

	killCh := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/exec-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(1000, "")

		ctx := r.Context()
		_, _, err = conn.ReadMessage(ctx)
		if err != nil {
			return
		}
		_ = conn.SendText(ctx, `{"type":"exec_started","capabilities":{"stdinEof":true}}`)

		for {
			isBin, msg, rErr := conn.ReadMessage(ctx)
			if rErr != nil {
				return
			}
			if !isBin {
				var ctrl map[string]any
				if json.Unmarshal(msg, &ctrl) == nil && ctrl["type"] == "exec_kill" {
					sig, _ := ctrl["signal"].(string)
					killCh <- sig
					_ = conn.SendBinary(ctx, []byte("trapped\n"))
					_ = conn.SendText(ctx, `{"type":"exec_exit","exitCode":0}`)
					return
				}
			}
		}
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	env := &ClientEnv{
		Server: srv.URL,
		Key:    "k",
		Streams: IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &errBuf,
		},
	}

	type result struct {
		code int
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		code, err := RunStreamExec(context.Background(), env, "h1", "trap 'exit 0' INT; sleep 5", ExecOptions{
			TimeoutMs: 5000,
			Mode:      "stream",
		}, time.Now())
		resCh <- result{code: code, err: err}
	}()

	var ch chan<- os.Signal
	select {
	case ch = <-sigTargetCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for signal listener registration")
	}
	ch <- os.Interrupt

	select {
	case sig := <-killCh:
		if sig != "SIGINT" {
			t.Fatalf("forwarded signal = %q, want SIGINT", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for exec_kill(SIGINT)")
	}

	select {
	case res := <-resCh:
		if res.err != nil || res.code != 0 {
			t.Fatalf("RunStreamExec = (%d, %v), want (0, nil)", res.code, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunStreamExec return")
	}
	if out.String() != "trapped\n" {
		t.Fatalf("stdout = %q, want trapped\\n", out.String())
	}
}

func TestExecSecondSIGINTExits130AndSIGTERMExits143(t *testing.T) {
	origNotify, origStop := execSignalNotify, execSignalStop
	defer func() {
		execSignalNotify = origNotify
		execSignalStop = origStop
	}()

	runCase := func(t *testing.T, signals []os.Signal, wantKill string, wantCode int) {
		t.Helper()
		sigTargetCh := make(chan chan<- os.Signal, 1)
		execSignalNotify = func(c chan<- os.Signal, _ ...os.Signal) {
			select {
			case sigTargetCh <- c:
			default:
			}
		}
		execSignalStop = func(chan<- os.Signal) {}

		killCh := make(chan string, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/terminal/exec-ws" {
				http.NotFound(w, r)
				return
			}
			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			defer conn.Close(1000, "")

			ctx := r.Context()
			_, _, err = conn.ReadMessage(ctx)
			if err != nil {
				return
			}
			_ = conn.SendText(ctx, `{"type":"exec_started","capabilities":{"stdinEof":true}}`)
			for {
				isBin, msg, rErr := conn.ReadMessage(ctx)
				if rErr != nil {
					return
				}
				if !isBin {
					var ctrl map[string]any
					if json.Unmarshal(msg, &ctrl) == nil && ctrl["type"] == "exec_kill" {
						sig, _ := ctrl["signal"].(string)
						killCh <- sig
					}
				}
			}
		}))
		defer srv.Close()

		pr, pw := io.Pipe()
		defer pw.Close()
		var out, errBuf bytes.Buffer
		env := &ClientEnv{
			Server: srv.URL,
			Key:    "k",
			Streams: IOStreams{
				In:  pr,
				Out: &out,
				Err: &errBuf,
			},
		}

		type result struct {
			code int
			err  error
		}
		resCh := make(chan result, 1)
		go func() {
			code, err := RunStreamExec(context.Background(), env, "h1", "sleep 60", ExecOptions{
				Interactive: true,
				TimeoutMs:   5000,
				Mode:        "stream",
			}, time.Now())
			resCh <- result{code: code, err: err}
		}()

		var ch chan<- os.Signal
		select {
		case ch = <-sigTargetCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for signal listener registration")
		}

		ch <- signals[0]
		select {
		case sig := <-killCh:
			if sig != wantKill {
				t.Fatalf("first forwarded signal = %q, want %q", sig, wantKill)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for exec_kill(%s)", wantKill)
		}

		if len(signals) > 1 {
			ch <- signals[1]
		}

		select {
		case res := <-resCh:
			if res.err != nil || res.code != wantCode {
				t.Fatalf("RunStreamExec = (%d, %v), want (%d, nil)", res.code, res.err, wantCode)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for RunStreamExec forced exit")
		}
	}

	t.Run("double SIGINT exits 130", func(t *testing.T) {
		runCase(t, []os.Signal{os.Interrupt, os.Interrupt}, "SIGINT", 130)
	})
	t.Run("SIGTERM exits 143", func(t *testing.T) {
		runCase(t, []os.Signal{syscall.SIGTERM}, "SIGTERM", 143)
	})
}

func TestExecFallbackTimerRestoreTerminalNoRace(t *testing.T) {
	origDelay := execFallbackDelay
	defer func() {
		execFallbackDelay = origDelay
	}()
	execFallbackDelay = 5 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/exec-ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := protocol.Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(1000, "")
		_, _, _ = conn.ReadMessage(r.Context())
		// Legacy hub: omit exec_started so fallbackTimer races with exit/restoreTerminal.
		time.Sleep(5 * time.Millisecond)
		_ = conn.SendText(r.Context(), `{"type":"exec_exit","exitCode":0}`)
	}))
	defer srv.Close()

	for i := 0; i < 8; i++ {
		pr, pw := io.Pipe()
		var out syncWriterBuffer
		var errBuf syncWriterBuffer
		env := &ClientEnv{
			Server: srv.URL,
			Key:    "k",
			Streams: IOStreams{
				In:  pr,
				Out: &out,
				Err: &errBuf,
			},
		}
		code, err := RunInteractiveExec(context.Background(), env, "h1", "sh", ExecOptions{
			Interactive: true,
			TTY:         true,
			TimeoutMs:   5000,
			Mode:        "stream",
		})
		_ = pw.Close()
		if err != nil || code != 0 {
			t.Fatalf("iter %d: RunInteractiveExec = (%d, %v), want (0, nil)", i, code, err)
		}
	}
}

type syncWriterBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncWriterBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}
