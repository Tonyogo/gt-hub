package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/coder/websocket"
	"golang.org/x/term"
)

type ExecOptions struct {
	Detach         bool
	Workdir        string
	TimeoutMs      int
	Verbose        bool
	PollIntervalMs int
	Env            map[string]string
	Interactive    bool
	TTY            bool
	Mode           string // "stream" or "poll"
}

type ExecParsedArgs struct {
	Host         string
	FullCommand  string
	CommandParts []string
	Options      ExecOptions
}

type streamExecError struct {
	msg               string
	allowHTTPFallback bool
	statusCode        int
}

func (e *streamExecError) Error() string {
	return e.msg
}

func ParseExecArgs(args []string, envMode string) (ExecParsedArgs, error) {
	mode := "stream"
	if strings.EqualFold(strings.TrimSpace(envMode), "poll") {
		mode = "poll"
	}

	opts := ExecOptions{
		TimeoutMs:      300000,
		PollIntervalMs: 500,
		Env:            map[string]string{},
		Mode:           mode,
	}

	var host string
	var commandParts []string

	hasDoubleDash := false
	for _, a := range args {
		if a == "--" {
			hasDoubleDash = true
			break
		}
	}

	nextVal := func(i *int, flag string) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("Missing value for option: %s", flag)
		}
		*i++
		return args[*i], nil
	}

	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			if host == "" && i < len(args) {
				host = args[i]
				i++
			}
			break
		}

		switch {
		case a == "-d" || a == "--detach" || a == "-a" || a == "--async":
			opts.Detach = true
		case a == "--poll":
			opts.Mode = "poll"
		case a == "--stream":
			opts.Mode = "stream"
		case a == "--verbose":
			opts.Verbose = true
		case a == "-q" || a == "--quiet" || a == "--json":
			// Retained / parsed at CLI boundary
		case a == "-it" || a == "-ti":
			opts.Interactive = true
			opts.TTY = true
		case a == "-i" || a == "--interactive" || a == "--stdin":
			opts.Interactive = true
		case a == "-t" || a == "--tty":
			opts.TTY = true
		case a == "-s" || a == "--server" || a == "-k" || a == "--key" || a == "-c" || a == "--context":
			if _, err := nextVal(&i, a); err != nil {
				return ExecParsedArgs{}, err
			}
		case strings.HasPrefix(a, "--server=") || strings.HasPrefix(a, "--key=") || strings.HasPrefix(a, "--context="):
			// Handled at CLI boundary
		case a == "-w" || a == "--workdir" || a == "--cwd":
			v, err := nextVal(&i, a)
			if err != nil {
				return ExecParsedArgs{}, err
			}
			opts.Workdir = v
		case strings.HasPrefix(a, "-w="):
			opts.Workdir = a[3:]
		case strings.HasPrefix(a, "--workdir="):
			opts.Workdir = a[10:]
		case strings.HasPrefix(a, "--cwd="):
			opts.Workdir = a[6:]
		case a == "--timeout":
			v, err := nextVal(&i, a)
			if err != nil {
				return ExecParsedArgs{}, err
			}
			if n, pErr := strconv.Atoi(v); pErr == nil {
				opts.TimeoutMs = n
			}
		case strings.HasPrefix(a, "--timeout="):
			if n, pErr := strconv.Atoi(a[10:]); pErr == nil {
				opts.TimeoutMs = n
			}
		case a == "--poll-interval":
			v, err := nextVal(&i, a)
			if err != nil {
				return ExecParsedArgs{}, err
			}
			if n, pErr := strconv.Atoi(v); pErr == nil {
				opts.PollIntervalMs = n
			}
		case strings.HasPrefix(a, "--poll-interval="):
			if n, pErr := strconv.Atoi(a[16:]); pErr == nil {
				opts.PollIntervalMs = n
			}
		case a == "-e" || a == "--env":
			pair, err := nextVal(&i, a)
			if err != nil {
				return ExecParsedArgs{}, err
			}
			if eq := strings.IndexByte(pair, '='); eq != -1 {
				opts.Env[strings.TrimSpace(pair[:eq])] = strings.TrimSpace(pair[eq+1:])
			}
		case strings.HasPrefix(a, "-e="):
			pair := a[3:]
			if eq := strings.IndexByte(pair, '='); eq != -1 {
				opts.Env[strings.TrimSpace(pair[:eq])] = strings.TrimSpace(pair[eq+1:])
			}
		case strings.HasPrefix(a, "-"):
			return ExecParsedArgs{}, fmt.Errorf("Unknown option before host: %s", a)
		case host == "":
			host = a
			if !hasDoubleDash {
				i++
				goto phase2
			}
		default:
			commandParts = append(commandParts, a)
			i++
			goto phase2
		}
		i++
	}

phase2:
	if i < len(args) && args[i] == "--" {
		i++
	}
	for i < len(args) {
		commandParts = append(commandParts, args[i])
		i++
	}

	var fullCommand string
	if len(commandParts) == 1 {
		fullCommand = strings.TrimSpace(commandParts[0])
	} else if len(commandParts) > 1 {
		quoted := make([]string, len(commandParts))
		for idx, part := range commandParts {
			quoted[idx] = QuoteShellArg(part)
		}
		fullCommand = strings.TrimSpace(strings.Join(quoted, " "))
	}

	return ExecParsedArgs{
		Host:         host,
		FullCommand:  fullCommand,
		CommandParts: commandParts,
		Options:      opts,
	}, nil
}

func currentTerminalSize() (cols, rows int) {
	cols, rows = 80, 24
	if c, r, err := term.GetSize(int(os.Stdout.Fd())); err == nil && c > 0 && r > 0 {
		return c, r
	}
	return cols, rows
}

func RunStreamExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions, startTime time.Time) (int, error) {
	return runExecWS(ctx, c, hostID, fullCommand, opts, startTime, false)
}

func RunInteractiveExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions) (int, error) {
	return runExecWS(ctx, c, hostID, fullCommand, opts, time.Now(), true)
}

var (
	execSignalNotify   = signal.Notify
	execSignalStop     = signal.Stop
	execFallbackDelay  = 3 * time.Second
	execHBInterval     = 15 * time.Second
	execHBTimeout      = 45 * time.Second
	execHBWriteTimeout = 5 * time.Second
)

func runExecWS(
	ctx context.Context,
	c *ClientEnv,
	hostID, fullCommand string,
	opts ExecOptions,
	startTime time.Time,
	interactiveMode bool,
) (int, error) {
	streams := c.streams()
	wsURL, err := ResolveWsEndpointURL(c.Server, "/api/terminal/exec-ws", map[string]string{
		"hostId": hostID,
	})
	if err != nil {
		return 1, &streamExecError{msg: err.Error(), allowHTTPFallback: !interactiveMode}
	}

	headers := http.Header{}
	if c.Key != "" {
		headers.Set("x-admin-key", c.Key)
	}

	conn, resp, err := protocol.Dial(ctx, wsURL, headers, false)
	if err != nil {
		statusCode := 0
		allowFallback := !interactiveMode
		if resp != nil {
			statusCode = resp.StatusCode
			if resp.Body != nil {
				resp.Body.Close()
			}
			if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests {
				allowFallback = false
			}
		}
		if interactiveMode {
			fmt.Fprintf(streams.Err, "\n[Error] Connection error: %v\n", err)
			return 1, nil
		}
		return 1, &streamExecError{
			msg:               fmt.Sprintf("WebSocket connection failed: %v", err),
			allowHTTPFallback: allowFallback,
			statusCode:        statusCode,
		}
	}
	wsCtx, cancelWS := context.WithCancel(ctx)
	var hbWG sync.WaitGroup
	defer func() {
		cancelWS()
		hbWG.Wait()
		_ = conn.Close(websocket.StatusNormalClosure, "Done")
	}()

	// Restore terminal state if interactive + TTY raw mode is enabled
	var (
		termMu      sync.Mutex
		rawState    *term.State
		stdinFD     int
		restoreOnce sync.Once
	)
	restoreTerminal := func() {
		restoreOnce.Do(func() {
			termMu.Lock()
			st := rawState
			fd := stdinFD
			termMu.Unlock()
			if st != nil {
				_ = term.Restore(fd, st)
			}
			if interactiveMode && opts.TTY {
				_, _ = io.WriteString(streams.Out, "\x1b[?25h\x1b[0m")
			}
		})
	}
	defer restoreTerminal()

	cols, rows := currentTerminalSize()
	useTTY := interactiveMode && opts.TTY
	startPayload := map[string]any{
		"type":            "exec_start",
		"protocolVersion": protocol.ProtocolVersion,
		"command":         fullCommand,
		"cwd":             opts.Workdir,
		"env":             opts.Env,
		"timeoutMs":       opts.TimeoutMs,
		"tty":             useTTY,
		"interactive":     interactiveMode || opts.Interactive,
		"cols":            cols,
		"rows":            rows,
	}
	if opts.Workdir == "" {
		delete(startPayload, "cwd")
	}

	rawStart, _ := json.Marshal(startPayload)
	if err := conn.SendText(wsCtx, string(rawStart)); err != nil {
		return 1, &streamExecError{msg: err.Error(), allowHTTPFallback: !interactiveMode}
	}

	// Signal forwarding (SIGINT / SIGTERM)
	var (
		sigMu          sync.Mutex
		sigExitCode    int
		sigForceClosed bool
	)
	sigCh := make(chan os.Signal, 2)
	execSignalNotify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer execSignalStop(sigCh)

	go func() {
		sigintCount := 0
		for {
			select {
			case <-wsCtx.Done():
				return
			case sig := <-sigCh:
				sigName := "SIGINT"
				if sig == syscall.SIGTERM {
					sigName = "SIGTERM"
				}
				if sig == os.Interrupt {
					sigintCount++
					if sigintCount >= 2 {
						sigMu.Lock()
						sigExitCode = 130
						sigForceClosed = true
						sigMu.Unlock()
						restoreTerminal()
						cancelWS()
						return
					}
				}
				killMsg, _ := json.Marshal(map[string]any{
					"type":   "exec_kill",
					"signal": sigName,
				})
				sendCtx, cancelSend := context.WithTimeout(context.Background(), 1*time.Second)
				_ = conn.SendText(sendCtx, string(killMsg))
				cancelSend()
				if sig == syscall.SIGTERM {
					sigMu.Lock()
					sigExitCode = 143
					sigForceClosed = true
					sigMu.Unlock()
					restoreTerminal()
					// Perform a graceful WS close handshake so exec_kill is not dropped by a TCP RST
					// when unread frames (e.g. exec_started) sit in the receive buffer on Windows.
					graceTimer := time.AfterFunc(250*time.Millisecond, cancelWS)
					_ = conn.Close(websocket.StatusNormalClosure, "SIGTERM")
					graceTimer.Stop()
					cancelWS()
					return
				}
			}
		}
	}()

	var (
		activityMu           sync.Mutex
		lastActivity         = time.Now()
		execStarted          bool
		receivedServerOutput bool
		stdinBytesSent       int64
		eofOnce              sync.Once
		inputOnce            sync.Once
		supportsStdinEof     bool
	)

	touchActivity := func() {
		activityMu.Lock()
		lastActivity = time.Now()
		activityMu.Unlock()
	}
	hasExecutionStarted := func() bool {
		activityMu.Lock()
		defer activityMu.Unlock()
		return execStarted || stdinBytesSent > 0 || receivedServerOutput
	}

	// Heartbeat goroutine (15s ping / 45s idle timeout)
	hbInterval, hbTimeout, hbWriteTimeout := execHBInterval, execHBTimeout, execHBWriteTimeout
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wsCtx.Done():
				return
			case <-ticker.C:
				activityMu.Lock()
				idle := time.Since(lastActivity)
				activityMu.Unlock()
				if idle > hbTimeout {
					_ = conn.CloseNow()
					cancelWS()
					return
				}
				writeCtx, writeCancel := context.WithTimeout(wsCtx, hbWriteTimeout)
				err := conn.SendText(writeCtx, `{"type":"ping"}`)
				writeCancel()
				if err != nil {
					_ = conn.CloseNow()
					cancelWS()
					return
				}
			}
		}
	}()

	if interactiveMode && opts.TTY {
		go watchResize(wsCtx, func(newCols, newRows int) {
			msg, _ := json.Marshal(map[string]any{
				"type": "resize",
				"cols": newCols,
				"rows": newRows,
			})
			_ = conn.SendText(wsCtx, string(msg))
		})
	}

	sendEOF := func() {
		eofOnce.Do(func() {
			if supportsStdinEof {
				_ = conn.SendText(wsCtx, `{"type":"exec_stdin_eof"}`)
			} else {
				_ = conn.SendBinary(wsCtx, []byte{0x04})
			}
		})
	}

	startInputPipeline := func(stdinEofCapable bool) {
		inputOnce.Do(func() {
			supportsStdinEof = stdinEofCapable
			shouldPipeStdin := interactiveMode || opts.Interactive || !streams.IsTTY
			if !shouldPipeStdin || streams.In == nil {
				sendEOF()
				return
			}

			if interactiveMode && opts.TTY && streams.IsTTY {
				if f, ok := streams.In.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
					fd := int(f.Fd())
					if st, rErr := term.MakeRaw(fd); rErr == nil {
						termMu.Lock()
						stdinFD = fd
						rawState = st
						termMu.Unlock()
					}
				}
			}

			go func() {
				buf := make([]byte, 32*1024)
				for {
					n, rErr := streams.In.Read(buf)
					if n > 0 {
						chunk := make([]byte, n)
						copy(chunk, buf[:n])
						activityMu.Lock()
						stdinBytesSent += int64(n)
						activityMu.Unlock()
						if sErr := conn.SendBinary(wsCtx, chunk); sErr != nil {
							return
						}
					}
					if rErr != nil {
						if !interactiveMode || !opts.TTY || !streams.IsTTY {
							sendEOF()
						}
						return
					}
				}
			}()
		})
	}

	// 3s fallback for legacy Hubs that omit exec_started
	fallbackTimer := time.AfterFunc(execFallbackDelay, func() {
		select {
		case <-wsCtx.Done():
			return
		default:
			startInputPipeline(false)
		}
	})
	defer fallbackTimer.Stop()

	for {
		isBin, data, err := conn.ReadMessage(wsCtx)
		if err != nil {
			sigMu.Lock()
			forced := sigForceClosed
			forcedCode := sigExitCode
			sigMu.Unlock()
			if forced {
				return forcedCode, nil
			}
			if ctx.Err() != nil {
				return 130, nil
			}
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) {
				if closeErr.Code == websocket.StatusPolicyViolation {
					if closeErr.Reason != "" && !strings.Contains(closeErr.Reason, "Host is offline") {
						fmt.Fprintf(streams.Err, "\n[%s] Connection closed: %s\n", hostID, closeErr.Reason)
					}
					return 1, nil
				}
				if closeErr.Code == websocket.StatusNormalClosure && hasExecutionStarted() {
					return 0, nil
				}
			}
			if interactiveMode {
				fmt.Fprintf(streams.Err, "\n[Connection Closed] %v\n", err)
				return 1, nil
			}
			if !hasExecutionStarted() {
				return 1, &streamExecError{msg: err.Error(), allowHTTPFallback: true}
			}
			return 1, &streamExecError{
				msg:               fmt.Sprintf("WebSocket disconnected after exec_started: %v", err),
				allowHTTPFallback: false,
			}
		}

		touchActivity()
		if isBin {
			activityMu.Lock()
			receivedServerOutput = true
			activityMu.Unlock()
			_, _ = streams.Out.Write(data)
			continue
		}

		str := string(data)
		if strings.Contains(str, "[Host Offline]") || strings.Contains(str, "[Agent Disconnected]") {
			_, _ = io.WriteString(streams.Err, str)
			continue
		}

		var ctrl map[string]any
		if json.Unmarshal(data, &ctrl) == nil && ctrl != nil {
			switch stringField(ctrl, "type") {
			case "exec_started":
				fallbackTimer.Stop()
				activityMu.Lock()
				execStarted = true
				activityMu.Unlock()
				stdinEofCapable := false
				if caps, ok := ctrl["capabilities"].(map[string]any); ok {
					stdinEofCapable, _ = caps["stdinEof"].(bool)
				}
				startInputPipeline(stdinEofCapable)
				continue
			case "pong":
				continue
			case "exec_error":
				if errMsg := stringField(ctrl, "error"); errMsg != "" {
					if interactiveMode {
						fmt.Fprintf(streams.Err, "\n[Error] %s\n", errMsg)
					} else {
						fmt.Fprintf(streams.Err, "[%s] Execution error: %s\n", hostID, errMsg)
					}
				}
				code := 1
				if ec, ok := numInt64(ctrl["exitCode"]); ok {
					code = int(ec)
				}
				return code, nil
			case "exec_exit":
				code := 0
				if ec, ok := numInt64(ctrl["exitCode"]); ok {
					code = int(ec)
				}
				if !interactiveMode && opts.Verbose {
					dur := time.Since(startTime).Seconds()
					if code == 0 {
						fmt.Fprintf(streams.Err, "<<< [%s] Command completed with code 0 (took %.2fs)\n", hostID, dur)
					} else {
						fmt.Fprintf(streams.Err, "<<< [%s] Command failed with code %d (took %.2fs)\n", hostID, code, dur)
					}
				}
				return code, nil
			}
		}

		activityMu.Lock()
		receivedServerOutput = true
		activityMu.Unlock()
		_, _ = streams.Out.Write(data)
	}
}

func RunPollExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions, jsonOut bool) (int, error) {
	return runPollExecWithStdin(ctx, c, hostID, fullCommand, opts, nil, time.Now(), jsonOut)
}

func runPollExecWithStdin(
	ctx context.Context,
	c *ClientEnv,
	hostID, fullCommand string,
	opts ExecOptions,
	stdinPayload *string,
	startTime time.Time,
	jsonOut bool,
) (int, error) {
	streams := c.streams()
	body := map[string]any{
		"command":   fullCommand,
		"timeoutMs": opts.TimeoutMs,
		"env":       opts.Env,
	}
	if opts.Workdir != "" {
		body["cwd"] = opts.Workdir
	}
	if stdinPayload != nil {
		body["stdin"] = *stdinPayload
	}

	endpoint := "/api/terminal/exec/" + url.PathEscape(hostID)
	startRes, err := c.Request(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return 1, fmt.Errorf("Failed to execute on [%s]: %v", hostID, err)
	}
	if startRes.Data == nil || startRes.Data["success"] != true {
		return 1, fmt.Errorf("Error starting task on [%s]: %s", hostID, startRes.ErrorText())
	}

	taskID := stringField(startRes.Data, "taskId")
	if opts.Detach {
		if jsonOut {
			enc := json.NewEncoder(streams.Out)
			enc.SetIndent("", "  ")
			_ = enc.Encode(startRes.Data)
		} else {
			fmt.Fprintln(streams.Out, taskID)
			fmt.Fprintf(streams.Out, "Run 'gt task logs -f %s %s' to follow logs.\n", hostID, taskID)
		}
		return 0, nil
	}

	pollInterval := time.Duration(opts.PollIntervalMs) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}

	var offset int64
	consecutiveErrors := 0
	const maxConsecutiveErrors = 30

	for {
		if ctx.Err() != nil {
			fmt.Fprintf(streams.Err, "\n[Interrupted] Terminating remote task [%s]...\n", taskID)
			killCtx, cancelKill := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = c.Request(killCtx, http.MethodPost, fmt.Sprintf("/api/terminal/exec/%s/%s/kill", url.PathEscape(hostID), url.PathEscape(taskID)), map[string]any{"signal": "SIGTERM"})
			cancelKill()
			return 130, nil
		}

		pollEndpoint := fmt.Sprintf("/api/terminal/exec/%s/%s?offset=%d", url.PathEscape(hostID), url.PathEscape(taskID), offset)
		pollRes, pErr := c.Request(ctx, http.MethodGet, pollEndpoint, nil)
		if pErr == nil && pollRes.Data != nil && pollRes.Data["success"] == true {
			if consecutiveErrors >= 3 {
				fmt.Fprintf(streams.Err, "\n[%s] Connection restored, continuing stream...\n", hostID)
			}
			consecutiveErrors = 0
			d := pollRes.Data
			if s := stringField(d, "stdout"); s != "" {
				_, _ = io.WriteString(streams.Out, s)
			}
			if s := stringField(d, "stderr"); s != "" {
				_, _ = io.WriteString(streams.Err, s)
			}
			if nextOff, ok := numInt64(d["outputOffset"]); ok {
				offset = nextOff
			} else if nextOff, ok := numInt64(d["offset"]); ok {
				offset = nextOff
			}

			status := stringField(d, "status")
			if status != "running" {
				exitCode := 0
				if ec, ok := numInt64(d["exitCode"]); ok {
					exitCode = int(ec)
				} else if status != "completed" {
					exitCode = 1
				}
				if opts.Verbose {
					dur := time.Since(startTime).Seconds()
					if exitCode == 0 {
						fmt.Fprintf(streams.Err, "<<< [%s] Command completed with code 0 (took %.2fs)\n", hostID, dur)
					} else {
						fmt.Fprintf(streams.Err, "<<< [%s] Command failed with code %d (%s, took %.2fs)\n", hostID, exitCode, status, dur)
					}
				}
				return exitCode, nil
			}
		} else {
			if ctx.Err() != nil {
				continue
			}
			consecutiveErrors++
			if consecutiveErrors >= maxConsecutiveErrors {
				return 1, fmt.Errorf("<<< [%s] Connection lost after %d retries while streaming task [%s]. Aborting.", hostID, maxConsecutiveErrors, taskID)
			}
			if consecutiveErrors == 3 {
				fmt.Fprintf(streams.Err, "\n[%s] Server temporarily unavailable, waiting for reconnection...\n", hostID)
			}
		}

		select {
		case <-ctx.Done():
			continue
		case <-time.After(pollInterval):
		}
	}
}

func RunExec(ctx context.Context, c *ClientEnv, cmdArgs []string, jsonOut bool) error {
	streams := c.streams()
	parsed, err := ParseExecArgs(cmdArgs, os.Getenv("GT_EXEC_MODE"))
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	if parsed.Host == "" || len(parsed.CommandParts) == 0 {
		var sb strings.Builder
		sb.WriteString("Error: \"gt exec\" requires at least 2 arguments.\n")
		if parsed.Host == "" {
			sb.WriteString("Missing target host.\n")
		} else {
			sb.WriteString("Missing command to execute.\n")
		}
		sb.WriteString("Usage: gt exec [OPTIONS] <host> <command...>")
		return &ExitError{Code: 1, Msg: sb.String()}
	}

	hostID := parsed.Host
	if resolvedID, _, rErr := ResolveHost(ctx, c, parsed.Host); rErr == nil {
		hostID = resolvedID
	} else if strings.HasPrefix(rErr.Error(), "Ambiguous host identifier") {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", rErr)}
	}

	if parsed.Options.Interactive && parsed.Options.TTY {
		code, err := RunInteractiveExec(ctx, c, hostID, parsed.FullCommand, parsed.Options)
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to execute on [%s]: %v", hostID, err)}
		}
		if code != 0 {
			return &ExitError{Code: code}
		}
		return nil
	}

	readAllStdin := func() *string {
		if streams.In == nil {
			return nil
		}
		b, _ := io.ReadAll(streams.In)
		s := string(b)
		return &s
	}

	var stdinPayload *string
	if parsed.Options.Interactive && !parsed.Options.TTY && (parsed.Options.Detach || parsed.Options.Mode == "poll") {
		stdinPayload = readAllStdin()
	}

	startTime := time.Now()
	if parsed.Options.Verbose {
		fmt.Fprintf(streams.Err, ">>> [%s] $ %s\n", hostID, parsed.FullCommand)
	}

	if parsed.Options.Detach || parsed.Options.Mode == "poll" {
		pollCtx, pollStop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer pollStop()
		code, err := runPollExecWithStdin(pollCtx, c, hostID, parsed.FullCommand, parsed.Options, stdinPayload, startTime, jsonOut)
		if err != nil {
			return &ExitError{Code: 1, Msg: err.Error()}
		}
		if code != 0 {
			return &ExitError{Code: code}
		}
		return nil
	}

	code, err := RunStreamExec(ctx, c, hostID, parsed.FullCommand, parsed.Options, startTime)
	if err != nil {
		var se *streamExecError
		if errors.As(err, &se) && !se.allowHTTPFallback {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to execute on [%s]: %s", hostID, se.msg)}
		}
		if parsed.Options.Interactive && !parsed.Options.TTY && stdinPayload == nil {
			stdinPayload = readAllStdin()
		}
		pollCtx, pollStop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer pollStop()
		code, pollErr := runPollExecWithStdin(pollCtx, c, hostID, parsed.FullCommand, parsed.Options, stdinPayload, startTime, jsonOut)
		if pollErr != nil {
			return &ExitError{Code: 1, Msg: pollErr.Error()}
		}
		if code != 0 {
			return &ExitError{Code: code}
		}
		return nil
	}
	if code != 0 {
		return &ExitError{Code: code}
	}
	return nil
}
