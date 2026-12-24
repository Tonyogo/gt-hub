# gt-hub Go Rewrite Phased Remediation Design

**Date:** 2026-12-24
**Status:** Draft (Pending User Spec Review)
**Target Scope:** Go implementation P0 + P1 remediation across `cmd/gt`, `internal/*` (4 staged PRs/commits: Stages A–D).

## 1. Intent, Scope & Compatibility Contract

### Intent

Remediate the security vulnerabilities, remote crash/OOM vectors, synchronous WebSocket read-loop deadlocks, data races, proxy timeout/error bugs, and Windows runtime defects found during the audit of the Go rewrite (`f088358`), bringing the single-binary `gt` executable to a production-ready state.

### Scope (Confirmed)

- **In scope:** Go P0 + P1 issues across `cmd/gt` and `internal/{agent,client,config,mcp,protocol,security,server,terminal,web}`.
- **Out of scope:**
  - CLI UX / P2 polish (e.g., `gt exec --help` after flags, `gt agent start --detach=false`, `gt cp` `..` basename edge case, `gt speedtest` stdout vs stdin TTY check, `gt cron logs -f` transient error exit, `gt cron add --args` splitting, CJK table column widths, 0-byte gzip download, SSE log subscribe gap, 416 `Accept-Ranges` header, `handleListFiles`/`handleReadFile` `body.path`).
  - Modifying legacy TypeScript code under `src/`, `frontend/`, `scripts/deploy.sh`, or `scripts/install-gt.*`.

### Compatibility Decisions (Confirmed)

1. **Wire, UI & persistence compatibility:** Preserve v1/v2 wire protocol parity (`testdata/protocol_vectors.json`), HTTP/WS routes, embedded React 18 SPA contract, and `~/.gt/` file schemas.
2. **Production secret validation (Option A — match legacy TS):** Fail-closed (exit non-zero) only when `NODE_ENV=production` or `GT_ENV=production` and the secret key is empty or equal to `"gt-hub"`, unless `GT_ALLOW_INSECURE_NO_AUTH=true`. Non-production environments continue to log a notice/warning and start.
3. **Proxy credential stripping (Option A — targeted stripping):**
   - Always strip `?admin_key`, `?key`, `?x-admin-key`, `?ticket` query parameters and `x-admin-key` / `x-gt-*` request headers on proxied HTTP requests (including forward-proxy requests).
   - Strip `Authorization: Bearer <token>` only when `<token>` matches the Hub's configured non-empty secret key via `security.SafeCompareSecret`; preserve upstream `Authorization` headers that do not match the Hub key.

### Phasing Strategy & Verification Gate (Approach 1)

Deliver in 4 independent, reviewable stages ordered by risk and architectural coupling:

- **Stage A:** Security containment & crash fixes (zero architectural changes).
- **Stage B:** Bounded async writer, real WebSocket backpressure & connection lifecycle.
- **Stage C:** Concurrency races, data integrity & state-machine fixes.
- **Stage D:** Windows runtime fixes & Windows CI regression tests.

Every stage must pass:
- `go test -race -count=1 ./cmd/... ./internal/...`
- `go vet ./cmd/... ./internal/...`
- 6-platform `CGO_ENABLED=0` cross-build (`bash scripts/build-go.sh --skip-frontend --all` when frontend is unchanged)
- Windows job `go test -count=1 ./cmd/... ./internal/...` (mandatory in Stage D and CI)

---

## 2. Stage A — Security Containment & Crash Fixes

Minimal, localized changes that close all High-severity security gaps and remote panic/OOM defects without altering concurrency architecture.

### A.1 Enforce Local `file_rpc` Policy on Agent
- **Files:** `internal/agent/file_rpc.go` (`177-194`), `internal/agent/runner.go` (`817-829`).
- **Design:**
  - In `runner.go`, delete `permissionMode` and `workspace` from a shallow copy of the incoming remote `control` map before invoking `HandleFileRPC`.
  - In `FileRPCOptions`, add `TrustCallerPolicy bool` (default `false` in production). `HandleFileRPC` reads `control["permissionMode"]` / `control["workspace"]` only when `opts.TrustCallerPolicy` is `true` and the corresponding local field is empty; otherwise it resolves strictly from `opts.DefaultPermissionMode` / `opts.DefaultWorkspace` → `GT_PERMISSION_MODE` / `GT_AGENT_WORKSPACE` → `security.PermissionDefault`.
- **Tests:** Remote `file_rpc` carrying `"permissionMode":"bypass"` or `"workspace":"/"` is still rejected when the agent is configured with `default` mode and a restricted workspace.

### A.2 Fix `download_chunk` Integer Overflow / OOM Panic
- **File:** `internal/agent/file_rpc.go` (`572-596`).
- **Design:**
  - After validating `0 <= offset <= st.Size()` and `length >= 0`, replace `if offset+safeLen > st.Size()` with overflow-free `if safeLen > st.Size()-offset { safeLen = st.Size() - offset }`.
  - Cap `safeLen` to `maxFileChunkBytes = 16 * 1024 * 1024` (16 MiB) before `make([]byte, safeLen)`.
- **Tests:** Requesting `offset=100, length=math.MaxInt64` on a small file returns the remaining bytes (capped at 16 MiB) with no panic.

### A.3 Validate `taskId` Against Path Traversal in `TaskManager`
- **Files:** `internal/agent/task_manager.go` (`205-210`, call sites `375-377`, `748-777`, `948-957`), `internal/agent/cmd_exec.go` (`11`).
- **Design:**
  - Add `validateTaskID(id string) error`: require non-empty string matching `^[A-Za-z0-9._-]+$`, reject `"."`, `".."`, and any string containing `".."`.
  - Enforce `validateTaskID` at `StartTask`, `GetTask`, `KillTask`, and `logFilePath`.
  - In `logFilePath`, compute `logsDir := filepath.Join(tm.storageDir, "logs")` and return `""` unless `security.IsSubpath(logsDir, candidate)` holds.
- **Tests:** `taskId` values `"../../arbitrary"`, `"../x"`, `"a/b"`, `"a\\b"`, and `".."` are rejected without creating, reading, or deleting any file outside `logs/`.

### A.4 Fail-Closed Production Secret Validation
- **Files:** `internal/server/server.go` (`214-227`), `cmd/gt/main.go` (`996-998`).
- **Design:**
  - Change `ValidateSecurityConfig(secretKey string)` to return `error`.
  - When `(NODE_ENV == "production" || GT_ENV == "production")`, `(strings.TrimSpace(secretKey) == "" || strings.TrimSpace(secretKey) == config.DefaultAdminSecretKey)`, and `GT_ALLOW_INSECURE_NO_AUTH != "true"`, return a descriptive error.
  - `cmd/gt/main.go` prints `[Security] FATAL: ...` to stderr and exits non-zero before binding the listener.
- **Tests:** Production mode rejects empty and default `"gt-hub"` keys; succeeds when `GT_ALLOW_INSECURE_NO_AUTH=true` or when a custom key is set; non-production mode still allows startup with warning.

### A.5 Targeted Proxy Credential Stripping & Target Host Validation
- **Files:** `internal/server/proxy_routes.go` (`168-216`), `internal/terminal/proxy_bridge.go` (`HTTPProxyOpts`, `837-856`), `internal/terminal/forward_proxy.go` (`607-611`), `internal/server/server.go` (pass `HubSecretKey` to `ProxyBridge` / `HTTPForwardProxy`).
- **Design:**
  - In `handlePortProxy`: delete `admin_key` from outbound query string alongside `key`, `x-admin-key`, and `ticket`.
  - Validate `targetHost`: accept bare IPv6 (via `net.ParseIP` and auto-wrap in `[...]`), bracketed IPv6, IPv4, and valid hostnames; reject values containing `/`, `?`, `#`, `@`, `\`, whitespace, or control characters with HTTP 400.
  - Add `HubSecretKey string` to `HTTPProxyOpts` (and `ProxyBridge` / `HTTPForwardProxy` config so all callers populate it automatically when unset in opts).
  - In `HandleHTTPProxyRequest`:
    - Unconditionally strip `x-admin-key` and `x-gt-*` regardless of `PreserveCustomHeaders`.
    - For `Authorization`: parse case-insensitive `Bearer <token>`; if `hubSecret != ""` and `security.SafeCompareSecret(strings.TrimSpace(token), hubSecret)` is `true`, strip the `Authorization` header. Otherwise preserve it verbatim.
- **Tests:** `?admin_key=<secret>` stripped; `Authorization: Bearer <secret>` stripped; `Authorization: Bearer <upstream-token>` preserved; forward-proxy `x-admin-key`/`x-gt-foo` stripped; bare `::1` formatted as `[::1]`; `evil.com:80#` rejected with 400.

### A.6 Harden `PathGuard` & `ScriptService` Against Symlinks & Case-Folding
- **Files:** `internal/security/pathguard.go` (`23-166`), `internal/server/scripts.go` (`60-73`).
- **Design:**
  - In `security.IsSubpath` and protected-path comparisons: fold case with `strings.ToLower` when `runtime.GOOS == "darwin" || runtime.GOOS == "windows"`.
  - In `CheckPathPermission`: pass `sshDir`, `gpgDir`, `~/.gt`, and Unix system paths (`/etc/shadow`, `/etc/gshadow`, `/etc/sudoers`, `/etc/sudoers.d`, `/etc/pam.d`) through `ResolveRealPath`, deduplicating canonical deny entries so symlinked `$HOME` or macOS `/private/etc/*` cannot bypass checks.
  - Add `resolveRealPathStrict(target string) (string, bool)` that returns `ok=false` when a symlink loop/chain exceeds 20 hops; `CheckPathPermission` fails closed (`Allowed: false`) on `ok=false`. Keep `ResolveRealPath` signature unchanged for callers that only want best-effort resolution.
  - In `ScriptService.validateName`: resolve `s.storageDir` via `filepath.EvalSymlinks`; if the target script path exists (`os.Lstat`), reject symlinks or verify `filepath.EvalSymlinks(resolved)` satisfies `security.IsSubpath(realStorageDir, realPath)` (reject symlinks escaping `storageDir`).
- **Tests:** Symlinked `$HOME` / `/etc` alias, case-variant `~/.SSH/new_key` on case-insensitive platforms, >20-hop symlink chain, and escaping symlink inside `ScriptService` storage directory are all rejected.

### A.7 Fix `ParseTrustProxy` & Right-to-Left Hop Parsing
- **Files:** `internal/server/rate_limiter.go` (`25-59`), callers in `internal/server/auth.go`, `internal/server/server.go`, `internal/server/ws.go`.
- **Design:**
  - Replace `ParseTrustProxy(raw string) bool` with `ParseTrustProxyConfig(raw string) (enabled bool, hops int)` (keep `ParseTrustProxy(raw) bool` delegating to it if exported callers remain, updating all internal callers to pass both values):
    - Case-insensitive `""`, `"false"`, `"0"`, `"no"`, `"off"`, `"none"` → `(false, 0)`.
    - Case-insensitive `"true"` → `(true, 0)` (leftmost non-empty `X-Forwarded-For`, matching legacy behavior when hop count is unspecified).
    - Positive integer `n` → `(true, n)`.
    - Non-positive integer or any unrecognized string → `(false, 0)` (fail-closed).
  - In `ExtractClientIPWithHops(r, enabled, hops)`: when `enabled && hops > 0`, split `X-Forwarded-For` on `,`, trim non-empty entries, and pick index `len(parts) - hops` (clamped to `0` if fewer entries exist), preventing spoofed leftmost headers from bypassing rate limiting.
- **Tests:** `FALSE`, `None`, `garbage`, `0`, `-1` return disabled; `1` picks rightmost entry; `2` picks second from right; spoofed leftmost IP is ignored when `hops=1`.

### A.8 Harden Webhook Callback Client
- **File:** `internal/terminal/exec_callback.go` (`302-335`, `559-573`).
- **Design:**
  - Set `CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }` on `httpClient` so 307/308 redirects cannot replay the body or `X-Gt-Signature-256` header.
  - Check `if len(ips) == 0 { return nil, errors.New("webhook host resolved to no IP addresses") }` before accessing `ips[0]`.
  - Evaluate `os.Getenv("GT_WEBHOOK_BLOCK_PRIVATE_IP") == "true"` dynamically inside `DialContext` (matching `ValidateCallbackConfig`).
  - Guard all reads/writes of `s.logs` with `s.mu` (copy pointer into a local variable under lock before logging in `deliverWithRetry`).
- **Tests:** Redirect response is not followed; concurrent `SetLogService` and callback delivery pass `-race`; dynamic `GT_WEBHOOK_BLOCK_PRIVATE_IP` toggle is honored.

---

## 3. Stage B — Bounded Async Writer, Backpressure & Connection Lifecycle

Eliminates synchronous blocking writes on multiplexed WebSocket read loops, activates real backpressure, fixes proxy timeouts/truncation bugs, and bounds graceful shutdown time.

### B.1 Shared Bounded Async Writer (`internal/protocol/async_queue.go`)
- **Why in `internal/protocol`:** `server`, `terminal`, and `agent` already import `internal/protocol`; placing `AsyncWriter` there avoids introducing a new package or import cycle.
- **Interface & behavior:**
  - `AsyncWriter` holds a mutex-protected FIFO queue of typed frames (`kind`: binary/text/raw bytes, optional pre-encoded payload copy), a `maxBytes int64` bound, `buffered atomic.Int64`, a condition variable (`sync.Cond`), a single drain goroutine, and `done chan struct{}`.
  - `Enqueue(frame) bool`: copies payload if caller may reuse buffer, fails immediately (`return false`) if closed or `buffered + len > maxBytes`, otherwise appends, increments `buffered`, signals drain goroutine, and returns `true`. **Never blocks on network I/O.**
  - `BufferedBytes() int64`: lock-free read of `buffered`.
  - `Close(drain bool)`: marks closed, signals drain goroutine; when `drain == false`, clears pending frames immediately and calls `onAbort` (cancels underlying write if needed); when `drain == true`, lets drain flush queued frames before closing.
  - `Wait()`: blocks until drain goroutine exits (used in cleanup/tests).
  - If the underlying `writeFn(frame)` returns an error, the drain goroutine stops, clears the queue, marks closed, and calls `onError(err)`.
- **Default limits:**
  - WS peer (`wsPeer`): `8 MiB` outbound queue, `15s` per-frame write timeout.
  - Per-stream proxy writer (`io.PipeWriter` / `net.Conn`): `4 MiB` queue, `30s` write deadline on `net.Conn`.

### B.2 `wsPeer` Async Queue & Real `BufferedAmount()`
- **File:** `internal/server/ws.go` (`92-133`).
- **Design:**
  - Route `SendBinary`, `SendText`, and `SendControl` through a single per-peer `protocol.AsyncWriter` so control frames (`proxy_tcp_close`, `proxy_http_end`) preserve strict FIFO order behind prior data frames.
  - `SendBinary`/`SendText` copy the frame and enqueue non-blockingly; queue overflow closes the peer (`StatusPolicyViolation` / going away) and returns an error.
  - `BufferedAmount()` returns `p.writer.BufferedBytes()`.
  - Re-enables slow-client drop in `internal/terminal/session.go:187`, least-buffered channel tie-breaking in `internal/terminal/proxy_bridge.go:354`, and TCP CONNECT backpressure in `internal/terminal/forward_proxy.go:555` and `internal/terminal/proxy_bridge.go:783`.
  - In `internal/terminal/forward_proxy.go:555-563`, replace the blind polling loop with a `select`/check that exits immediately when the stream or client socket is closed.

### B.3 Remove Blocking Writes from Agent & Hub WS Read Loops
- **Agent (`internal/agent/proxy_handler.go:388, 402`):**
  - Attach a `4 MiB` `protocol.AsyncWriter` to each active HTTP request body (`st.pw.Write`) and each active TCP socket (`st.conn.Write` with 30s write deadline). `HandleBinaryFrame` only calls non-blocking `Enqueue`; overflow aborts that single stream (`proxy_http_end` / `proxy_tcp_close`) without stalling other streams or heartbeats.
- **Hub (`internal/terminal/forward_proxy.go:482-492`):**
  - Attach a `4 MiB` `protocol.AsyncWriter` to each accepted CONNECT `net.Conn` (with 30s write deadline). `OnData` only enqueues; overflow or write error triggers `cleanup(true)` for that tunnel only.
- **Hub (`internal/terminal/proxy_bridge.go:1075-1086, 1514-1520`):**
  - `cliPeer.SendBinary` now enqueues non-blockingly via `wsPeer`'s `AsyncWriter` (and `httpRes` streaming already decouples via `state`). Overflow closes only the stalled CLI peer.

### B.4 Thread-Safe `protocol.Conn` Capabilities
- **Files:** `internal/protocol/ws.go`, `internal/agent/runner.go` (`581, 782-796, 824`).
- **Design:**
  - Guard `BinaryControl`, `BinaryFile`, `FramedTerminal`, and `ProtocolVersion` with `capsMu sync.RWMutex` behind `Caps()` / `SetCaps(...)` (or keep struct fields unexported / deprecated in favor of accessors across all call sites).
  - Ensure `SendControl`, `runner.go` (`registered` handler, `graceTimer`, `ptyBatcher`, `file_rpc` goroutine, `cronSched`, `secPanes`, `streamMgr`) all read/write capability flags through the synchronized methods.

### B.5 `agent-data-ws` Heartbeat & Idle Timeout
- **File:** `internal/terminal/proxy_bridge.go` (`29-30, 365-423`).
- **Design:**
  - Use the already-declared `dataChannelHeartbeatInterval` (30s) and `dataChannelHeartbeatTimeout` (75s) in `HandleAgentDataConnection`, mirroring `serveAgentWS`.
  - Track `lastActivity atomic.Int64` updated on every incoming message; a heartbeat goroutine sends `ping` when idle `>= 30s` and closes the socket when idle `> 75s`, ensuring `defer pb.handleAgentDataChannelDisconnected(ch)` frees the `maxDataChannelsPerHost` slot.

### B.6 HTTP Proxy Header Timeout, Mid-Stream Error Propagation, Abort & Upload Backpressure
- **Hub (`internal/terminal/proxy_bridge.go`):**
  - `964-988`: Wait on `proxy_http_headers` with an explicit timer (`opts.TimeoutMs`, defaulting to `60s`). On timeout, emit `proxy_http_abort` and respond `504 Gateway Timeout`.
  - `1019-1037`: Check the error returned by `state.nextChunk()`. If `err != nil` after headers were already flushed, call `panic(http.ErrAbortHandler)` so `net/http` aborts the TCP connection instead of emitting a valid `0\r\n\r\n` chunked terminator.
  - `1008-1033`: Wrap `proxy_http_abort` dispatch in `abortOnce sync.Once` and call it explicitly before returning on `w.Write` error so `defer stopCancel()` cannot prevent sending abort to the agent.
  - `929-960`: Apply backpressure in the request-body upload goroutine using `targetAgent.BufferedAmount()` (pause briefly when above high-water mark, exit promptly on `r.Context().Done()` or `active == false`).
- **Agent (`internal/agent/proxy_handler.go:482, 531-533`):**
  - Replace the whole-request wall-clock `context.WithTimeout` with an idle/inactivity `time.Timer` reset on request body reads, response header arrival, and response body writes, allowing active large transfers exceeding 60s to complete.
  - Reject duplicate `reqId` values already present in `p.httpReqs` instead of overwriting and leaking the prior request's cancel handle.

### B.7 Concurrent Graceful Shutdown & Singleflight Isolation
- **`wsHub.CloseAllClients` (`internal/server/ws.go:161-183`):**
  - Preserve the two-phase ordering (clients before agents so clients receive `1001 Going Away` instead of cascading `1012`).
  - Within each phase, close peers concurrently using a `sync.WaitGroup` with a `2s` per-peer close deadline (falling back to immediate underlying close when expired), guaranteeing both phases complete inside the 5s server shutdown deadline.
- **`ReleaseService` (`internal/server/download.go:151-160, 546, 681-731`):**
  - Run singleflight upstream manifest fetch and asset download using a detached `context.Background()` with service timeout (`manifestTimeout` / `upstreamTimeout`). Individual callers `select` on `flight.done` vs their own `ctx.Done()`, so one canceled client never poisons concurrent waiters.
  - In `EnsureReleaseAsset`, re-`os.Stat(filePath)` after waiting on `SHA256SUMS.txt` to avoid duplicate concurrent downloads.
  - When `GT_CLIENT_MANIFEST_TTL_MS` is non-numeric or negative, fall back to `defaultManifestTTL` (300s) instead of disabling caching (`0`).

### Stage B Tests
- Stalled upstream HTTP server / stalled CONNECT client / stalled CLI peer does not block concurrent streams or `ping/pong` on the same WS connection (`-race`).
- `wsPeer` queue overflow drops only the slow peer without blocking the writer caller; control frames never overtake queued data frames.
- Half-open `agent-data-ws` closes and frees its slot after idle timeout (using shortened test intervals).
- HTTP proxy: 504 on header timeout; aborted connection (no valid chunked EOF) on mid-stream error; `proxy_http_abort` sent on downstream write error; >timeout active stream survives under idle timeout; duplicate `reqId` rejected.
- `CloseAllClients` with unresponsive sockets returns within 5s.
- Canceling caller A of `ResolveLatestManifest`/`EnsureReleaseAsset` still succeeds for caller B.

---

## 4. Stage C — Concurrency Races, Data Integrity & State Machines

Resolves all remaining P0/P1 races, ordering bugs, resource leaks, and data-integrity defects across CLI, Agent, and Hub.

### C.1 CLI Client (`cmd/gt/main.go`, `internal/client/`)
- **HTTP `CONNECT` safety & ordered writes (`internal/client/proxy.go:201-220, 396-413, 507-527, 688-731`):**
  - Remove `stream` capture and `bufio.Reader` access from `onConnected`. Instead, signal `connectedCh` from `onConnected`, and let the single `handleHTTPProxyConn` goroutine wait on `<-connectedCh` (or `<-doneCh`), then write `HTTP/1.1 200 Connection Established\r\n\r\n`, drain `br.Buffered()` via `stream.Write`, and enter the `br.Read(buf)` loop. Eliminates both the nil-pointer dereference race on `stream` and concurrent `bufio.Reader` mutation.
  - In `TunnelStream`, hold `st.writeMu` across flushing `pendingWrites` and setting `st.isConnected = true`, and serialize direct `Write()` calls through `st.writeMu`, preventing post-connect writes from overtaking buffered pre-connect bytes.
  - In `TCPTunnelClient.readLoop`, call `t.cancel()` on exit so `heartbeatLoop` and listeners terminate immediately.
- **Plain HTTP proxy chunked body preservation (`internal/client/proxy.go:785-813`):**
  - Inspect `req.TransferEncoding` and `req.ContentLength`:
    - If chunked (`len(req.TransferEncoding) > 0`), write `Transfer-Encoding: chunked` and wrap the upstream writer in `httputil.NewChunkedWriter`.
    - Else if `req.ContentLength >= 0`, write `Content-Length: <n>` explicitly.
- **`gt exec` signal handling & terminal state lock (`cmd/gt/main.go:302`, `internal/client/exec.go:276-354, 430-465, 478-480`):**
  - Do not wrap `runExecWS`'s `ctx` with `signal.NotifyContext` in `cmd/gt/main.go`. Let `runExecWS` own `sigCh`:
    - First `SIGINT`: send `exec_kill(SIGINT)` and keep waiting for the remote process to exit or handle it.
    - Second `SIGINT`: restore terminal, cancel `wsCtx`, exit `130`.
    - `SIGTERM`: send `exec_kill(SIGTERM)`, restore terminal, cancel `wsCtx`, exit `143`.
  - Protect `rawState` and `stdinFD` with `termMu sync.Mutex` across `startInputPipeline` (including `time.AfterFunc` fallback) and `restoreTerminal`.
  - In `runPollExecWithStdin` (`632-686`), check `ctx.Err() != nil` before returning the 30-retry connection-lost error so remote `SIGTERM` cleanup runs reliably.

### C.2 Agent Runtime (`internal/agent/`)
- **TCP async dial state machine (`internal/agent/proxy_handler.go:393-405, 832-876, 908-920`):**
  - Insert the stream entry into `p.tcpSockets[streamID]` in `connecting` state **before** spawning the dial goroutine (carrying `cancelDial` and a bounded `pendingWrites` slice capped at e.g. `1 MiB`).
  - `connecting` entries count toward `maxConcurrent`.
  - `MsgProxyTCPData` arriving during dial appends in order to `pendingWrites` (closing stream on overflow) and flushes under stream lock before emitting/switching to direct `AsyncWriter` enqueue once dialed.
  - `proxy_tcp_close` and `CloseAll()` call `cancelDial()`, removing the entry so no socket leaks and no `proxy_tcp_connected` fires for a closed stream.
- **Main PTY `reset` context (`internal/agent/runner.go:919`):**
  - Store the daemon-lifetime context as `r.daemonCtx` in `RunDaemon` and pass `r.daemonCtx` (not `connCtx`) to `r.spawnMainPTY(...)` in `case "reset":`.
- **`pendingOut` & `StreamBatcher` ordering (`internal/agent/runner.go:352-384, 432-454`, `internal/agent/batcher.go:163-252`):**
  - Add `flushMu` in `Runner` so `flushPendingOutput` and live batch sends execute strictly in order. If sending chunk `i` fails, prepend `queue[i:]` back to the front of `r.pendingOut` rather than discarding trailing chunks or appending behind newer ones.
  - In `StreamBatcher`, add `flushMu` around `flushFn` invocations and track an active flush via `sync.WaitGroup` / mutex so `Close()` blocks until any in-flight timer flush completes; guarantees `closeMainPTY()` followed by `mainHist.Reset()` never receives stale bytes from the old PTY.
- **`CronScheduler` (`internal/agent/cron_scheduler.go:455-460, 572-576, 621-625`):**
  - Capture the created `*time.Timer` in a local variable and only `delete(s.activeTimers, jobID)` when `s.activeTimers[jobID] == self`.
  - Apply the `executionID` collision guard (append monotonic counter / random suffix on collision) for `"allow"` concurrency as well as `"forbid"`.
  - Write cached Hub scripts atomically via temp file in the same directory + `os.Rename`.
- **`StreamSessionManager` (`internal/agent/session_manager.go:151-156, 221-229`):**
  - Insert `m.sessions[opts.TaskID] = sess` **before** starting `sess.timeoutTimer`.
  - Pop `old` under `m.mu`, unlock, and then call `old.batcher.Close()` outside the lock.
- **Unix PTY `Kill()` fd cleanup (`internal/agent/pty_unix.go:109-158`):**
  - Close `p.ptmx` via `closeOnce sync.Once` in `Kill()` (as well as in `Wait()`), unblocking `Read()` even when detached child processes still hold the slave PTY fd open.
- **Daemon env override deduplication (`internal/agent/daemon.go:469-476`):**
  - Add `upsertEnv(base []string, overrides map[string]string) []string` to replace existing matching keys in-place (case-insensitive on Windows) rather than appending duplicates after `os.Environ()`, ensuring `GT_SERVER`, `GT_KEY`, and `GT_REPLACE_PID` overrides always take effect.

### C.3 Hub Terminal, Config, MCP & Web
- **`ExecService` fast-task callback race & context cancel (`internal/terminal/exec_service.go:152-273`):**
  - Record callback registration intent (or a `pendingCallback` struct) in `s.mu`-guarded state **before** dispatching `cmd_exec` (and before deleting `taskWaiters` on `waitMs` expiry). If `HandleAgentTaskFinished` fires before `StartExecution` finishes assigning `data`, either trigger callback delivery immediately with the stored metadata or cache the finished event for `StartExecution` to deliver on return.
  - Add `case <-ctx.Done():` to the `waitMs` `select` so canceled HTTP requests release waiters immediately.
- **`HTTPForwardProxy.handleConnect` `handle` race (`internal/terminal/forward_proxy.go:453-529`):**
  - Protect reads and writes of `handle` with `handleMu sync.Mutex` (and track `cleaned bool` under `handleMu` so if `cleanup` ran before `OpenLocalTCPStream` returned, the returned `h.Close()` is called immediately after return).
- **Check `SendControl` errors (`internal/terminal/proxy_bridge.go:1561`, `internal/terminal/exec_bridge.go:208`):**
  - On `SendControl` / `SendControlToAgent` error, roll back all inserted map entries and notify the CLI peer with an error frame instead of leaking the session/stream.
- **UTF-8 boundary buffering for terminal Text frames (`internal/terminal/session.go:199-203, 885-886`):**
  - Maintain a small trailing incomplete-UTF-8 carry buffer (at most 3 bytes) per broadcast stream (using `utf8.DecodeLastRune`) before sending `ws.SendText`, holding incomplete trailing multi-byte sequences until the next chunk arrives (flushing on close/reset). Prevents RFC 6455 code `1007` disconnects on split CJK/emoji sequences.
- **`HostManager` reconnect & pre-canceled RPC (`internal/terminal/host_manager.go:425, 883-976`):**
  - In `RegisterAgent`, treat `machineId` as conflicting only when `existingPeer != nil && existingPeer.IsOpen()`.
  - In `SendCmdRPC` and `SendFileRPC`, return `ctx.Err()` immediately before dispatching to the agent if `ctx.Err() != nil`.
- **`ConfigStore` atomic save & non-destructive load (`internal/config/store.go:76-150`):**
  - On `os.ErrNotExist`, initialize default config as before. On JSON syntax or read error, return the error instead of overwriting `config.json` with a blank default and destroying saved contexts/keys/agentName.
  - Implement `Save()` atomically: `os.CreateTemp(dir, ".config.*.tmp")` → `Chmod(0o600)` → `Write` → `Sync` → `Close` → `os.Rename`.
- **`gt mcp` REST adapter (`internal/mcp/rest_adapter.go:24, 37-98`):**
  - Return structured errors on non-2xx HTTP status codes (401, 429, 5xx, etc.) instead of treating responses without `"success": false` as success.
  - Wrap `resp.Body` in `io.LimitReader(resp.Body, 16*1024*1024)` (and fail if exceeded).
  - Raise HTTP client timeout to `90s` so it exceeds `gt_exec`'s maximum `waitMs` (`60s`).
- **`acceptsGzip` `q=0` parsing (`internal/web/web.go:129-152`):**
  - Properly split comma-separated encodings and `;`-separated parameters, parsing `q=<float>` regardless of parameter position or trailing zeros (`q=0`, `q=0.0000`, `q=0;level=1`).
- **Gzip download error trailer (`internal/server/terminal_routes.go:477-488`):**
  - Remove unconditional `defer gz.Close()`; call `gz.Close()` only after `io.Copy` returns `nil`, and `panic(http.ErrAbortHandler)` on mid-stream read/write failure so decompressors detect truncation.

### Stage C Tests
- CLI: `CONNECT` pipelined data race (`-race`), pre-connect write ordering, chunked POST forwarding, `gt exec` first/second `SIGINT` and `SIGTERM` exit code `143`, `-it` fallback timer vs `restoreTerminal` (`-race`).
- Agent: early TCP data + cancel during dial, `reset` followed by reconnect still respawns PTY, `pendingOut` & `StreamBatcher` order under failure and `Close()`, timer replacement race, `"allow"` cron same-ms distinct IDs, `Kill()` closes `ptmx` with child holding slave fd, `upsertEnv` overrides pre-existing `GT_KEY`/`GT_REPLACE_PID`.
- Hub/Config/MCP/Web: instant `exec` webhook callback fires reliably, `ctx.Done()` cancels `waitMs`, `handleConnect` early `proxy_tcp_close` race (`-race`), split multi-byte UTF-8 emits valid WS text frames, `ConfigStore.Load` preserves corrupted file, `RestAdapter` surfaces HTTP 401/429 and caps body size, `acceptsGzip` rejects `gzip;q=0.0000` and `gzip;level=1;q=0`.

---

## 5. Stage D — Windows Runtime Fixes & CI Regression Tests

Fixes Windows ConPTY execution, command quoting, signal semantics, liveness probing, and environment casing.

### D.1 Interactive Shell & ConPTY Command Quoting
- **Files:** `internal/agent/pty.go` (`50-58`), `internal/agent/pty_windows.go` (`33-51`).
- **Design:**
  - In `buildShellCmdAndArgs` for Windows, detect interactive shell launches (`trimmed == ""`, matches `effectiveShell` case-insensitively, or matches base names `cmd`/`cmd.exe`/`powershell`/`powershell.exe`/`pwsh`/`pwsh.exe`) and return `(effectiveShell, nil)` instead of `cmd.exe /s /c <shell>` or `powershell.exe -Command ""`.
  - Add a shared `buildWindowsShellCmdLine(shell, command string) string` helper used by both `pty_windows.go` (via `cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: ...}`, supported directly by `github.com/aymanbagabas/go-pty@v0.2.3/cmd_windows.go:58-61`) and `proc_windows.go`:
    - Quote `shell` whenever it contains whitespace and is not already quoted.
    - For `cmd.exe` with a non-empty command, format `<quotedShell> /s /c "<command>"`, bypassing MSVCRT `windows.ComposeCommandLine` `\"` escaping.
    - For interactive `cmd.exe` (empty command), format `<quotedShell>`.
    - For PowerShell/pwsh, keep `-Command <command>` (or no `-Command` when interactive).

### D.2 Process Tree Signals & Hidden `taskkill` Window
- **Files:** `internal/agent/proc_windows.go` (`53-59`, `78-88`), `internal/agent/pipe.go` (`104-106`).
- **Design:**
  - Reuse `buildWindowsShellCmdLine` in `newShellCmd` so custom shells with spaces work reliably.
  - Set `SysProcAttr: &syscall.SysProcAttr{HideWindow: true}` on `taskkill` calls.
  - In `KillProcessTree(pid, sig)`:
    - When `sig == "SIGINT"`, attempt `GenerateConsoleCtrlEvent(CTRL_BREAK_EVENT, uint32(pid))` (children are spawned with `CREATE_NEW_PROCESS_GROUP` via `SetChildProcessAttr`). Only fall back to `taskkill /T /F` when explicitly escalated (`SIGKILL`/`SIGTERM`) or when the caller requests force termination.
    - Ensure `pipe.go` distinguishes first `Ctrl+C` (`SIGINT`) from forced termination rather than killing the entire tree unconditionally on the first press.

### D.3 Fix `IsPIDAlive` Exit Code `259` False Positive
- **File:** `internal/agent/proc_windows.go` (`61-76`).
- **Design:**
  - Open the process with `SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION` (`0x00101000`); keep returning `true` on `ERROR_ACCESS_DENIED`.
  - Call `syscall.WaitForSingleObject(h, 0)`: return `true` if `WAIT_TIMEOUT`, `false` if `WAIT_OBJECT_0` (even when exit code happens to be `259` / `STILL_ACTIVE`). If `OpenProcess` with `SYNCHRONIZE` fails for an unexpected reason, fall back to `GetExitCodeProcess`.

### D.4 Case-Insensitive Environment Deduplication on Windows
- **File:** `internal/agent/task_manager.go` (`661-692`).
- **Design:**
  - In `buildTaskEnv`, track keys using `strings.ToUpper(key)` when `runtime.GOOS == "windows"` (storing the latest key name and value in an ordered map/slice), so overriding `Path` via `PATH` produces exactly one deterministic entry.

### Stage D Tests (Executed on `windows-latest` CI)
- `buildShellCmdAndArgs` and `buildWindowsShellCmdLine` unit tests (empty command, shell-only name, paths with spaces, embedded double quotes for `cmd.exe`, PowerShell interactive vs `-Command`).
- Integration test spawning a ConPTY / pipe command containing spaces and double quotes.
- `IsPIDAlive` test spawning a process that exits with code `259` and asserting `IsPIDAlive(pid) == false`.
- `buildTaskEnv` test verifying deterministic case-insensitive override (`Path` + `PATH`) with no duplicate keys.
- `KillProcessTree` test verifying `SIGINT` path does not unconditionally invoke `taskkill /F` and `taskkill` runs with `HideWindow: true`.

---

## 6. Key Risks & Rollback Strategy

- **Async writer overflow tuning (Stage B):** If the `8 MiB` WS queue or `4 MiB` per-stream queue is too small for legitimate bursts, slow connections could disconnect prematurely. Keep limits as package constants so tuning requires a one-line change, and test with high-throughput streaming downloads/speedtests in Stage B.
- **Signal handling change in `gt exec` (Stage C):** Removing `signal.NotifyContext` means all exits under `SIGINT`/`SIGTERM` depend on `runExecWS`'s `sigCh` handler (and HTTP fallback polling checking `ctx.Err()`). Verify both interactive (`-it`) and non-interactive streaming/polling modes end-to-end against a real Hub and a signal-trapping remote command.
- **Windows `GenerateConsoleCtrlEvent` limitation (Stage D):** Console control events only reach children sharing the caller's console/attached console group; headless/detached pipe processes may ignore `CTRL_BREAK_EVENT`. Closing stdin or escalating on a second `Ctrl+C` / `SIGTERM` guarantees termination never hangs permanently.
- **Rollback:** Each stage lands as an independent PR/commit with full CI verification, so any regression can be reverted cleanly at the stage boundary.
