# gt-hub Go Single-Binary Rewrite — Stage 2 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Implement Stage 2 (`internal/agent`) on `feat/go-rewrite`: cross-platform PTY (`creack/pty` + `aymanbagabas/go-pty` ConPTY + pipe fallback), Unix/Windows detached daemon & process-tree control, `TaskManager`, `StreamSessionManager` & `SecondaryPanePtyManager`, `FileRpcHandler` (with `PathGuard` & binary chunks), `CmdExecHandler`, `AgentCronScheduler` & `CronHandler`, `ProxyHandler` (HTTP/TCP reverse tunnel, port listing, ping/probe, speedtest), `AgentDaemonManager` & WS runner (with `agent-data-ws` pool), and wire `gt agent start|stop|restart|status|logs` into `cmd/gt/main.go`.

**Architecture:** One-way dependency DAG: `cmd/gt` → `internal/agent` → `internal/client` (for URL/WS resolution helpers) → `internal/{config,protocol,security,version}`. All platform-specific behavior lives in `//go:build !windows` / `//go:build windows` files (`proc_*`, `pty_*`, `ports_*`) so all 6 targets compile with `CGO_ENABLED=0` and zero Python 3 or `node-pty` dependencies.

**Tech Stack:** Go `1.26.0`, `github.com/creack/pty`, `github.com/aymanbagabas/go-pty` (Windows ConPTY), `github.com/coder/websocket`, `github.com/robfig/cron/v3`, `github.com/spf13/cobra`, Go stdlib (`os/exec`, `net`, `net/http`, `compress/gzip`, `encoding/json`, `encoding/base64`, `sync`, `time/tzdata`).

**Spec:** `docs/superpowers/specs/2026-12-23-go-single-binary-rewrite-design.md`

## Global Constraints

- Stay on branch `feat/go-rewrite`; do not modify `src/`, `frontend/`, or `tests/`.
- Zero CGO (`CGO_ENABLED=0`); all 6 targets must cross-compile cleanly: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`.
- Reuse Stage 0/1 packages (`internal/config`, `internal/protocol`, `internal/security`, `internal/version`, `internal/client`); run `go mod tidy` so direct dependencies (`robfig/cron/v3`, `golang.org/x/term`, `creack/pty`, `aymanbagabas/go-pty`) appear cleanly in `go.mod`.
- Preserve exact `~/.gt/` schemas and permissions (`0700` dir / `0600` file on Unix): `agent.json`, `agent.log` (10 MiB rotation to `agent.log.1`), `cron.json`, `schedule/history.json` (max 100 entries), `scripts/cache/`.
- `gt agent status` must print `"Status     : Running"` when running so `scripts/install-gt.sh:519` keeps detecting active daemons verbatim.
- Every task passes `go test ./...` and `go vet ./...`; final Stage 2 gate also passes 6-target `CGO_ENABLED=0` builds and `npm test`.

## Review Focus

- `file_rpc` security boundaries: `security.CheckPathPermission` must run not only on `path`, but also on `rename.newPath`, `mkdir.dirName`, and `upload_chunk` joined with `filepath.Base(filename)`; invalid filenames (`""`, `"."`, `".."`) are rejected; unchunked `read` caps at 5 MiB and unchunked `download_chunk` caps at 10 MiB.
- UTF-8 safe offset slicing & task lifecycle: `TaskManager.GetTask(taskId, offset)` advances past UTF-8 continuation bytes (`0x80..0xBF`) so multi-byte characters are never split; killing a task kills its entire process tree (`SIGTERM` → 1s → `SIGKILL` on Unix, `taskkill /T /F` on Windows); `timeoutMs` sets status `"timeout"`.
- PTY/history alt-screen isolation: `TerminalHistoryBuffer` keeps normal scrollback (max 1 MiB / 2000 lines) separate from alt-screen TUI buffers (`\x1b[?1049h`/`1047h`/`47h`, capped at 64 KiB) so full-screen TUIs never evict shell history; hardware reset `\x1bc` clears buffers.
- Agent heartbeat & reconnect resilience: 15s heartbeat, 60s timeout doubled to 120s while `activeFileRPC > 0`; `rejected` (close code `4009`) stops reconnect loop instead of spinning forever; `agent-data-ws` channels disable compression and reconnect/close cleanly on primary WS drop.
- Cron path traversal & overlap protection: Hub script names in `cronScheduler` must match `^[a-zA-Z0-9_.\-]+$` and reject `"."`, `".."`, or any traversal escaping `scripts/cache/`; `concurrency: "forbid"` skips overlapping runs and records status `"skipped"`; default timezone is `"Asia/Shanghai"`.

---

## File Structure

- `internal/agent/proc_unix.go` (`//go:build !windows`) & `internal/agent/proc_windows.go` (`//go:build windows`): `DefaultShell`, `SetDetachedProcessAttr`, `KillProcessTree`, `IsPIDAlive`, `IgnoreSIGHUP`.
- `internal/agent/pty.go`, `internal/agent/pipe.go`, `internal/agent/pty_unix.go`, `internal/agent/pty_windows.go`: `PtyProcess` interface, `SpawnOptions`, `SpawnPTY` (Unix `creack/pty`, Windows `go-pty` ConPTY with pipe fallback), `SpawnPipe` (non-TTY & fallback driver).
- `internal/agent/history.go` & `internal/agent/batcher.go`: `TerminalHistoryBuffer` and `StreamBatcher`.
- `internal/agent/task_manager.go`: `ResolveWorkingDir`, `SliceUTF8Safe`, `TaskManager` (start/get/kill/list/persist/timeout/onFinish).
- `internal/agent/session_manager.go` & `internal/agent/pane_pty.go`: `StreamSessionManager` and `SecondaryPanePtyManager`.
- `internal/agent/file_rpc.go`: `HandleFileRPC` covering all 9 actions (`list`, `read`, `write`, `mkdir`, `rename`, `delete`, `stat`, `download_chunk`, `upload_chunk`) with gzip & binary `FILE_CHUNK_RES`.
- `internal/agent/cmd_exec.go`: `HandleCmdExec` (`start`, `poll`/`status`/`stream`, `kill`, `list`, `cmd_task_finished`).
- `internal/agent/cron_scheduler.go` & `internal/agent/cron_handler.go`: `CronScheduler` (`robfig/cron/v3`, disk persistence, Hub script cache, concurrency guard) and `HandleCronControl`.
- `internal/agent/proxy_handler.go`, `internal/agent/ports_linux.go`, `internal/agent/ports_other.go`: `ProxyHandler` (`proxy_http_*`, `proxy_tcp_*`, `proxy_list_ports`, `proxy_net_ping`, `proxy_net_probe`, `http://internal.speedtest/*`) and `/proc/net/tcp{,6}` parser.
- `internal/agent/daemon.go` & `internal/agent/runner.go`: `DaemonManager` (`agent.json` atomic locked I/O, log rotation, start/stop/restart/status/logs) and `Runner` (WS reverse tunnel, capability negotiation, heartbeat, reconnect, `agent-data-ws` pool, message dispatch).
- `internal/agent/*_test.go`: Focused unit and mock-Hub integration tests per component.
- `cmd/gt/main.go` & `cmd/gt/main_test.go`: Wire `gt agent start|stop|restart|status|logs` (including `--internal-daemon`, `-p/--permission-mode`, `-w/--workspace`, `--no-proxy`, `-f/--follow`, `-n/--lines`).

---

### Task 1: Platform Process Helpers & Cross-Platform PTY / Pipe Drivers

**Files:**
- Create: `internal/agent/proc_unix.go`
- Create: `internal/agent/proc_windows.go`
- Create: `internal/agent/pty.go`
- Create: `internal/agent/pipe.go`
- Create: `internal/agent/pty_unix.go`
- Create: `internal/agent/pty_windows.go`
- Create: `internal/agent/pty_test.go`
- Modify: `go.mod` / `go.sum` (`go get github.com/creack/pty github.com/aymanbagabas/go-pty`)

**Interfaces:**
- Produces:
  - `func DefaultShell(override string) string`
  - `func SetDetachedProcessAttr(cmd *exec.Cmd)`
  - `func KillProcessTree(pid int, sig string) error`
  - `func IsPIDAlive(pid int) bool`
  - `func IgnoreSIGHUP()`
  - `type PtyProcess interface { Read(p []byte) (int, error); Write(p []byte) (int, error); Resize(cols, rows int) error; CloseStdin() error; Wait() (int, error); Kill(sig string) error; PID() int }`
  - `type SpawnOptions struct { Command, Shell, Cwd string; Env []string; Cols, Rows int; TTY, RawBinaryStdin bool }`
  - `func ClampTermSize(cols, rows int) (int, int)` (`cols ∈ [10, 500]`, `rows ∈ [5, 200]`)
  - `func SpawnPTY(opts SpawnOptions) (PtyProcess, string, error)` (returns driver label `"pty"`, `"conpty"`, or `"pipe"`)
  - `func SpawnPipe(opts SpawnOptions) (PtyProcess, error)`

- [ ] **Step 1: Fetch PTY dependencies and write failing tests in `internal/agent/pty_test.go`**

Test:
- `ClampTermSize` clamps `(0, 0)` → `(80, 24)`, `(2, 1)` → `(10, 5)`, `(999, 999)` → `(500, 200)`.
- `SpawnPipe` runs an echo command, merges stdout/stderr, honors `CloseStdin()` on `cat` / stdin consumer, returns exit code `0` on success and `7` on `exit 7`, and normalizes `\r`→`\n` when `TTY: true && RawBinaryStdin: false` while leaving `\r` intact when `RawBinaryStdin: true`.
- `SpawnPipe` sends `SIGINT` on single-byte `[0x03]` when `TTY: true && RawBinaryStdin: false`, and closes stdin on `[0x04]` when `RawBinaryStdin: false`.
- On Unix (`!windows`), `SpawnPTY` spawns a real PTY via `creack/pty`, writes `"echo pty-ok\nexit\n"`, reads `"pty-ok"`, supports `Resize(120, 40)`, and exits `0`.
- `IsPIDAlive(os.Getpid())` returns `true`; `IsPIDAlive(0)` and `IsPIDAlive(-1)` return `false`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go get github.com/creack/pty github.com/aymanbagabas/go-pty && go test ./internal/agent -run 'Test(Clamp|Spawn|IsPID)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `proc_unix.go`, `proc_windows.go`, `pty.go`, `pipe.go`, `pty_unix.go`, and `pty_windows.go`**

- `proc_unix.go`: `SetDetachedProcessAttr` sets `syscall.SysProcAttr{Setsid: true}`; `KillProcessTree` sends signal to `-pid` (falling back to `pid`); `IsPIDAlive` checks `syscall.Kill(pid, 0)` treating `EPERM` as alive; `IgnoreSIGHUP` registers `signal.Ignore(syscall.SIGHUP)`.
- `proc_windows.go`: `SetDetachedProcessAttr` sets `CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | 0x00000008` (`DETACHED_PROCESS`); `KillProcessTree` invokes `taskkill /pid <pid> /T /F`; `IsPIDAlive` opens process handle via `windows.OpenProcess` / `GetExitCodeProcess == STILL_ACTIVE` (or `syscall.OpenProcess` from stdlib to avoid extra imports).
- `pty_unix.go`: `creack/pty.StartWithSize` with `bash`/`sh`/`zsh` simple-shell `-i` detection matching `src/agent/pty/drivers.ts:497-500`; `Kill` escalates `SIGHUP`→`SIGKILL` after 1s (except `SIGINT` and `SIGKILL`).
- `pty_windows.go`: `go-pty.New()` ConPTY spawn (`powershell -Command` / `cmd /c`) with automatic fallback to `SpawnPipe` if ConPTY init fails.
- `pipe.go`: non-TTY / fallback process using `os/exec` with merged stdout/stderr pipes, `SetDetachedProcessAttr`, and 1s kill escalation.

- [ ] **Step 4: Verify tests and cross-compile for Windows**

Run: `go test ./internal/agent -v && go vet ./internal/agent && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./internal/agent && CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build ./internal/agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum internal/agent/proc_*.go internal/agent/pty*.go internal/agent/pipe.go
git commit -m "feat(go): add cross-platform process helpers, PTY, and pipe drivers"
```

---

### Task 2: `TerminalHistoryBuffer`, `StreamBatcher`, `TaskManager`, `StreamSessionManager` & `SecondaryPanePtyManager`

**Files:**
- Create: `internal/agent/history.go`
- Create: `internal/agent/batcher.go`
- Create: `internal/agent/task_manager.go`
- Create: `internal/agent/session_manager.go`
- Create: `internal/agent/pane_pty.go`
- Create: `internal/agent/runtime_test.go`

**Interfaces:**
- Produces:
  - `const DefaultMaxHistoryBytes = 1024 * 1024`, `DefaultMaxHistoryLines = 2000`
  - `type HistoryBuffer struct` with `NewHistoryBuffer(maxBytes int, clearOnED3 bool, maxLines int) *HistoryBuffer`, `Push([]byte)`, `Bytes() []byte`, `Size() int`, `Reset()`
  - `type StreamBatcher struct` with `NewStreamBatcher(flushFn func([]byte), window time.Duration, maxBytes, immediateBytes int) *StreamBatcher`, `Push([]byte)`, `Flush()`, `Close()`
  - `func ResolveWorkingDir(cwd string) string`
  - `func SliceUTF8Safe(buf []byte, startOffset int) string`
  - `type TaskFinishedEvent struct` (JSON tags matching `src/agent/tasks/taskManager.ts:106-119`)
  - `type TaskStartOpts struct { TaskID, Command, Cwd string; TimeoutMs int; Env map[string]string; Stdin string; OnFinish func(TaskFinishedEvent); IncludeFinishOutput bool; FinishMaxOutputBytes int }`
  - `type TaskManager struct` with `NewTaskManager(storageDir string, persist bool) *TaskManager`, `StartTask(TaskStartOpts) (map[string]any, error)`, `GetTask(taskID string, offset int) (map[string]any, error)`, `KillTask(taskID, signal string) (map[string]any, error)`, `ListTasks(limit int) map[string]any`, `Shutdown()`
  - `type StreamStartOpts struct { TaskID, Command, Cwd string; Env map[string]string; Cols, Rows, TimeoutMs int; TTY, Interactive, StdinEOF, ForcePipe bool }`
  - `type StreamSessionManager struct` with `NewStreamSessionManager(sendBinary func([]byte), sendControl func(map[string]any), maxScrollbackBytes int) *StreamSessionManager`, `StartStream(StreamStartOpts) error`, `WriteInput(taskID string, data []byte)`, `Resize(taskID string, cols, rows int)`, `SendEOF(taskID string)`, `Kill(taskID, signal string)`, `HasSession(taskID string) bool`, `SendHistorySync(taskID, paneID string, replyIfEmpty bool) bool`, `SendAllPaneHistorySync()`, `CloseAll()`
  - `type SecondaryPanePtyManager struct` with `NewSecondaryPanePtyManager(shell, cwd string, env map[string]string, maxScrollbackBytes int, sendBinary func([]byte), sendControl func(map[string]any)) *SecondaryPanePtyManager`, `HasPane(paneID string) bool`, `Write(paneID string, data []byte)`, `Resize(paneID string, cols, rows int)`, `SendHistorySync(paneID string, replyIfEmpty bool) bool`, `SendAllHistorySync()`, `ClosePane(paneID string)`, `CloseAll()`

- [ ] **Step 1: Write failing tests in `internal/agent/runtime_test.go`**

Test:
- `HistoryBuffer`: evicts oldest chunks when exceeding `maxBytes` or `maxLines`; alt-screen `\x1b[?1049h` isolates TUI output (capped at 64 KiB) without evicting normal scrollback, and `\x1b[?1049l` returns to normal buffer; `\x1bc` clears buffers; `\x1b[3J` clears normal buffer only when `clearOnED3 == true`.
- `StreamBatcher`: coalesces small pushes inside window, flushes immediately when `len >= immediateBytes` or `buffered >= maxBytes`.
- `SliceUTF8Safe`: slicing into the middle of a 3-byte UTF-8 rune `"中"` advances to the next rune boundary with no replacement character `�`.
- `TaskManager`:
  - `StartTask` runs command, persists log if `persist: true`, emits `OnFinish` with `exitCode: 0` and output.
  - `GetTask(taskId, offset)` returns incremental output starting at `offset`.
  - `TimeoutMs` terminates a `sleep` command and marks status `"timeout"`.
  - `KillTask` terminates a running command and marks status `"killed"`.
  - `ListTasks` returns tasks ordered newest-first respecting `limit`.
- `StreamSessionManager`: runs a pipe stream (`ForcePipe: true`), emits `STREAM_OUTPUT` (`0x02`) binary packets, forwards `WriteInput` + `SendEOF`, emits `cmd_stream_exit` with exit code, and `SendHistorySync` emits `HISTORY_SYNC` (`0x04`).
- `SecondaryPanePtyManager`: spawns pane on first `Write`, emits `TERMINAL_RAW` (`0x03`) binary packets, and emits `pane_exit` on `ClosePane`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent -run 'Test(History|Batcher|SliceUTF8|TaskManager|StreamSession|SecondaryPane)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `history.go`, `batcher.go`, `task_manager.go`, `session_manager.go`, and `pane_pty.go`**

Mirror `src/agent/pty/terminalHistoryBuffer.ts`, `src/shared/utils/streamBatcher.ts`, `src/agent/tasks/taskManager.ts`, `src/agent/pty/sessionManager.ts`, and `src/agent/pty/panePtyManager.ts`. Guard all mutable maps and buffers with mutexes so concurrent WS handlers never race (`go test -race`).

- [ ] **Step 4: Run test with race detector**

Run: `go test -race ./internal/agent -run 'Test(History|Batcher|SliceUTF8|TaskManager|StreamSession|SecondaryPane)' -v && go vet ./internal/agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/agent/history.go internal/agent/batcher.go internal/agent/task_manager.go internal/agent/session_manager.go internal/agent/pane_pty.go internal/agent/runtime_test.go
git commit -m "feat(go): add HistoryBuffer, StreamBatcher, TaskManager, and PTY session managers"
```

---

### Task 3: `FileRpcHandler` & `CmdExecHandler`

**Files:**
- Create: `internal/agent/file_rpc.go`
- Create: `internal/agent/cmd_exec.go`
- Create: `internal/agent/handlers_test.go`

**Interfaces:**
- Produces:
  - `type FileRPCOptions struct { DefaultPermissionMode security.PermissionMode; DefaultWorkspace string; BinaryFile bool; SendControl func(map[string]any, string); SendBinary func([]byte); OnActivity func() }`
  - `func HandleFileRPC(control map[string]any, rawUpload []byte, opts FileRPCOptions)`
  - `func HandleCmdExec(control map[string]any, tm *TaskManager, sendControl func(map[string]any, string))`

- [ ] **Step 1: Write failing tests in `internal/agent/handlers_test.go`**

Test:
- `HandleFileRPC` security: denies `~/.ssh/id_rsa`, denies `rename` whose `newPath` escapes `workspace`, denies `mkdir` whose `dirName` escapes `workspace` (`../escape`), rejects `upload_chunk` with `filename: "."` or `".."`, allows same path under `PermissionBypass`.
- `HandleFileRPC` operations inside temp workspace: `list` (dirs sorted before files, `parentPath`, `separator`, `extension`), `write`, `read` (text + binary detection via null byte in first 1024 bytes + gzip compression when `acceptEncoding: "gzip"` and size >= 4096 + rejects >5 MiB), `mkdir`, `rename`, `stat`, `delete` (file and recursive dir).
- `HandleFileRPC` chunking: `upload_chunk` writes at `offset: 0` (truncate) then appends at `offset: len`; `download_chunk` replies with `FILE_CHUNK_RES` (`0x0a`) binary packet when `BinaryFile: true` (or base64 JSON otherwise), honors `offset`/`length` slice, returns `tooLargeForInline: true` when `maxInlineBytes` exceeded without slice params, and rejects >10 MiB direct reads.
- `HandleCmdExec`: `start` emits `cmd_exec_res` + `cmd_task_finished`, `poll`/`status`/`stream` returns incremental output, `kill` terminates, `list` returns tasks, unknown action returns `success: false`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent -run 'Test(FileRPC|CmdExec)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/agent/file_rpc.go` and `internal/agent/cmd_exec.go`**

Match exact JSON shapes and error strings from `src/agent/handlers/fileRpcHandler.ts` and `src/agent/handlers/cmdExecHandler.ts`. Validate `mkdir.dirName` and `upload_chunk.filename` through `security.CheckPathPermission` as well as checking for traversal.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -race ./internal/agent -run 'Test(FileRPC|CmdExec)' -v && go vet ./internal/agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/agent/file_rpc.go internal/agent/cmd_exec.go internal/agent/handlers_test.go
git commit -m "feat(go): add FileRpcHandler and CmdExecHandler with PathGuard"
```

---

### Task 4: `AgentCronScheduler` & `CronHandler`

**Files:**
- Create: `internal/agent/cron_scheduler.go`
- Create: `internal/agent/cron_handler.go`
- Create: `internal/agent/cron_test.go`

**Interfaces:**
- Produces:
  - `type CronJobConfig struct` & `type CronExecutionRecord struct` & `type CronJobSummary struct` (JSON tags matching `src/shared/types/cron.ts` / `src/agent/cron/cronScheduler.ts`)
  - `type CronSchedulerOptions struct { StorageFile, HistoryFile, CacheDir, ServerTimezone string; TaskManager *TaskManager; GetScriptContent func(name string) (string, error) }`
  - `type CronScheduler struct` with `NewCronScheduler(opts CronSchedulerOptions) *CronScheduler`, `OnReport(func(CronExecutionRecord))`, `Start()`, `Stop()`, `SyncJobs(jobs []CronJobConfig, serverTimezone string)`, `GetJobs() []CronJobConfig`, `GetSummaries() []CronJobSummary`, `GetExecutionHistory(jobID string, limit int) []CronExecutionRecord`, `TriggerJob(jobID string) CronExecutionRecord`
  - `func HandleCronControl(control map[string]any, scheduler *CronScheduler, sendControl func(map[string]any, string))`

- [ ] **Step 1: Write failing tests in `internal/agent/cron_test.go`**

Test:
- `SyncJobs` saves `cron.json` (`0600`) with `serverTimezone` (default `"Asia/Shanghai"`), skips invalid cron expressions, and `GetSummaries()` computes `nextRunTime` for active jobs and `null` for paused jobs.
- `TriggerJob` runs `"command"` job via `TaskManager`, saves record to `history.json` (capped at 100 entries), invokes `OnReport`.
- `TriggerJob` with `source: "hub"` validates `scriptName` against `^[a-zA-Z0-9_\-\.]+$` and rejects `"../evil.sh"` / `"."` / `".."`; fetches via `GetScriptContent`, writes cache file with mode `0755`, executes it with quoted `scriptArgs`.
- `concurrency: "forbid"` returns `status: "skipped"` when previous execution is still running.
- `HandleCronControl` handles `cron_sync`, `cron_trigger`, `cron_list`, `cron_history`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent -run TestCron -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/agent/cron_scheduler.go` and `internal/agent/cron_handler.go`**

Use `github.com/robfig/cron/v3` (`cron.ParseStandard`) and `time.LoadLocation` (with fallback `"Asia/Shanghai"`). Mirror `src/agent/cron/cronScheduler.ts` and `src/agent/handlers/cronHandler.ts`. Protect all shared maps with `sync.Mutex`.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -race ./internal/agent -run TestCron -v && go vet ./internal/agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/agent/cron_scheduler.go internal/agent/cron_handler.go internal/agent/cron_test.go
git commit -m "feat(go): add AgentCronScheduler and CronHandler"
```

---

### Task 5: `ProxyHandler` & Listening Port Inspection

**Files:**
- Create: `internal/agent/ports_linux.go` (`//go:build linux`)
- Create: `internal/agent/ports_other.go` (`//go:build !linux`)
- Create: `internal/agent/proxy_handler.go`
- Create: `internal/agent/proxy_test.go`

**Interfaces:**
- Produces:
  - `type ListeningPortInfo struct { Port int; Address string; PID int; Process string }` (`json:"port"`, `json:"address"`, `json:"pid,omitempty"`, `json:"process,omitempty"`)
  - `type TargetProbeResult struct { URL string; OK bool; StatusCode int; LatencyMs int64; Error string }` (`json:"url"`, `json:"ok"`, `json:"statusCode,omitempty"`, `json:"latencyMs"`, `json:"error,omitempty"`)
  - `func ParseProcNetTCP(content string, isIPv6 bool) []ListeningPortInfo`
  - `func ListListeningPorts() []ListeningPortInfo`
  - `func ProbeOutboundTarget(ctx context.Context, targetURL string, timeout time.Duration) TargetProbeResult`
  - `type ProxyHandlerOptions struct { Enabled bool; MaxConcurrent int; SendControl func(map[string]any, string); SendBinary func([]byte); OnActivity func() }`
  - `type ProxyHandler struct` with `NewProxyHandler(opts ProxyHandlerOptions) *ProxyHandler`, `HandleControlMessage(msg map[string]any) bool`, `HandleBinaryFrame(pkt protocol.BinaryPacket) bool`, `ActiveCount() (httpCount, tcpCount int)`, `CloseAll()`

- [ ] **Step 1: Write failing tests in `internal/agent/proxy_test.go`**

Test:
- `ParseProcNetTCP` extracts IPv4 `0A` (`TCP_LISTEN`) entries (e.g. `0100007F:1F40` → `127.0.0.1:8000`) and ignores non-listening states (`01`, `06`).
- `ProxyHandler` HTTP forwarding: `proxy_http_start` → `PROXY_HTTP_REQ_BODY` → `proxy_http_req_end` against an `httptest.NewServer` emits `proxy_http_headers`, `PROXY_HTTP_RES_BODY` (chunked <=32 KiB), and `proxy_http_end`.
- `ProxyHandler` internal speedtest: `http://internal.speedtest/download?bytes=65536` streams exactly 65536 bytes; `http://internal.speedtest/upload` counts uploaded bytes and replies JSON `{"receivedBytes":...}`.
- `ProxyHandler` TCP tunnel: `proxy_tcp_connect` to local `net.Listen` echo server emits `proxy_tcp_connected`, relays `PROXY_TCP_DATA` bidirectionally, and `proxy_tcp_close` closes the socket.
- `proxy_net_ping` replies `proxy_net_ping_res` echoing `reqId` and `agentTimestamp`; `proxy_net_probe` probes an `httptest.NewServer` and returns `proxy_net_probe_res` with `ok: true`, `statusCode: 200`.
- `Enabled: false` rejects `proxy_http_start` / `proxy_tcp_connect` cleanly.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent -run 'Test(ParseProcNet|ProxyHandler|Probe)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `ports_linux.go`, `ports_other.go`, and `proxy_handler.go`**

- `ports_linux.go`: reads `/proc/net/tcp` and `/proc/net/tcp6` via `ParseProcNetTCP`.
- `ports_other.go`: returns empty slice (or runs `lsof -iTCP -sTCP:LISTEN -P -n` on macOS if available; never fails).
- `proxy_handler.go`: mirror `src/agent/handlers/proxyHandler.ts` control types (`proxy_http_start`, `proxy_http_req_end`, `proxy_http_abort`, `proxy_http_pause`, `proxy_http_resume`, `proxy_tcp_connect`, `proxy_tcp_close`, `proxy_list_ports`, `proxy_net_ping`, `proxy_net_probe`), 32 KiB chunking, `DefaultMaxConcurrent = 128`, `insecure` TLS skip-verify support when requested, and `CloseAll()`.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -race ./internal/agent -run 'Test(ParseProcNet|ProxyHandler|Probe)' -v && go vet ./internal/agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/agent/ports_*.go internal/agent/proxy_handler.go internal/agent/proxy_test.go
git commit -m "feat(go): add Agent ProxyHandler, TCP/HTTP tunneling, and port discovery"
```

---

### Task 6: `DaemonManager`, WS Reverse-Tunnel `Runner`, CLI Wiring & Stage 2 Gate

**Files:**
- Create: `internal/agent/daemon.go`
- Create: `internal/agent/runner.go`
- Create: `internal/agent/daemon_test.go`
- Modify: `cmd/gt/main.go`
- Modify: `cmd/gt/main_test.go`
- Modify: `go.mod` / `go.sum` (`go mod tidy`)

**Interfaces:**
- Produces:
  - `const HandshakeTimeout = 15 * time.Second`, `HeartbeatInterval = 15 * time.Second`, `HeartbeatTimeout = 60 * time.Second`
  - `type DaemonStatus struct { Running, Stale bool; PID int; Name, ID, Server, StartTime, LogFile, Version, ConnectionState string }`
  - `type DaemonManager struct` with `NewDaemonManager(store *config.Store) *DaemonManager`, `StatusFile() string`, `LogFile() string`, `RotateLogIfNeeded(maxBytes int64)`, `GetStatus() DaemonStatus`, `SaveStatus(DaemonStatus) error`, `UpdateStatusForPID(pid int, patch map[string]any) bool`, `ClearStatusForPID(pid int) bool`, `Stop() (string, error)`, `PrintStatus(w io.Writer)`, `TailLogs(ctx context.Context, w io.Writer, lines int, follow bool) error`
  - `type DaemonStartOpts struct { Server, Key, Context, HostID, PermissionMode, Workspace string; NoProxy, InternalDaemon bool; ReplacePID int; Store *config.Store; Stdout, Stderr io.Writer }`
  - `func StartDaemonBackground(opts DaemonStartOpts) (int, error)` (spawns `os.Executable() agent start --internal-daemon ...` detached, writes `agent.json`)
  - `func RunDaemon(ctx context.Context, opts DaemonStartOpts) error` (foreground reverse-tunnel loop)
  - `func IsHeartbeatTimedOut(now, lastPong time.Time, activeFileRPC int, timeout time.Duration) bool`

- [ ] **Step 1: Write failing tests in `internal/agent/daemon_test.go` and update `cmd/gt/main_test.go`**

Test:
- `DaemonManager`: atomic locked `SaveStatus` writes `agent.json` with mode `0600` (on Unix); `GetStatus` marks dead PID `Stale: true, Running: false`; `UpdateStatusForPID` ignores mismatched PID; `RotateLogIfNeeded` rotates file >= threshold to `.1`; `PrintStatus` outputs `"Status     : Running"` when alive (exact match for `scripts/install-gt.sh:519`).
- `IsHeartbeatTimedOut`: 61s with 0 active RPCs returns `true`; 61s with 1 active RPC returns `false`; 121s with 1 active RPC returns `true`.
- `RunDaemon` integration test against a mock Hub `httptest.NewServer` serving `/api/terminal/agent-ws` and `/api/terminal/agent-data-ws`:
  - Connects with `protocolVersion=2&binaryControl=1&binaryFile=1&framedTerminal=1&proxyDataChannels=1` and `x-admin-key` header (no key in query).
  - Receives `registered` with `proxyDataSessionId` and `recommendedDataChannels: 2`, opens 2 `agent-data-ws` channels (uncompressed), and updates status to connected.
  - Handles `ping` → `pong`, `file_rpc` `stat` → `file_rpc_res`, `cmd_exec` `start` → `cmd_exec_res` + `cmd_task_finished`, and `cron_list` → `cron_list_res`.
  - When Hub sends `rejected` (`code: 4009`), `RunDaemon` exits cleanly without infinite reconnect loop.
- `cmd/gt/main_test.go`: verifies `agent start`, `agent stop`, `agent restart`, `agent status`, `agent logs`, and `agent name` are wired (flags `-p/--permission-mode`, `-w/--workspace`, `--no-proxy`, `--internal-daemon`, `-f/--follow`, `-n/--lines`).

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent -run 'Test(Daemon|Heartbeat|Runner)' -v && go test ./cmd/gt -v`
Expected: FAIL.

- [ ] **Step 3: Implement `daemon.go`, `runner.go`, wire `cmd/gt/main.go`, and run `go mod tidy`**

- `daemon.go`: lockfile `agent.json.lock` (500ms wait, 2s stale cleanup), atomic temp-file rename `0600`, `Stop()` sends `SIGTERM` for up to 3s then `KillProcessTree(pid, "SIGKILL")`, `TailLogs` outputs last `N` lines and polls every 200ms when `follow == true`.
- `runner.go`:
  - If `opts.ReplacePID > 0`, gracefully stops old PID before registering.
  - Uses `protocol.Dial` (`deflate: true` for `agent-ws`, `deflate: false` for `agent-data-ws`).
  - Dispatches `CONTROL_JSON` (`0x08`) and v1 `JSON:` text frames identically; routes `STREAM_INPUT` (`0x01`), `TERMINAL_RAW` (`0x03`), `PROXY_HTTP_REQ_BODY` (`0x05`), `PROXY_TCP_DATA` (`0x07`), `FILE_CHUNK_REQ` (`0x09`).
  - Fetches Hub cron scripts via `GET /api/scripts/<name>` with `x-admin-key`.
  - Reconnects with exponential backoff (`1s → 2s → 4s → ... → 30s`) on unexpected disconnect; stops on `ctx.Done()` or `rejected` (`4009`).
- `cmd/gt/main.go`: replace Stage 1 `agent start|stop|restart|status|logs` placeholders with `agent.*` calls; call `agent.IgnoreSIGHUP()` when `args[0] == "agent"` or `--internal-daemon` is set.
- Run `go mod tidy` so `go.mod` lists all direct dependencies accurately.

- [ ] **Step 4: Run Stage 2 full verification gate**

Run:
```bash
go mod tidy
go test -race ./... && go vet ./...
for pair in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os="${pair%/*}"
  arch="${pair#*/}"
  ext=""
  [ "$os" = "windows" ] && ext=".exe"
  echo "Building $pair..."
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=1.3.2-dev" -o "/tmp/gt-stage2-${os}-${arch}${ext}" ./cmd/gt || exit 1
done
rm -f /tmp/gt-stage2-*
npm test
```
Expected: `go test -race ./...` and `go vet ./...` pass, all 6 `CGO_ENABLED=0` binaries compile cleanly, and existing Jest `npm test` suite passes.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum internal/agent/daemon.go internal/agent/runner.go internal/agent/daemon_test.go cmd/gt/main.go cmd/gt/main_test.go
git commit -m "feat(go): add Agent daemon manager, reverse-tunnel runner, and CLI wiring"
```
