# gt-hub Go Single-Binary Rewrite — Stage 1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Implement Stage 1 (`internal/client`) on `feat/go-rewrite`: all CLI client commands (`version` remote lookup, `auth`/`login`/`logout`, `config`, `nodes`/`ps`, `exec`, `cp`, `task`, `cron`, `forward`, `proxy`, `speedtest`, and `agent name`), wired into `cmd/gt/main.go`, with unit tests, live-server tests, and 6-target `CGO_ENABLED=0` cross-compilation.

**Architecture:** Builds directly on Stage 0 packages (`internal/config`, `internal/protocol`, `internal/mcp`, `internal/version`). All CLI command logic lives in `internal/client/` with injectable `stdin`/`stdout`/`stderr` streams and `ExitError` return values (no hidden `os.Exit` calls inside command handlers so tests run cleanly in-process). Platform-specific TTY resize signals (`SIGWINCH` on Unix, no-op/polling stub on Windows) are isolated via build tags so all 6 targets compile with `CGO_ENABLED=0`.

**Tech Stack:** Go `1.22+`, `github.com/spf13/cobra`, `github.com/coder/websocket`, `golang.org/x/term` (raw TTY mode & size queries), `github.com/robfig/cron/v3` (5-part cron expression validation in `gt cron add`), Go stdlib (`net/http`, `net`, `mime/multipart`, `text/template`, `io`, `os/signal`, `encoding/json`).

**Spec:** `docs/superpowers/specs/2026-12-23-go-single-binary-rewrite-design.md`

## Global Constraints

- Stay on branch `feat/go-rewrite`; do not modify `src/`, `frontend/`, or `tests/` (TS code remains untouched during Stage 1).
- Zero CGO (`CGO_ENABLED=0`); all 6 targets must cross-compile cleanly: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`.
- All HTTP/WS requests carry `x-admin-key` header when a key is configured; never put secret keys in WS query strings (`resolveWsEndpointUrl` strips `key`, `x-admin-key`, `admin_key`, `ticket`, `timezone`).
- Command handlers return `error` (using `*ExitError{Code int, Msg string}`) rather than calling `os.Exit`, so `cmd/gt/main.go` maps exit codes uniformly (`0`, `1`, `2`, `125`, `130`, `143`, or remote command exit code).
- Keep `internal/client` free of `internal/agent` runtime daemon dependencies (Stage 2 implements `agent start|stop|restart|status|logs`); `agent name` works directly via `config.Store`.
- Every task passes `go test ./...` and `go vet ./...`; final Stage 1 gate also passes 6-target build and `npm test`.

## Review Focus

- `gt cp` Windows drive-letter & remote-spec parsing: `C:\foo\bar.txt` and `D:/x` are local paths (not remote host `"C"`), while `node-1:/tmp/a` and `node-1:` (defaulting path to `"."`) are remote; two-local or two-remote args fail with non-zero error; resumed download handles HTTP `206` append, `416` clean reset & retry, and `5xx`/`429` retry backoff.
- `gt exec` flag passthrough & framing: flags before `<node>` (`-it`, `-d`, `-w`, `-e K=V`, `--timeout`, `--poll`, `--stream`, `--verbose`, `-s`, `-k`, `-c`, `--json`) are parsed by `gt`, while flags after `<node>` (e.g. `gt exec node-1 ls -la --color=never` or `gt exec node-1 -- -v`) are forwarded verbatim; when `exec_started` advertises `capabilities.stdinEof: true`, send JSON `{"type":"exec_stdin_eof"}`, otherwise send binary `[0x04]`.
- `gt forward` spec edge cases: `3000`, `8080:3000`, `0:3000`, `8080:192.168.1.10:80`, `0.0.0.0:8080:3000`, and `0.0.0.0:8080:127.0.0.1:3000` parse unambiguously; port `0` allowed only for `localPort`, rejected for `remotePort`; buffered writes before `proxy_tcp_connected` flush in order and abort above 2 MiB.
- `gt nodes` / `task` / `cron` `--format` compatibility: `table {{.ID}}\t{{.Name}}` emits uppercase space-separated headers (`ID   NAME`) and aligned columns; case-insensitive field lookup handles `taskId`/`id` and `exitCode` aliases; non-table format expands `\t` and `\n` escapes.
- `gt auth login` fallback & context activation: probes `/api/auth/status`, falls back to `/api/terminal/hosts` on HTTP `404`, treats `authenticated: true`, `authRequired: false`, or presence of `hosts` array as success, saves & activates target context, and rejects missing key or HTTP `401` without mutating `config.json`.

---

## File Structure

- `internal/client/errors.go`: `ExitError` type and `ExitCode(err error) int`.
- `internal/client/helpers.go`: `QuoteShellArg`, `FormatRelativeTime`, `FormatFutureTime`, `FormatDuration`, `FormatTemplate`, `IsRemoteSpec`, `ParseRemoteSpec`, `ResolveEndpointURL`, `ResolveWsEndpointURL`, `HTTPRequest` helper, `ResolveHost`, `ResolveTaskID`.
- `internal/client/helpers_test.go`: Unit tests for all shared helpers.
- `internal/client/version.go`: Remote `/api/terminal/version` lookup & formatted/JSON output.
- `internal/client/auth.go`: `AuthLogin`, `AuthStatus`, `AuthLogout`.
- `internal/client/config_cmd.go`: `ConfigGetContexts`, `ConfigCurrentContext`, `ConfigUseContext`, `ConfigSetContext`, `ConfigDeleteContext`, `ConfigView`, `ConfigList`, `AgentName`.
- `internal/client/hosts.go`: `NodesList` (`ps`/`nodes`), `NodesPrune`.
- `internal/client/task.go`: `TaskList`, `TaskLogs` (one-shot & `-f` follow polling), `TaskKill`.
- `internal/client/cron.go`: `CronList`, `CronAdd` (with `robfig/cron/v3` 5-part validation), `CronDelete`, `CronPause`, `CronResume`, `CronRun`, `CronLogs`.
- `internal/client/commands_test.go`: `httptest.NewServer` + temp `ConfigStore` tests covering `version`, `auth`, `config`, `agent name`, `nodes`, `task`, and `cron`.
- `internal/client/cp.go` & `internal/client/cp_test.go`: `ParseCpArgs`, streaming multipart `UploadLocalFile`, resumable Range `DownloadRemoteFile` (`.part` file, `206`, `416` reset, `5xx`/`429` retry), `RunCp`.
- `internal/client/term_unix.go` (`//go:build !windows`) & `internal/client/term_windows.go` (`//go:build windows`): `watchResize(ctx, onResize)` helper.
- `internal/client/exec.go` & `internal/client/exec_test.go`: `ParseExecArgs`, `RunStreamExec` (`/api/terminal/exec-ws`, stdin EOF negotiation, binary output, verbose banners, exit code), `RunInteractiveExec` (raw mode via `golang.org/x/term`, `watchResize`, Ctrl+C/SIGTERM forwarding), `RunPollExec` (HTTP POST + poll fallback), `RunExec`.
- `internal/client/proxy.go` & `internal/client/proxy_test.go`: `ParseForwardMapping`, `ResolveProxyWSURL`, `TCPTunnelClient` (`/api/terminal/proxy-ws`, heartbeat, 2 MiB pending buffer, 32 KiB chunking), `StartPortForwardListeners`, `StartLocalHTTPProxyServer` (HTTP absolute URL + HTTPS `CONNECT`), `RunSpeedtestBenchmark` (ping/jitter, download, upload, probe), `RunForward`, `RunProxy`, `RunSpeedtest`.
- `cmd/gt/main.go` & `cmd/gt/main_test.go`: Wire all Stage 1 commands and aliases into Cobra root command; add CLI dispatch tests and `ExitError` exit-code handling.
- `go.mod` / `go.sum`: Add `golang.org/x/term` and `github.com/robfig/cron/v3`.

---

### Task 1: Shared CLI Helpers, `ExitError`, Template Formatter & Resolvers

**Files:**
- Create: `internal/client/errors.go`
- Create: `internal/client/helpers.go`
- Create: `internal/client/helpers_test.go`

**Interfaces:**
- Produces:
  - `type ExitError struct { Code int; Msg string }` (`Error() string`), `func ExitCode(err error) int`
  - `type IOStreams struct { In io.Reader; Out, Err io.Writer; IsTTY bool }`
  - `type ClientEnv struct { Server, Key, Context string; Store *config.Store; HTTPClient *http.Client; Streams IOStreams }`
  - `type APIResponse struct { Status int; Raw []byte; Data map[string]any }`
  - `func (c *ClientEnv) Request(ctx context.Context, method, endpoint string, body any) (*APIResponse, error)`
  - `func QuoteShellArg(arg string) string`
  - `func FormatRelativeTime(tsMs int64, now time.Time) string`
  - `func FormatFutureTime(tsMs int64, now time.Time) string`
  - `func FormatDuration(ms *int64) string`
  - `func FormatTemplate(tmpl string, items []map[string]any) string`
  - `func IsRemoteSpec(s string) bool`
  - `func ParseRemoteSpec(s string) (host, path string)`
  - `func ResolveEndpointURL(serverURL, endpoint string, query map[string]string) (string, error)`
  - `func ResolveWsEndpointURL(serverURL, endpoint string, query map[string]string) (string, error)`
  - `func ResolveHost(ctx context.Context, c *ClientEnv, input string) (id, name string, err error)`
  - `func ResolveTaskID(tasks []map[string]any, input string) (string, error)`

- [ ] **Step 1: Write failing tests in `internal/client/helpers_test.go`**

Assert:
- `QuoteShellArg`: `"foo_bar-1.0/a:b@c"` unchanged; `"hello world"` → `"'hello world'"`; `"it's"` → `"'it'\\''s'"`.
- `IsRemoteSpec` / `ParseRemoteSpec`: `"C:\\tmp\\a.txt"` and `"D:/foo"` return `false`; `"node-1:/tmp/a"` returns `true` (`"node-1"`, `"/tmp/a"`); `"node-1:"` returns `true` (`"node-1"`, `"."`); `"/local/path"` returns `false`.
- `ResolveEndpointURL`: prepends `http://` when scheme omitted; joins base path prefix cleanly (`"https://hub.example/sub/"` + `"/api/terminal/hosts?a=1"` → `"https://hub.example/sub/api/terminal/hosts?a=1"`).
- `ResolveWsEndpointURL`: converts `http` → `ws`, `https` → `wss`, strips `key`, `x-admin-key`, `admin_key`, `ticket`, `timezone` (case-insensitive) while keeping `hostId`.
- `FormatTemplate`:
  - Non-table `"{{.ID}}\\t{{.Name}}"` expands `\t` and matches case-insensitive keys.
  - Table `"table {{.ID}}\t{{.ExitCode}}"` emits uppercase spaced headers (`ID`, `EXIT CODE`) and aligned columns, resolving `id`↔`taskId` aliases.
- `ResolveHost` (against `httptest.NewServer` serving `/api/terminal/hosts`): exact ID match, exact case-sensitive name over case-insensitive, unique prefix, single online host disambiguates multiple prefix matches, multiple online matches return error containing `"Ambiguous"`, missing returns `"No such host"`.
- `ResolveTaskID`: exact match, unique prefix/substring, ambiguous error, missing error.
- `FormatRelativeTime` / `FormatFutureTime` / `FormatDuration`: cover `Never`, `Just now`, `s/m/h/d ago`, `Due now`, `in Xs/m/h/d`, `ms`/`s`/`m`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/client -v`
Expected: FAIL (package not defined).

- [ ] **Step 3: Implement `internal/client/errors.go` and `internal/client/helpers.go`**

Follow `src/client/utils/terminalUI.ts`, `src/shared/utils/shell.ts`, and `src/shared/utils/timeHelpers.ts` behavior faithfully. `Request` sets `x-admin-key` when `c.Key != ""`, `Content-Type: application/json` when `body != nil`, decodes JSON into `Data` if valid (leaves `Data` nil for non-JSON without failing), and uses `c.HTTPClient` (defaulting to a 30s timeout client).

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/client -v && go vet ./internal/client`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/client/errors.go internal/client/helpers.go internal/client/helpers_test.go
git commit -m "feat(go): add CLI helpers, template formatter, and host/task resolvers"
```

---

### Task 2: `version`, `auth`, `config`, `agent name`, `nodes`/`ps`, `task`, and `cron` Commands

**Files:**
- Create: `internal/client/version.go`
- Create: `internal/client/auth.go`
- Create: `internal/client/config_cmd.go`
- Create: `internal/client/hosts.go`
- Create: `internal/client/task.go`
- Create: `internal/client/cron.go`
- Create: `internal/client/commands_test.go`
- Modify: `go.mod` / `go.sum` (`go get github.com/robfig/cron/v3`)

**Interfaces:**
- Produces:
  - `func RunVersion(ctx context.Context, c *ClientEnv, clientOnly, jsonOut bool) error`
  - `func RunAuthLogin(ctx context.Context, c *ClientEnv, subArgs []string) error`
  - `func RunAuthStatus(ctx context.Context, c *ClientEnv) error`
  - `func RunAuthLogout(c *ClientEnv, all bool) error`
  - `func RunConfigGetContexts(c *ClientEnv) error`
  - `func RunConfigCurrentContext(c *ClientEnv) error`
  - `func RunConfigUseContext(c *ClientEnv, name string) error`
  - `func RunConfigSetContext(c *ClientEnv, name string, server, key *string) error`
  - `func RunConfigDeleteContext(c *ClientEnv, name string) error`
  - `func RunConfigView(c *ClientEnv, raw bool) error`
  - `func RunConfigList(c *ClientEnv) error`
  - `func RunAgentName(c *ClientEnv, newName string) error`
  - `func RunNodes(ctx context.Context, c *ClientEnv, showAll, jsonOut bool, format string) error`
  - `func RunNodesPrune(ctx context.Context, c *ClientEnv, jsonOut bool) error`
  - `func RunTaskList(ctx context.Context, c *ClientEnv, node string, jsonOut bool, format string) error`
  - `func RunTaskLogs(ctx context.Context, c *ClientEnv, node, taskID string, follow bool, pollInterval time.Duration, jsonOut bool) error`
  - `func RunTaskKill(ctx context.Context, c *ClientEnv, node, taskID, signal string, jsonOut bool) error`
  - `func RunCronList(ctx context.Context, c *ClientEnv, node string, jsonOut bool, format string) error`
  - `type CronAddOpts struct { Node, Name, Expr, Cmd, Script, Workdir, Concurrency string; Args []string; TimeoutMs int; Paused bool }`
  - `func RunCronAdd(ctx context.Context, c *ClientEnv, opts CronAddOpts) error`
  - `func RunCronDelete(ctx context.Context, c *ClientEnv, node, jobID string) error`
  - `func RunCronUpdateStatus(ctx context.Context, c *ClientEnv, node, jobID, status string) error` (pause/resume)
  - `func RunCronRun(ctx context.Context, c *ClientEnv, node, jobID string) error`
  - `func RunCronLogs(ctx context.Context, c *ClientEnv, node, jobID string, follow bool, pollInterval time.Duration) error`

- [ ] **Step 1: Fetch `robfig/cron/v3` and write failing tests in `internal/client/commands_test.go`**

Using `httptest.NewServer` + `config.NewStore(t.TempDir())`:
- `RunVersion`: `--client --json` skips HTTP call; remote call hits `GET /api/terminal/version` and includes both `client` and `server` objects; unreachable server prints `Error:` without non-zero exit.
- `RunAuthLogin`:
  - Succeeds on `GET /api/auth/status` returning `{"authenticated":true}` and updates & activates context in `config.json`.
  - Falls back to `GET /api/terminal/hosts` on HTTP `404` and succeeds when `hosts` array is present.
  - Missing key or HTTP `401` returns `*ExitError{Code: 1}` without mutating `config.json`.
- `RunAuthStatus` & `RunAuthLogout` (`all: false` vs `all: true`).
- `RunConfig*` & `RunAgentName`: context CRUD, masked vs `--raw` `config view`, `agent name` read/write.
- `RunNodes` / `RunNodesPrune`: filters offline unless `showAll`, marks local node with `(local)`, supports `--json` and `--format`, `DELETE /api/terminal/hosts/offline`.
- `RunTaskList` / `RunTaskLogs` (defaulting to latest task when `taskID == ""`, one-shot and follow terminating on non-running status) / `RunTaskKill` (`POST .../kill` with `{"signal": ...}`).
- `RunCronAdd`: rejects invalid 6-field or malformed cron expression, rejects missing both `--cmd` and `--script`, accepts valid 5-field `"*/5 * * * *"` and posts expected JSON (`source: "hub"|"command"`, `concurrency`, `status`); `RunCronList` / `RunCronUpdateStatus` (`PATCH`) / `RunCronDelete` (`DELETE`) / `RunCronRun` (`POST .../run`) / `RunCronLogs` (`GET .../logs`).

- [ ] **Step 2: Run test to verify it fails**

Run: `go get github.com/robfig/cron/v3 && go test ./internal/client -run 'TestRun(Version|Auth|Config|AgentName|Nodes|Task|Cron)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement the 6 command files**

Match exact REST paths, request bodies, JSON/table output formats, and error messages from `src/client/commands/{version,auth,config,hosts,task,logs,manage,cron}.ts`. Validate 5-part cron expressions with `cron.ParseStandard(strings.TrimSpace(expr))` (rejects 6-part/seconds and empty strings). Keep `RunCronLogs` and `RunTaskLogs` follow loops cancellable via `ctx.Done()`.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/client -v && go vet ./internal/client`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum internal/client/version.go internal/client/auth.go internal/client/config_cmd.go internal/client/hosts.go internal/client/task.go internal/client/cron.go internal/client/commands_test.go
git commit -m "feat(go): add version, auth, config, nodes, task, and cron CLI commands"
```

---

### Task 3: `cp` Command (Streaming Multipart Upload & Resumable Range Download)

**Files:**
- Create: `internal/client/cp.go`
- Create: `internal/client/cp_test.go`

**Interfaces:**
- Produces:
  - `type CpSpec struct { IsRemote bool; Host, Path string }`
  - `func ParseCpArgs(args []string) (src, dest CpSpec, err error)`
  - `func UploadLocalFile(ctx context.Context, c *ClientEnv, hostID, localPath, remotePath string) error`
  - `func DownloadRemoteFile(ctx context.Context, c *ClientEnv, hostID, remotePath, localPath string) error`
  - `func RunCp(ctx context.Context, c *ClientEnv, args []string) error`

- [ ] **Step 1: Write failing tests in `internal/client/cp_test.go`**

Test:
- `ParseCpArgs`: local→remote, remote→local, Windows drive path `C:\data\file.bin`→`node-1:/tmp/file.bin`, rejects missing args (`<2`), rejects local→local, rejects remote→remote.
- `UploadLocalFile`: streams multipart `form-data` field `"file"` to `POST /api/terminal/files/upload?hostId=...&path=...` with `x-admin-key`, verifies received bytes & filename sanitization (`"`, `\r`, `\n` → `_`), rejects missing file and directory upload.
- `DownloadRemoteFile`:
  - Full download writes via `<dest>.part` and renames atomically to `<dest>`.
  - Pre-existing `.part` sends `Range: bytes=<size>-` and appends HTTP `206` body.
  - HTTP `416` deletes `.part` and restarts cleanly without `Range`.
  - Transient HTTP `503` retries and succeeds (use short injectable retry backoff field or helper so test runs fast).
  - Target directory path appends `filepath.Base(remotePath)`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/client -run TestCp -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/client/cp.go`**

Use `io.Pipe()` + `multipart.NewWriter` (or explicit boundary header + `io.MultiReader` with known `Content-Length` so the Hub receives exact `Content-Length` without chunked encoding issues!). Set `Content-Length = headLen + fileSize + tailLen` matching `src/client/commands/cp.ts:66-80`. Keep `maxRetries = 10` with backoff capped at 3s (configurable package var for fast unit tests).

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/client -run TestCp -v && go vet ./internal/client`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/client/cp.go internal/client/cp_test.go
git commit -m "feat(go): add gt cp streaming upload and resumable Range download"
```

---

### Task 4: `exec` Command (Passthrough Parsing, WS Streaming, Interactive TTY, HTTP Poll)

**Files:**
- Create: `internal/client/term_unix.go` (`//go:build !windows`)
- Create: `internal/client/term_windows.go` (`//go:build windows`)
- Create: `internal/client/exec.go`
- Create: `internal/client/exec_test.go`
- Modify: `go.mod` / `go.sum` (`go get golang.org/x/term`)

**Interfaces:**
- Produces:
  - `type ExecOptions struct { Detach bool; Workdir string; TimeoutMs int; Verbose bool; PollIntervalMs int; Env map[string]string; Interactive, TTY bool; Mode string }` (`Mode` ∈ `"stream" | "poll"`)
  - `type ExecParsedArgs struct { Host, FullCommand string; CommandParts []string; Options ExecOptions }`
  - `func ParseExecArgs(args []string, envMode string) (ExecParsedArgs, error)`
  - `func RunStreamExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions, startTime time.Time) (int, error)`
  - `func RunInteractiveExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions) (int, error)`
  - `func RunPollExec(ctx context.Context, c *ClientEnv, hostID, fullCommand string, opts ExecOptions, jsonOut bool) (int, error)`
  - `func RunExec(ctx context.Context, c *ClientEnv, cmdArgs []string, jsonOut bool) error`

- [ ] **Step 1: Fetch `golang.org/x/term` and write failing tests in `internal/client/exec_test.go`**

Test:
- `ParseExecArgs`:
  - `["-it", "-w", "/app", "-e", "A=1", "node-1", "ls", "-la", "--color=never"]` parses flags before host and preserves `ls -la --color=never`.
  - `["node-1", "--", "-v"]` forwards `"-v"`.
  - `["-d", "--poll", "node-1", "uptime"]` sets `Detach: true`, `Mode: "poll"`.
  - `envMode = "poll"` defaults mode to `"poll"` unless overridden by `--stream`.
  - Unknown flag before host (`["--bogus", "node-1", "ls"]`) returns error.
- `RunStreamExec` against `httptest.NewServer` WS endpoint (`/api/terminal/exec-ws`):
  - Sends `exec_start` with `protocolVersion: 2`, `command`, `cwd`, `env`, `timeoutMs`, `tty: false`, `interactive`.
  - When server responds with `exec_started` (`capabilities.stdinEof: true`), streams stdin bytes as binary frames then sends JSON text `{"type":"exec_stdin_eof"}`.
  - When `capabilities.stdinEof: false`, sends binary `[0x04]` on stdin EOF.
  - Streams binary output frames verbatim to `c.Streams.Out`, handles `exec_exit` with exit code `42`, handles `exec_error` printing to `c.Streams.Err`.
- `RunPollExec` against `httptest.NewServer`: `detach: true` sends `POST /api/terminal/exec/<hostId>` and prints task ID; non-detach polls `GET /api/terminal/exec/<hostId>/<taskId>` and returns remote `exitCode`.
- `RunExec` falls back from `RunStreamExec` to `RunPollExec` only when WS upgrade fails before execution starts (does NOT fall back after execution has started).

- [ ] **Step 2: Run test to verify it fails**

Run: `go get golang.org/x/term && go test ./internal/client -run TestExec -v`
Expected: FAIL.

- [ ] **Step 3: Implement `term_unix.go`, `term_windows.go`, and `exec.go`**

- `term_unix.go`: `watchResize(ctx context.Context, onResize func(cols, rows int))` listens for `syscall.SIGWINCH` and queries `term.GetSize(int(os.Stdout.Fd()))`.
- `term_windows.go`: no-op stub returning immediately until `ctx.Done()` (keeps `CGO_ENABLED=0` Windows builds clean).
- `exec.go`:
  - `ParseExecArgs` handles `-s/--server`, `-k/--key`, `-c/--context`, `--json` if passed before host (plus all flags from `src/client/commands/exec.ts:40-104`).
  - `RunInteractiveExec` calls `term.MakeRaw` only when `opts.TTY && c.Streams.IsTTY` and `stdin` is `*os.File`; restores terminal state and emits `\x1b[?25h\x1b[0m` via `defer`; forwards `SIGINT`/`SIGTERM` as `{"type":"exec_kill","signal":"SIGINT"|"SIGTERM"}`.
  - `RunStreamExec` uses `protocol.Dial` with `x-admin-key`, 15s ping keepalive, and 3s fallback timer if `exec_started` is omitted by older Hubs.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/client -run TestExec -v && go vet ./internal/client`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum internal/client/term_unix.go internal/client/term_windows.go internal/client/exec.go internal/client/exec_test.go
git commit -m "feat(go): add gt exec passthrough parser, WS streaming, TTY, and poll fallback"
```

---

### Task 5: `forward`, `proxy`, and `speedtest` Commands

**Files:**
- Create: `internal/client/proxy.go`
- Create: `internal/client/proxy_test.go`

**Interfaces:**
- Produces:
  - `type PortForwardSpec struct { BindAddress string; LocalPort int; RemoteHost string; RemotePort int }`
  - `func ParseForwardMapping(spec, defaultBind string) (PortForwardSpec, error)`
  - `func ResolveProxyWSURL(serverURL, hostID string) (string, error)`
  - `type TCPTunnelClient struct` with `NewTCPTunnelClient(serverURL, apiKey, hostID string) *TCPTunnelClient`, `Connect(ctx context.Context) error`, `OpenStream(ctx context.Context, remoteHost string, remotePort int, onData func([]byte), onClose func(string), onConnected func()) *TunnelStream`, `Close() error`
  - `(*TunnelStream) Write(chunk []byte)`, `(*TunnelStream) Close()`
  - `func StartPortForwardListeners(ctx context.Context, tunnel *TCPTunnelClient, specs []PortForwardSpec) (bound []string, closeFn func() error, err error)`
  - `func StartLocalHTTPProxyServer(ctx context.Context, tunnel *TCPTunnelClient, bindAddr string, port int) (addr string, closeFn func() error, err error)`
  - `type SpeedtestOpts struct { SizeBytes int64; Pings int; Targets []string; RequestTimeout time.Duration }`
  - `type SpeedtestReport struct` (matching JSON shape in `src/client/commands/proxy.ts:719-743`)
  - `func RunSpeedtestBenchmark(ctx context.Context, c *ClientEnv, hostID string, opts SpeedtestOpts) (*SpeedtestReport, error)`
  - `func RunForward(ctx context.Context, c *ClientEnv, node string, mappings []string, bind string) error`
  - `func RunProxy(ctx context.Context, c *ClientEnv, node string, port int, bind string) error`
  - `func RunSpeedtest(ctx context.Context, c *ClientEnv, node string, sizeMB float64, pings int, targets []string, jsonOut bool) error`

- [ ] **Step 1: Write failing tests in `internal/client/proxy_test.go`**

Test:
- `ParseForwardMapping`: all 6 spec forms (`"3000"`, `"8080:3000"`, `"0:3000"`, `"8080:192.168.1.10:80"`, `"0.0.0.0:8080:3000"`, `"0.0.0.0:8080:127.0.0.1:3000"`); rejects `remotePort: 0`, non-numeric port, out-of-range `65536`, 5-part string.
- `TCPTunnelClient` + `StartPortForwardListeners` against mock `/api/terminal/proxy-ws` `httptest.NewServer`:
  - Sends `JSON:{"type":"proxy_tcp_connect","streamId":...,"host":...,"port":...}`.
  - Buffers client writes sent before `proxy_tcp_connected`, flushes them in order as `PROXY_TCP_DATA` (`0x07`) binary packets (chunked at 32 KiB) once connected, and forwards server `PROXY_TCP_DATA` payloads back to the local TCP socket.
  - Exceeding 2 MiB pending buffer before `proxy_tcp_connected` closes the stream with error.
- `StartLocalHTTPProxyServer`: forwards absolute-URL `GET http://example.test/hi` request line (stripping `Proxy-Connection`/`Proxy-Authorization`) and handles `CONNECT example.test:443` returning `200 Connection Established` and relaying tunnel bytes.
- `RunSpeedtestBenchmark`: against mock `/api/proxy/<hostId>/speedtest/{ping,download,upload,probe}` endpoints, computes `avgTotalRttMs`, `avgHubAgentRttMs`, `avgClientHubRttMs`, `jitterMs`, download/upload `mbps` & `mbPerSec`, and returns `probes`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/client -run 'Test(ParseForward|TCPTunnel|HTTPProxy|Speedtest)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/client/proxy.go`**

Match `src/client/commands/proxy.ts` framing (`JSON:` control frames + `protocol.MsgProxyTCPData` binary frames chunked at `32 * 1024`), 2 MiB pre-connect buffer limit, 15s heartbeat / 45s timeout, HTTP proxy request reconstruction, and `CONNECT` tunnel handling. Use `ctx` cancellation (`signal.NotifyContext` wired in `cmd/gt/main.go`) to shut down listeners and close the tunnel cleanly on `SIGINT`/`SIGTERM`.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/client -run 'Test(ParseForward|TCPTunnel|HTTPProxy|Speedtest)' -v && go vet ./internal/client`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/client/proxy.go internal/client/proxy_test.go
git commit -m "feat(go): add gt forward, gt proxy, and gt speedtest commands"
```

---

### Task 6: Wire All Stage 1 Commands into `cmd/gt/main.go` & Run Stage 1 Gate

**Files:**
- Modify: `cmd/gt/main.go`
- Modify: `cmd/gt/main_test.go`

**Interfaces:**
- Consumes: All exported functions from `internal/client` Tasks 1–5.
- Produces: Complete Stage 1 Cobra CLI tree matching `src/client/index.ts` (all commands except `agent start|stop|restart|status|logs`, which Stage 2 wires).

- [ ] **Step 1: Add CLI dispatch tests to `cmd/gt/main_test.go`**

Verify:
- Every Stage 1 top-level command and alias is registered (`version`, `nodes`, `nodes prune`, `ps`, `exec`, `cp`, `forward`, `proxy`, `speedtest`, `task ls|list|logs|kill`, `cron ls|list|add|rm|remove|delete|pause|resume|run|logs`, `agent name`, `auth login|status|logout`, `login`, `logout`, `config get-contexts|current-context|use-context|set-context|delete-context|view|list`, `mcp`).
- `gt exec -s http://127.0.0.1:1234 -it node-1 ls -la --unknown-flag` reaches `exec` without Cobra rejecting `--unknown-flag` (`DisableFlagParsing: true`).
- `gt version --client --json` remains valid and `gt version --json` queries `/api/terminal/version` against an `httptest.NewServer` via `-s` and `-k`.
- `gt config set-context staging -s https://s.example -k sec && gt config current-context` works against a temp `GT_CONFIG_DIR`.
- `ExitError` propagates its exact code from `main()` (`client.ExitCode(err)`).

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./cmd/gt -v`
Expected: FAIL.

- [ ] **Step 3: Wire all Stage 1 commands into `cmd/gt/main.go`**

- Replace Stage 0 stub in `newVersionCmd` with `client.RunVersion`.
- Wire `nodes [prune]`, `ps`, `exec` (`DisableFlagParsing: true`), `cp`, `forward`, `proxy`, `speedtest`, `task`, `cron`, `agent` (with `name` implemented; `start|stop|restart|status|logs` return clear message noting Stage 2 if invoked), `auth`, `login`, `logout`, `config`, and keep `mcp`.
- In `main()`, exit with `client.ExitCode(err)` (printing `err.Error()` to `os.Stderr` when non-empty). Use `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` for `forward`, `proxy`, `exec`, and follow-mode `logs`.

- [ ] **Step 4: Run Stage 1 full verification gate**

Run:
```bash
go test ./... && go vet ./...
for pair in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os="${pair%/*}"
  arch="${pair#*/}"
  ext=""
  [ "$os" = "windows" ] && ext=".exe"
  echo "Building $pair..."
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=1.3.2-dev" -o "/tmp/gt-stage1-${os}-${arch}${ext}" ./cmd/gt || exit 1
done
rm -f /tmp/gt-stage1-*
npm test
```
Expected: All Go tests pass, `go vet` clean, all 6 `CGO_ENABLED=0` binaries compile cleanly, and existing Jest `npm test` suite passes.

- [ ] **Step 5: Commit**

```bash
git add cmd/gt/main.go cmd/gt/main_test.go
git commit -m "feat(go): wire all Stage 1 CLI commands into gt binary"
```
