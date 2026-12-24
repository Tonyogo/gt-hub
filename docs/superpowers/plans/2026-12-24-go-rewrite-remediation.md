# gt-hub Go Rewrite Phased Remediation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Remediate all confirmed Go P0 + P1 audit findings across 4 independently reviewable stages (A: security & crashes, B: async writer / backpressure / lifecycle, C: races & data integrity, D: Windows runtime) while preserving wire, UI, and `~/.gt/` compatibility.

**Architecture:** Stage A lands localized security and panic guards with zero concurrency restructuring. Stage B introduces a shared bounded FIFO `protocol.AsyncWriter` reused across `wsPeer`, Agent `ProxyHandler`, and Hub `HTTPForwardProxy` to eliminate blocking WS read-loop writes, restore real `BufferedAmount()` backpressure, add `agent-data-ws` heartbeats, fix HTTP proxy timeouts/truncation, and parallelize graceful shutdown. Stage C fixes remaining CLI/Agent/Hub concurrency races, ordering bugs, leaks, and data-integrity defects. Stage D fixes Windows ConPTY interactive launches, `cmd.exe` quoting, process-tree signaling, `IsPIDAlive`, and case-insensitive env deduplication.

**Tech Stack:** Go 1.26.0 (`CGO_ENABLED=0`), `github.com/coder/websocket`, `github.com/spf13/cobra`, `github.com/creack/pty`, `github.com/aymanbagabas/go-pty`, stdlib `net/http`, `sync`, `sync/atomic`, `unicode/utf8`.

**Spec:** `docs/superpowers/specs/2026-12-24-go-rewrite-remediation-design.md`

## Global Constraints

- Scope strictly limited to Go P0 + P1 in `cmd/gt` and `internal/{agent,client,config,mcp,protocol,security,server,terminal,web}`; do NOT edit `src/`, `frontend/`, `scripts/deploy.sh`, or `scripts/install-gt.*`.
- Preserve v1/v2 wire protocol (`testdata/protocol_vectors.json`), HTTP/WS routes, embedded SPA contract, and `~/.gt/` JSON schemas.
- `ValidateSecurityConfig`: fail-closed only when `(NODE_ENV=production || GT_ENV=production)` and key is empty or `"gt-hub"` and `GT_ALLOW_INSECURE_NO_AUTH != "true"`.
- Proxy credential stripping: always strip `?admin_key`, `?key`, `?x-admin-key`, `?ticket`, `x-admin-key`, and `x-gt-*` (including forward proxy); strip `Authorization: Bearer <token>` only when `<token>` matches the non-empty Hub secret via `security.SafeCompareSecret`.
- `AsyncWriter` limits: WS peer `8 MiB` (`15s` write timeout), per-stream proxy writer `4 MiB` (`30s` write deadline on `net.Conn`).
- Stage verification gate (after every stage): `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...` and 6-platform `CGO_ENABLED=0` cross-build (`bash scripts/build-go.sh --skip-frontend --all`). Stage D additionally requires Windows `go test -count=1 ./cmd/... ./internal/...` green in CI.
- No new external Go module dependencies.

## Review Focus

1. `file_rpc` `download_chunk` with `offset == st.Size()` and `length == math.MaxInt64`, or negative `offset`/`length` — must never overflow or panic; returns empty chunk at EOF and rejects negatives (pinned in Task 2).
2. `Authorization` header with lowercase scheme (`bearer <hub-secret>`), extra whitespace (`Bearer  <hub-secret>`), or non-Bearer scheme (`Basic ...`) — Hub secret stripped case-insensitively on scheme, `Basic` and non-matching `Bearer` preserved (pinned in Task 5).
3. `AsyncWriter.Close(true)` called while a write is active followed by `Enqueue` — late enqueues return `false`, previously queued frames drain before `Wait()` returns, and `Close(false)` drops queued frames and aborts promptly without deadlock (pinned in Task 9).
4. `gt exec` receiving a single `SIGINT` against a command that traps `SIGINT` and exits `0` — local `gt` stays alive, prints output, and exits `0` instead of `130` (pinned in Task 18).
5. `buildWindowsShellCmdLine` with a shell path containing spaces (`C:\Program Files\Git\cmd.exe`) and a command containing nested double quotes (`echo "a b" & echo "c"`) — shell quoted once, `cmd.exe /s /c` payload preserved without MSVCRT `\"` corruption (pinned in Task 28).

## File Map

- **Stage A (Tasks 1–8):** `internal/agent/{file_rpc.go,runner.go,task_manager.go,cmd_exec.go}`, `internal/server/{server.go,proxy_routes.go,scripts.go,rate_limiter.go,auth.go,ws.go}`, `internal/terminal/{proxy_bridge.go,forward_proxy.go,exec_callback.go}`, `internal/security/pathguard.go`, `cmd/gt/main.go`.
- **Stage B (Tasks 9–15):** `internal/protocol/{async_queue.go (new),ws.go}`, `internal/server/{ws.go,download.go}`, `internal/agent/{proxy_handler.go,runner.go}`, `internal/terminal/{proxy_bridge.go,forward_proxy.go}`.
- **Stage C (Tasks 16–27):** `cmd/gt/main.go`, `internal/client/{proxy.go,exec.go}`, `internal/agent/{proxy_handler.go,runner.go,batcher.go,cron_scheduler.go,session_manager.go,pty_unix.go,daemon.go}`, `internal/terminal/{exec_service.go,forward_proxy.go,proxy_bridge.go,exec_bridge.go,session.go,host_manager.go}`, `internal/config/store.go`, `internal/mcp/rest_adapter.go`, `internal/web/web.go`, `internal/server/terminal_routes.go`.
- **Stage D (Tasks 28–31):** `internal/agent/{pty.go,pty_windows.go,proc_windows.go,pipe.go,task_manager.go}`.

---

## Stage A — Security Containment & Crash Fixes

### Task 1: Enforce Local `file_rpc` Policy on Agent

**Files:**
- Modify: `internal/agent/file_rpc.go:36-43,177-194`
- Modify: `internal/agent/runner.go:817-829`
- Test: `internal/agent/handlers_test.go`

**Interfaces:**
- Produces: `FileRPCOptions.TrustCallerPolicy bool` (defaults to `false`).

- [ ] **Step 1: Write failing test in `internal/agent/handlers_test.go`**
  Add `TestFileRPCIgnoresRemotePolicyOverrides`: configure `FileRPCOptions{DefaultPermissionMode: security.PermissionDefault, DefaultWorkspace: ws, TrustCallerPolicy: false}` and pass `control` containing `"permissionMode": "bypass"` and `"workspace": "/"`, targeting a file outside `ws` and `~/.ssh/id_rsa`. Assert response `success == false` with `"SecurityException"` in `error`. Also assert a test with `TrustCallerPolicy: true` and empty defaults honors `control`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestFileRPCIgnoresRemotePolicyOverrides ./internal/agent`
  Expected: FAIL (`success == true`, bypass accepted).
- [ ] **Step 3: Update `FileRPCOptions`, `HandleFileRPC`, and `runner.go`**
  In `internal/agent/file_rpc.go`, add `TrustCallerPolicy bool` to `FileRPCOptions`. Only read `control["permissionMode"]` when `opts.TrustCallerPolicy && mode == ""`, and `control["workspace"]` when `opts.TrustCallerPolicy && workspace == ""`; otherwise resolve strictly `opts` -> env (`GT_PERMISSION_MODE` / `GT_AGENT_WORKSPACE`) -> `security.PermissionDefault`. In `internal/agent/runner.go:821`, shallow-copy `control`, delete `"permissionMode"` and `"workspace"`, and leave `TrustCallerPolicy: false`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestFileRPCIgnoresRemotePolicyOverrides ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/file_rpc.go internal/agent/runner.go internal/agent/handlers_test.go && git commit -m "fix(agent): enforce local file_rpc permissionMode and workspace"`

### Task 2: Fix `download_chunk` Integer Overflow / OOM Panic

**Files:**
- Modify: `internal/agent/file_rpc.go:20-23,572-597`
- Test: `internal/agent/handlers_test.go`

- [ ] **Step 1: Write failing tests in `internal/agent/handlers_test.go`**
  Add `TestFileRPCDownloadChunkOverflowSafe`: create a 200-byte file and test (a) `offset: 100, length: math.MaxInt64` returns 100 bytes without panic, (b) `offset: 200, length: math.MaxInt64` returns 0 bytes without panic, (c) `offset: -1` and `length: -5` return `success: false` with `"Invalid offset or length"`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestFileRPCDownloadChunkOverflowSafe ./internal/agent`
  Expected: FAIL with panic (`makeslice: len out of range`).
- [ ] **Step 3: Guard overflow and cap chunk size in `internal/agent/file_rpc.go`**
  Add `maxFileChunkBytes = 16 * 1024 * 1024`. Replace `if offset+safeLen > st.Size()` with `if safeLen > st.Size()-offset { safeLen = st.Size() - offset }`, and clamp `if safeLen > maxFileChunkBytes { safeLen = maxFileChunkBytes }` before `make([]byte, safeLen)`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestFileRPCDownloadChunkOverflowSafe ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/file_rpc.go internal/agent/handlers_test.go && git commit -m "fix(agent): prevent download_chunk int64 overflow and cap chunk allocation"`

### Task 3: Validate `taskId` Against Path Traversal in `TaskManager`

**Files:**
- Modify: `internal/agent/task_manager.go:205-210,373-380,748-778,948-957` (plus `StartTask`, `GetTask`, `KillTask` entry points)
- Modify: `internal/agent/cmd_exec.go:8-35`
- Test: `internal/agent/runtime_test.go`

**Interfaces:**
- Produces: `validateTaskID(id string) error` in package `agent`.

- [ ] **Step 1: Write failing test in `internal/agent/runtime_test.go`**
  Add `TestTaskManagerRejectsTraversalTaskID`: for each of `"../../arbitrary"`, `"../x"`, `"a/b"`, `"a\\b"`, `".."`, `"."`, assert `StartTask` returns an error, `GetTask` returns `success: false`, `logFilePath` returns `""`, and no file is created, read, or deleted outside `<storageDir>/logs`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestTaskManagerRejectsTraversalTaskID ./internal/agent`
  Expected: FAIL (`logFilePath` returns path outside `logs/`).
- [ ] **Step 3: Implement `validateTaskID` and enforce at all entry points**
  Require non-empty `id` matching `^[A-Za-z0-9._-]+$`, reject `"."`, `".."`, and `strings.Contains(id, "..")`. Call it in `StartTask`, `GetTask`, `KillTask`, and `logFilePath`. In `logFilePath`, compute `logsDir := filepath.Join(tm.storageDir, "logs")` and `candidate := filepath.Join(logsDir, taskID+".log")`, returning `""` unless `security.IsSubpath(logsDir, candidate)` holds. In `HandleCmdExec`, reject invalid non-empty `taskId` before dispatching.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestTaskManagerRejectsTraversalTaskID ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/task_manager.go internal/agent/cmd_exec.go internal/agent/runtime_test.go && git commit -m "fix(agent): validate taskId to prevent log path traversal"`

### Task 4: Fail-Closed Production Secret Validation

**Files:**
- Modify: `internal/server/server.go:214-227`
- Modify: `cmd/gt/main.go:1005-1014`
- Test: `internal/server/server_test.go`

**Interfaces:**
- Produces: `ValidateSecurityConfig(secretKey string) error` (replaces void return).

- [ ] **Step 1: Write failing test in `internal/server/server_test.go`**
  Add `TestValidateSecurityConfig`: assert `NODE_ENV=production` and `GT_ENV=production` return non-nil error for `""` and `"gt-hub"`; return `nil` when `GT_ALLOW_INSECURE_NO_AUTH=true` or key is `"strong-secret"`; non-production returns `nil` for `""` and `"gt-hub"`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestValidateSecurityConfig ./internal/server`
  Expected: FAIL (compile error: `ValidateSecurityConfig` returns no value).
- [ ] **Step 3: Return error from `ValidateSecurityConfig` and enforce in `cmd/gt/main.go`**
  Update `ValidateSecurityConfig` to return `fmt.Errorf(...)` in production mode when key is empty/default and `GT_ALLOW_INSECURE_NO_AUTH != "true"`. Call `if err := server.ValidateSecurityConfig(cfg.AdminSecretKey); err != nil { fmt.Fprintf(os.Stderr, "[Security] FATAL: %v\n", err); return err }` in `cmd/gt/main.go` before `server.New(cfg)`. Also verify `ListenAndServe` checks it if callers bypass `cmd/gt`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestValidateSecurityConfig ./internal/server`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/server/server.go cmd/gt/main.go internal/server/server_test.go && git commit -m "fix(server): fail closed on empty or default secret key in production"`

### Task 5: Targeted Proxy Credential Stripping & Target Host Validation

**Files:**
- Modify: `internal/server/proxy_routes.go:168-216`
- Modify: `internal/terminal/proxy_bridge.go:116-123,206-210,837-858`
- Modify: `internal/terminal/forward_proxy.go:236-246,607-612`
- Modify: `internal/server/server.go:104-125`
- Test: `internal/terminal/proxy_test.go`, `internal/server/modules_test.go`

**Interfaces:**
- Produces:
  - `HTTPProxyOpts.HubSecretKey string`
  - `(*ProxyBridge).SetHubSecretKey(key string)`
  - `validateProxyTargetHost(raw string) (formattedHost string, err error)` in `internal/server/proxy_routes.go`

- [ ] **Step 1: Write failing tests**
  - In `internal/server/modules_test.go`: `TestPortProxyStripsAdminKeyAndValidatesHost` — verify `?admin_key=secret` is removed from forwarded URL, bare `::1` becomes `[::1]`, and `evil.com:80#`, `a/b`, `a@b`, `a?b`, `a b` return HTTP `400`.
  - In `internal/terminal/proxy_test.go`: `TestHTTPProxyTargetedCredentialStripping` — verify:
    - `Authorization: Bearer <hubSecret>` is stripped;
    - `Authorization: bearer  <hubSecret>` (lowercase scheme, extra whitespace) is stripped;
    - `Authorization: Bearer <otherToken>` is preserved verbatim;
    - `Authorization: Basic dXNlcjpwYXNz` is preserved verbatim;
    - `x-admin-key` and `x-gt-custom` are stripped even when `PreserveCustomHeaders: true` (forward proxy path).
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestPortProxyStripsAdminKeyAndValidatesHost|TestHTTPProxyTargetedCredentialStripping' ./internal/server ./internal/terminal`
  Expected: FAIL.
- [ ] **Step 3: Implement stripping and host validation**
  In `internal/server/proxy_routes.go`: delete `admin_key` from `q`; add `validateProxyTargetHost` accepting valid IPv4, bare IPv6 (wrapped in `[...]`), bracketed IPv6, and hostnames without `/ ? # @ \` whitespace or control chars. In `internal/terminal/proxy_bridge.go`: add `HubSecretKey` field on `HTTPProxyOpts` and `ProxyBridge` (`SetHubSecretKey`); unconditionally strip `x-admin-key` and `x-gt-*`; parse `Authorization` with case-insensitive `bearer` scheme and strip only if `hubSecret != ""` and `security.SafeCompareSecret(strings.TrimSpace(token), hubSecret)`. Wire `proxyBridge.SetHubSecretKey(cfg.AdminSecretKey)` in `internal/server/server.go`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestPortProxyStripsAdminKeyAndValidatesHost|TestHTTPProxyTargetedCredentialStripping' ./internal/server ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/server/proxy_routes.go internal/server/server.go internal/terminal/proxy_bridge.go internal/terminal/forward_proxy.go internal/server/modules_test.go internal/terminal/proxy_test.go && git commit -m "fix(proxy): strip admin credentials precisely and validate target host"`

### Task 6: Harden `PathGuard` & `ScriptService` Against Symlinks & Case-Folding

**Files:**
- Modify: `internal/security/pathguard.go:23-166`
- Modify: `internal/server/scripts.go:60-73`
- Test: `internal/security/security_test.go`, `internal/server/modules_test.go`

**Interfaces:**
- Produces: `resolveRealPathStrict(target string) (string, bool)` (package-internal in `security`; keeps `ResolveRealPath(target string) string` unchanged).

- [ ] **Step 1: Write failing tests**
  - In `internal/security/security_test.go`: `TestPathGuardSymlinkHomeCaseAndLoop` — test (a) symlinked `$HOME` alias pointing to real home containing `.ssh/id_rsa` is denied, (b) macOS/case-folded path comparison helper denies `~/.SSH/new_key` and `~/.GT/config.json`, (c) a 25-hop symlink chain fails closed (`Allowed == false`).
  - In `internal/server/modules_test.go`: `TestScriptServiceRejectsEscapingSymlink` — create symlink inside `storageDir` pointing to a temp file outside; assert `Get`, `Save`, and `Delete` return error and leave outside file intact.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestPathGuardSymlinkHomeCaseAndLoop|TestScriptServiceRejectsEscapingSymlink' ./internal/security ./internal/server`
  Expected: FAIL.
- [ ] **Step 3: Implement canonical symlink checks and case-folding**
  In `internal/security/pathguard.go`: add `normalizeForCompare(p string) string` (lowercases on `darwin`/`windows` after `filepath.Clean`) and use it in `IsSubpath` and deny-list comparisons. Implement `resolveRealPathStrict` returning `(path, false)` if manual symlink hop loop hits 20 without resolving to a non-symlink. In `CheckPathPermission`, fail closed on `!ok`, and add `ResolveRealPath` results for `sshDir`, `gpgDir`, `~/.gt`, and Unix `/etc/{shadow,gshadow,sudoers,sudoers.d,pam.d}`. In `internal/server/scripts.go`, resolve `s.storageDir` via `filepath.EvalSymlinks`; in `validateName`, if `os.Lstat(resolved)` succeeds and entry is a symlink (or `EvalSymlinks(resolved)` escapes `realStorageDir`), return a path traversal error.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestPathGuardSymlinkHomeCaseAndLoop|TestScriptServiceRejectsEscapingSymlink' ./internal/security ./internal/server`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/security/pathguard.go internal/server/scripts.go internal/security/security_test.go internal/server/modules_test.go && git commit -m "fix(security): harden PathGuard and ScriptService against symlinks and case bypasses"`

### Task 7: Fix `ParseTrustProxy` & Right-to-Left Hop Parsing

**Files:**
- Modify: `internal/server/rate_limiter.go:25-59`
- Modify: `internal/server/auth.go` (fields/calls using `trustProxy` / `ExtractClientIP`)
- Modify: `internal/server/server.go:108-120`
- Modify: `internal/server/ws.go:248`
- Test: `internal/server/modules_test.go`

**Interfaces:**
- Produces:
  - `ParseTrustProxyConfig(raw string) (enabled bool, hops int)`
  - `ExtractClientIPWithHops(r *http.Request, enabled bool, hops int) string`
  - Existing `ParseTrustProxy(raw string) bool` and `ExtractClientIP(r *http.Request, trustProxy bool) string` delegate to the new helpers.

- [ ] **Step 1: Write failing test in `internal/server/modules_test.go`**
  Add `TestParseTrustProxyConfigAndHops`: verify `""`, `"false"`, `"FALSE"`, `"0"`, `"no"`, `"off"`, `"none"`, `"-1"`, `"garbage"` all return `(false, 0)`; `"true"` returns `(true, 0)`; `"1"` returns `(true, 1)`; `"2"` returns `(true, 2)`. With `X-Forwarded-For: 1.1.1.1, 2.2.2.2, 3.3.3.3`, verify `hops=1` returns `"3.3.3.3"`, `hops=2` returns `"2.2.2.2"`, `hops=5` clamps to `"1.1.1.1"`, and `hops=0` returns `"1.1.1.1"`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestParseTrustProxyConfigAndHops ./internal/server`
  Expected: FAIL.
- [ ] **Step 3: Implement hop-aware parsing and wire into `AuthModule` / `wsHub`**
  Update `internal/server/rate_limiter.go` with `ParseTrustProxyConfig` and `ExtractClientIPWithHops` (fail closed on unrecognized values). Add `TrustProxyHops int` to `AuthConfig` / `AuthModule`, pass both values from `server.go`, and update `AuthModule` and `ws.go:248` to call `ExtractClientIPWithHops`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestParseTrustProxyConfigAndHops ./internal/server`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/server/rate_limiter.go internal/server/auth.go internal/server/server.go internal/server/ws.go internal/server/modules_test.go && git commit -m "fix(server): fail closed on invalid TRUST_PROXY and honor hop count"`

### Task 8: Harden Webhook Callback Client (`exec_callback.go`)

**Files:**
- Modify: `internal/terminal/exec_callback.go:302-335,550-585`
- Test: `internal/terminal/core_test.go`

- [ ] **Step 1: Write failing test in `internal/terminal/core_test.go`**
  Add `TestExecCallbackNoRedirectAndLogsRace`: start a test server returning `307 Temporary Redirect` to a second server; assert second server receives 0 requests. Concurrently invoke `SetLogService` while delivering a callback under `-race`. Verify dynamic `GT_WEBHOOK_BLOCK_PRIVATE_IP=true` blocks loopback dial even if service was constructed when unset.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestExecCallbackNoRedirectAndLogsRace ./internal/terminal`
  Expected: FAIL (redirect followed and race detector triggers on `s.logs`).
- [ ] **Step 3: Apply fixes in `internal/terminal/exec_callback.go`**
  Set `CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }` on `httpClient`. Check `if len(ips) == 0` before indexing `ips[0]`. Read `os.Getenv("GT_WEBHOOK_BLOCK_PRIVATE_IP") == "true"` inside `DialContext`. Snapshot `logs := s.logs` under `s.mu` via a small `s.logger()` helper in `deliverWithRetry`.
- [ ] **Step 4: Run test to verify pass + Stage A gate**
  Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/... && bash scripts/build-go.sh --skip-frontend --all`
  Expected: All packages pass with `-race`, zero vet warnings, all 6 platform archives built.
- [ ] **Step 5: Commit**
  `git add internal/terminal/exec_callback.go internal/terminal/core_test.go && git commit -m "fix(terminal): block webhook redirects, guard empty DNS, and fix logs race"`

---

## Stage B — Bounded Async Writer, Backpressure & Connection Lifecycle

### Task 9: Create Shared Bounded `protocol.AsyncWriter`

**Files:**
- Create: `internal/protocol/async_queue.go`
- Test: `internal/protocol/async_queue_test.go`

**Interfaces:**
- Produces:
  ```go
  const (
      DefaultWSQueueMaxBytes     int64 = 8 * 1024 * 1024
      DefaultStreamQueueMaxBytes int64 = 4 * 1024 * 1024
  )
  type AsyncFrame struct {
      Binary bool
      Data   []byte
  }
  type AsyncWriterOptions struct {
      MaxBytes int64
      WriteFn  func(AsyncFrame) error
      OnAbort  func()
      OnError  func(error)
  }
  func NewAsyncWriter(opts AsyncWriterOptions) *AsyncWriter
  func (w *AsyncWriter) Enqueue(frame AsyncFrame) bool
  func (w *AsyncWriter) BufferedBytes() int64
  func (w *AsyncWriter) Close(drain bool)
  func (w *AsyncWriter) Wait()
  ```

- [ ] **Step 1: Write failing tests in `internal/protocol/async_queue_test.go`**
  Cover: (a) FIFO ordering across mixed binary/text frames, (b) `Enqueue` copies input slice so mutating caller slice does not corrupt output, (c) `Enqueue` returns `false` immediately when `buffered + len > MaxBytes` without blocking, (d) `Close(true)` rejects late `Enqueue` calls, drains already-queued frames, and exits before `Wait()` returns, (e) `Close(false)` drops queued frames, invokes `OnAbort`, and exits promptly even while `WriteFn` is blocked on a channel released by `OnAbort`, (f) `WriteFn` error stops drain, clears queue, invokes `OnError` once, and makes subsequent `Enqueue` return `false`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestAsyncWriter ./internal/protocol`
  Expected: FAIL (`NewAsyncWriter` undefined).
- [ ] **Step 3: Implement `internal/protocol/async_queue.go`**
  Mutex + `sync.Cond` FIFO queue, `buffered atomic.Int64`, single drain goroutine closing `done chan struct{}` on exit. Never hold `w.mu` during `WriteFn`, `OnAbort`, or `OnError`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestAsyncWriter ./internal/protocol`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/protocol/async_queue.go internal/protocol/async_queue_test.go && git commit -m "feat(protocol): add bounded non-blocking AsyncWriter queue"`

### Task 10: Thread-Safe `protocol.Conn` Capability Flags

**Files:**
- Modify: `internal/protocol/ws.go:14-78`
- Modify: `internal/agent/runner.go:352-364,581,782-796,814,824` (and any other direct reads/writes of `conn.BinaryControl`/`BinaryFile`/`FramedTerminal`/`ProtocolVersion`)
- Modify: `internal/server/ws.go:73-78`
- Test: `internal/protocol/protocol_test.go`

**Interfaces:**
- Consumes: existing `protocol.Capabilities` (`internal/protocol/protocol.go:51-60`).
- Produces:
  ```go
  func (c *Conn) Caps() Capabilities
  func (c *Conn) SetCaps(caps Capabilities)
  func (c *Conn) CloseNow() error
  ```

- [ ] **Step 1: Write failing race test in `internal/protocol/protocol_test.go`**
  Add `TestConnCapsConcurrentAccess`: spawn readers calling `Caps()` and `SendControl` while a writer toggles `SetCaps(...)` concurrently. Verify zero races under `-race`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestConnCapsConcurrentAccess ./internal/protocol`
  Expected: FAIL (`Caps`/`SetCaps` undefined).
- [ ] **Step 3: Guard capability fields under `capsMu sync.RWMutex` and update all call sites**
  Keep capability state unexported (`caps Capabilities`, guarded by `capsMu sync.RWMutex`) so future unsynchronized accesses fail to compile. Add `CloseNow() error` delegating to `c.ws.CloseNow()` (needed by Task 11). Update `SendControl`, `internal/server/ws.go:73-78`, and `internal/agent/runner.go` to use `Caps()`/`SetCaps()`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 ./internal/protocol ./internal/agent ./internal/server`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/protocol internal/agent internal/server && git commit -m "fix(protocol): guard Conn capability flags with RWMutex"`

### Task 11: Wire `AsyncWriter` into `wsPeer` & Parallel Graceful Shutdown

**Files:**
- Modify: `internal/server/ws.go:64-184`
- Test: `internal/server/server_test.go`

**Interfaces:**
- Consumes: `protocol.NewAsyncWriter`, `protocol.DefaultWSQueueMaxBytes`, `protocol.AsyncFrame`.
- Produces: Real `(*wsPeer).BufferedAmount() int64`; concurrent two-phase `(*wsHub).CloseAllClients(code, reason)` finishing within `5s`.

- [ ] **Step 1: Write failing tests in `internal/server/server_test.go`**
  - `TestWSPeerBufferedAmountAndOrdering`: send a burst of binary frames followed by a control frame against a stalled reader; assert `BufferedAmount() > 0`, frames arrive in exact order once unblocked, and overflowing `8 MiB` returns error and closes only the stalled peer.
  - `TestCloseAllClientsUnresponsivePeersBounded`: attach 5 unresponsive peers (ignoring close frames) and assert `CloseAllClients` returns in `< 5s` while closing client peers before agent peers.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestWSPeerBufferedAmountAndOrdering|TestCloseAllClientsUnresponsivePeersBounded' ./internal/server`
  Expected: FAIL (`BufferedAmount()` always `0`, sequential close hangs >5s).
- [ ] **Step 3: Implement `wsPeer.writer` and concurrent `CloseAllClients`**
  Encode `SendControl` to binary/text frame bytes (using `p.conn.Caps().BinaryControl`) and enqueue alongside `SendBinary`/`SendText` onto `p.writer` (`MaxBytes: protocol.DefaultWSQueueMaxBytes`, `WriteFn` uses `15s` write timeout, `OnError`/`OnAbort` calls force-close). Return `p.writer.BufferedBytes()` from `BufferedAmount()`. On overflow, close peer asynchronously and return an error. Check `ctx.Err()` before enqueueing. In `CloseAllClients`, preserve phase order (clients first, then agents) and run closes concurrently per phase via `sync.WaitGroup` with a `2s` deadline per peer falling back to `p.conn.CloseNow()` (added in Task 10).
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestWSPeerBufferedAmountAndOrdering|TestCloseAllClientsUnresponsivePeersBounded' ./internal/server`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/protocol/ws.go internal/server/ws.go internal/server/server_test.go && git commit -m "fix(server): add wsPeer AsyncWriter backpressure and concurrent shutdown"`

### Task 12: Decouple Blocking Writes in Agent `ProxyHandler` & Hub `HTTPForwardProxy`

**Files:**
- Modify: `internal/agent/proxy_handler.go:375-413,482-535,855-930`
- Modify: `internal/terminal/forward_proxy.go:473-570`
- Test: `internal/agent/proxy_test.go`, `internal/terminal/proxy_test.go`

**Interfaces:**
- Consumes: `protocol.NewAsyncWriter`, `protocol.DefaultStreamQueueMaxBytes`, `protocol.AsyncFrame`.

- [ ] **Step 1: Write failing tests**
  - `TestAgentProxyHandlerStalledStreamDoesNotBlockReadLoop` (`internal/agent/proxy_test.go`): open an HTTP proxy req whose `io.PipeReader` never reads and push >`4 MiB` of `MsgProxyHTTPReqBody`; assert `HandleBinaryFrame` returns immediately (<50ms), a second TCP stream on the same handler still works, and the stalled stream aborts cleanly on overflow.
  - `TestForwardProxyStalledClientDoesNotBlockOnData` (`internal/terminal/proxy_test.go`): trigger `OnData` with a client `net.Conn` whose read buffer is full; assert `OnData` returns immediately without blocking the reader goroutine. Also verify backpressure wait exits immediately when stream closes.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run TestAgentProxyHandlerStalledStreamDoesNotBlockReadLoop ./internal/agent && go test -race -count=1 -run TestForwardProxyStalledClientDoesNotBlockOnData ./internal/terminal`
  Expected: FAIL (deadlock/timeout).
- [ ] **Step 3: Attach `4 MiB` `AsyncWriter` per stream**
  In `internal/agent/proxy_handler.go`, attach `writer *protocol.AsyncWriter` to HTTP request body (`WriteFn` writes to `st.pw`, `OnAbort` closes `st.pw` with error) and TCP socket (`WriteFn` sets `30s` write deadline then writes `st.conn`). `HandleBinaryFrame` calls `Enqueue` and closes only that stream on overflow. In `internal/terminal/forward_proxy.go`, attach a `4 MiB` `AsyncWriter` to each accepted CONNECT `conn` (`WriteFn` sets `30s` deadline then writes `conn`), and make the upload backpressure loop at line `555` check a `closedCh` / `conn` deadline instead of spinning blindly.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run TestAgentProxyHandlerStalledStreamDoesNotBlockReadLoop ./internal/agent && go test -race -count=1 -run TestForwardProxyStalledClientDoesNotBlockOnData ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/proxy_handler.go internal/terminal/forward_proxy.go internal/agent/proxy_test.go internal/terminal/proxy_test.go && git commit -m "fix(proxy): move stream writes off WebSocket read loops with AsyncWriter"`

### Task 13: Add `agent-data-ws` Heartbeat & Idle Timeout

**Files:**
- Modify: `internal/terminal/proxy_bridge.go:29-30,364-423`
- Test: `internal/terminal/proxy_test.go`

- [ ] **Step 1: Write failing test in `internal/terminal/proxy_test.go`**
  Add `TestAgentDataChannelHeartbeatTimeout`: override interval/timeout fields on `ProxyBridge` (defaulting to `dataChannelHeartbeatInterval` `30s` and `dataChannelHeartbeatTimeout` `75s`) to `50ms`/`150ms`, connect an idle data channel, and assert a `ping` is sent and the channel closes and frees its slot from `hostDataChannels`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestAgentDataChannelHeartbeatTimeout ./internal/terminal`
  Expected: FAIL (no ping, channel never closes).
- [ ] **Step 3: Implement heartbeat goroutine in `HandleAgentDataConnection`**
  Add optional `dataHBInterval`, `dataHBTimeout` fields on `ProxyBridge` defaulting to the existing constants. Mirror `serveAgentWS`: track `lastActivity atomic.Int64` updated on every message from `ReadMessage`, send `ping` when idle `>= interval`, close socket when idle `> timeout` so `defer pb.handleAgentDataChannelDisconnected(ch)` cleans up the slot.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestAgentDataChannelHeartbeatTimeout ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/terminal/proxy_bridge.go internal/terminal/proxy_test.go && git commit -m "fix(terminal): enable heartbeat and idle timeout on agent-data-ws channels"`

### Task 14: Fix HTTP Proxy Timeouts, Mid-Stream Errors, Abort & Backpressure

**Files:**
- Modify: `internal/terminal/proxy_bridge.go:928-1038`
- Modify: `internal/agent/proxy_handler.go:482-535`
- Test: `internal/terminal/proxy_test.go`, `internal/agent/proxy_test.go`

- [ ] **Step 1: Write failing tests**
  - `internal/terminal/proxy_test.go`:
    - `TestHTTPProxyHeaderTimeoutReturns504`: agent never sends `proxy_http_headers`; assert `504` and `proxy_http_abort` sent.
    - `TestHTTPProxyMidStreamErrorAbortsResponse`: agent sends `proxy_http_headers` then `proxy_http_end` with `error`; assert handler panics with `http.ErrAbortHandler` instead of returning cleanly.
    - `TestHTTPProxyDownstreamWriteErrorSendsAbort`: mock `http.ResponseWriter.Write` returning error; assert `proxy_http_abort` is sent to agent.
  - `internal/agent/proxy_test.go`:
    - `TestAgentProxyIdleTimeoutAllowsLongStream`: with `timeoutMs: 200`, stream chunks every `80ms` for `400ms`; assert request succeeds.
    - `TestAgentProxyRejectsDuplicateReqID`: start a request with `reqID="dup"`, send a second `proxy_http_start` with `"dup"`; assert first request is not overwritten/leaked and second receives `proxy_http_end` error.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestHTTPProxy(HeaderTimeout|MidStreamError|DownstreamWriteError)' ./internal/terminal && go test -race -count=1 -run 'TestAgentProxy(IdleTimeout|RejectsDuplicateReqID)' ./internal/agent`
  Expected: FAIL.
- [ ] **Step 3: Implement Hub and Agent lifecycle fixes**
  In `internal/terminal/proxy_bridge.go`:
  - Add `headerTimer` (from `opts.TimeoutMs`, default `60s`) to the `headersCh` `select`; send `proxy_http_abort` and write `504` on expiry.
  - Wrap `proxy_http_abort` emission in `abortOnce sync.Once` and call it before returning on `w.Write` error.
  - Check `err` from `state.nextChunk()`; if `err != nil`, `panic(http.ErrAbortHandler)`.
  - In the upload goroutine (`929-960`), yield while `targetAgent.BufferedAmount() > proxyHighWaterMarkBytes`, exiting on `r.Context().Done()` or inactive request.
  In `internal/agent/proxy_handler.go`:
  - Replace `context.WithTimeout` with `context.WithCancel` + resettable `time.AfterFunc` idle timer (`resetIdle()` called on request body chunk, response headers, and response body chunk).
  - Under `p.mu`, reject `reqID` if `p.httpReqs[reqID]` already exists with `code: "EEXIST"`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestHTTPProxy(HeaderTimeout|MidStreamError|DownstreamWriteError)' ./internal/terminal && go test -race -count=1 -run 'TestAgentProxy(IdleTimeout|RejectsDuplicateReqID)' ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/terminal/proxy_bridge.go internal/agent/proxy_handler.go internal/terminal/proxy_test.go internal/agent/proxy_test.go && git commit -m "fix(proxy): enforce header timeout, idle timeout, abort propagation, and reqId uniqueness"`

### Task 15: Isolate `ReleaseService` Singleflight Context & Fix TTL Parsing

**Files:**
- Modify: `internal/server/download.go:151-160,535-565,680-735`
- Test: `internal/server/modules_test.go`

- [ ] **Step 1: Write failing tests in `internal/server/modules_test.go`**
  - `TestReleaseServiceSingleflightSurvivesCallerCancel`: caller A starts `ResolveLatestManifest(ctxA)` and `EnsureReleaseAsset(ctxA, ...)`, caller B joins concurrently, `ctxA` cancels; assert caller A gets `context.Canceled` while caller B completes successfully.
  - `TestReleaseServiceInvalidManifestTTLFallsBack`: set `GT_CLIENT_MANIFEST_TTL_MS` to `"abc"` and `"-5"`; assert TTL defaults to `300s` (cached on second call).
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestReleaseService(SingleflightSurvivesCallerCancel|InvalidManifestTTLFallsBack)' ./internal/server`
  Expected: FAIL.
- [ ] **Step 3: Detach singleflight upstream context and fix TTL fallback**
  In `NewReleaseService`, initialize `ttl = defaultManifestTTL` and only override when `ms, err := strconv.Atoi(raw); err == nil && ms >= 0`. In `ResolveLatestManifest` and `EnsureReleaseAsset`, run the shared upstream fetch/download using `context.WithTimeout(context.Background(), s.manifestTimeout)` / `upstreamTimeout`, while each caller waits with `select { case <-ctx.Done(): return ..., ctx.Err(); case <-flight.done: ... }`. Re-stat `filePath` after waiting on `SHA256SUMS.txt` in `EnsureReleaseAsset`.
- [ ] **Step 4: Run test to verify pass + Stage B gate**
  Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/... && bash scripts/build-go.sh --skip-frontend --all`
  Expected: PASS across all packages and 6 targets.
- [ ] **Step 5: Commit**
  `git add internal/server/download.go internal/server/modules_test.go && git commit -m "fix(server): isolate release singleflight context and default invalid TTL"`

---

## Stage C — Concurrency Races, Data Integrity & State Machines

### Task 16: Fix CLI `CONNECT` Race, Pre-Connect Write Ordering & Dead Tunnel Cancel

**Files:**
- Modify: `internal/client/proxy.go:201-220,316-345,396-413,507-527,680-733`
- Test: `internal/client/proxy_test.go`

- [ ] **Step 1: Write failing tests in `internal/client/proxy_test.go`**
  - `TestHTTPProxyConnectPipelinedDataNoRace`: respond `proxy_tcp_connected` immediately and send pipelined bytes right after `CONNECT ... \r\n\r\n`; assert zero races under `-race`, no nil panic, and pipelined bytes arrive intact.
  - `TestTunnelStreamWriteOrderingOnConnect`: queue pre-connect bytes, trigger `proxy_tcp_connected` concurrently with `stream.Write`; assert bytes arrive strictly in FIFO order.
  - `TestTunnelClientReadLoopExitCancelsContext`: drop WS server connection; assert `heartbeatLoop` exits immediately rather than waiting 15s.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestHTTPProxyConnectPipelinedDataNoRace|TestTunnelStreamWriteOrderingOnConnect|TestTunnelClientReadLoopExitCancelsContext' ./internal/client`
  Expected: FAIL.
- [ ] **Step 3: Refactor `handleHTTPProxyConn`, `TunnelStream`, and `readLoop`**
  In `handleHTTPProxyConn`, remove `stream` and `br` access from `onConnected`; have `onConnected` close `connectedCh`. After `stream := tunnel.OpenStream(...)` returns, wait on `connectedCh` vs `doneCh`, then on the **single main goroutine** write `HTTP/1.1 200 Connection Established\r\n\r\n`, drain `br.Buffered()` into `stream.Write`, and loop on `br.Read`. In `TunnelStream`, serialize `pendingWrites` flush + `isConnected = true` and direct `Write()` through `st.writeMu`. Call `t.cancel()` when `readLoop` exits.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestHTTPProxyConnectPipelinedDataNoRace|TestTunnelStreamWriteOrderingOnConnect|TestTunnelClientReadLoopExitCancelsContext' ./internal/client`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/client/proxy.go internal/client/proxy_test.go && git commit -m "fix(client): eliminate CONNECT race, preserve tunnel write order, cancel on disconnect"`

### Task 17: Preserve `Transfer-Encoding: chunked` in Plain HTTP Proxy

**Files:**
- Modify: `internal/client/proxy.go:785-815`
- Test: `internal/client/proxy_test.go`

- [ ] **Step 1: Write failing test in `internal/client/proxy_test.go`**
  Add `TestHTTPProxyPreservesChunkedRequestBody`: send a chunked `POST` request through the local HTTP proxy and verify the upstream mock sees `Transfer-Encoding: chunked` and decodes the exact full payload (and a fixed `Content-Length` `POST` forwards `Content-Length`).
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestHTTPProxyPreservesChunkedRequestBody ./internal/client`
  Expected: FAIL (missing `Transfer-Encoding` / `Content-Length`).
- [ ] **Step 3: Rebuild framing headers and re-chunk body**
  If `len(req.TransferEncoding) > 0`, write `Transfer-Encoding: chunked\r\n` and copy `req.Body` through `httputil.NewChunkedWriter` (calling `Close()`). Else if `req.ContentLength >= 0`, write `Content-Length: <n>\r\n` explicitly before copying `req.Body`.
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestHTTPProxyPreservesChunkedRequestBody ./internal/client`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/client/proxy.go internal/client/proxy_test.go && git commit -m "fix(client): preserve chunked transfer encoding in plain HTTP proxy"`

### Task 18: Fix `gt exec` Signal Handling, Terminal State Lock & Poll Cleanup

**Files:**
- Modify: `cmd/gt/main.go:295-310`
- Modify: `internal/client/exec.go:276-355,430-485,632-690`
- Test: `internal/client/exec_test.go`

- [ ] **Step 1: Write failing tests in `internal/client/exec_test.go`**
  - `TestExecFirstSIGINTForwardsAndAllowsTrapExitZero`: send one `SIGINT` to a mock WS server that ignores/traps it and then sends `exec_exit` with code `0`; assert `exec_kill(SIGINT)` was sent and `runExecWS` returns exit code `0`.
  - `TestExecSecondSIGINTExits130AndSIGTERMExits143`: send two `SIGINT`s -> returns `130`; send `SIGTERM` -> sends `exec_kill(SIGTERM)` and returns `143`.
  - `TestExecFallbackTimerRestoreTerminalNoRace`: exercise fallback timer firing concurrently with `restoreTerminal` under `-race`.
  - `TestPollExecChecksCtxOnLastRetry`: cancel `ctx` on the 30th consecutive request error and assert `SIGTERM` kill request is sent and exit code is `130`.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestExec(FirstSIGINT|SecondSIGINT|FallbackTimer)|TestPollExecChecksCtxOnLastRetry' ./internal/client`
  Expected: FAIL.
- [ ] **Step 3: Fix signal ownership, `termMu`, and poll error priority**
  In `cmd/gt/main.go`, pass `cmd.Context()` directly (without `signalContext`) to `runExecWS` (keep `signalContext` only for non-`runExecWS` commands or pass a separate cancelable context only to poll mode). In `runExecWS`, track `exitReason` (`130` for double-`SIGINT`, `143` for `SIGTERM`) under mutex and protect `rawState`/`stdinFD` with `termMu sync.Mutex` in both `startInputPipeline` and `restoreTerminal`. In `runPollExecWithStdin`, check `if ctx.Err() != nil` before returning the connection-lost error.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestExec(FirstSIGINT|SecondSIGINT|FallbackTimer)|TestPollExecChecksCtxOnLastRetry' ./internal/client`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add cmd/gt/main.go internal/client/exec.go internal/client/exec_test.go && git commit -m "fix(client): fix gt exec signal forwarding, SIGTERM exit 143, and terminal race"`

### Task 19: Agent TCP Async Dial State Machine

**Files:**
- Modify: `internal/agent/proxy_handler.go:393-406,832-925`
- Test: `internal/agent/proxy_test.go`

- [ ] **Step 1: Write failing tests in `internal/agent/proxy_test.go`**
  - `TestAgentTCPBuffersEarlyDataDuringDial`: send `MsgProxyTCPData` before the dial listener accepts/completes; assert bytes arrive on the accepted socket in order once connected.
  - `TestAgentTCPCancelDuringDial`: send `proxy_tcp_close` while `DialContext` is blocked; assert dial cancels promptly, no `proxy_tcp_connected` is sent, and `tcpSockets` is empty.
  - `TestAgentTCPConnectingCountsTowardMaxConcurrent`: fill `maxConcurrent` with blocked dials and assert the next `proxy_tcp_connect` is rejected with `EMFILE`.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestAgentTCP(BuffersEarlyData|CancelDuringDial|ConnectingCounts)' ./internal/agent`
  Expected: FAIL.
- [ ] **Step 3: Register `connecting` entry before dialing**
  In `handleTCPConnect`, check `len(p.httpReqs)+len(p.tcpSockets) >= p.maxConcurrent` and insert `st` (`connecting: true`, `cancelDial`, `pendingWrites` capped at `1 MiB`) into `p.tcpSockets[streamID]` under `p.mu` **before** launching `DialContext`. Queue incoming `MsgProxyTCPData` into `st.pendingWrites` while `connecting` (closing stream on overflow). Once dialed, under `st.mu`, if closed immediately close `conn`; else attach `AsyncWriter`, flush `pendingWrites`, clear `connecting`, and emit `proxy_tcp_connected`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestAgentTCP(BuffersEarlyData|CancelDuringDial|ConnectingCounts)' ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/proxy_handler.go internal/agent/proxy_test.go && git commit -m "fix(agent): register TCP proxy streams before dialing to buffer data and support cancel"`

### Task 20: Agent `reset` Context, `pendingOut` & `StreamBatcher` Ordering

**Files:**
- Modify: `internal/agent/runner.go:352-385,432-455,550-560,913-924`
- Modify: `internal/agent/batcher.go:163-253`
- Test: `internal/agent/runtime_test.go`, `internal/agent/daemon_test.go`

- [ ] **Step 1: Write failing tests**
  - `TestStreamBatcherOrderedAndCloseWaits` (`internal/agent/runtime_test.go`): verify immediate `Push` and timer tick never invoke `flushFn` concurrently, and `Close()` waits until an active `flushFn` returns before returning.
  - `TestRunnerResetUsesDaemonCtxAndPendingOutPrependsOnFail` (`internal/agent/daemon_test.go`): trigger `reset`, cancel `connCtx`, exit shell -> assert PTY respawns using `daemonCtx`. Fail sending chunk 1 of 3 in `flushPendingOutput` -> assert chunks 1..3 remain at front of `pendingOut` in order.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestStreamBatcherOrderedAndCloseWaits|TestRunnerResetUsesDaemonCtx' ./internal/agent`
  Expected: FAIL.
- [ ] **Step 3: Implement `flushMu`, `daemonCtx`, and prepend-on-failure**
  In `internal/agent/batcher.go`, add `flushMu sync.Mutex` guarding all `flushFn` calls; hold `flushMu` before unlocking `b.mu` (or use `flushWG sync.WaitGroup` + `flushMu`) so calls are strictly ordered and `Close()` returns only after in-flight `flushFn` exits. In `internal/agent/runner.go`, store `r.daemonCtx = ctx` in `RunDaemon` and pass it at line `919`. Add `r.flushMu` around `flushPendingOutput` and live sends; on error at index `i`, prepend `queue[i:]` back onto `r.pendingOut` under `r.mu`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestStreamBatcherOrderedAndCloseWaits|TestRunnerResetUsesDaemonCtx' ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/batcher.go internal/agent/runner.go internal/agent/runtime_test.go internal/agent/daemon_test.go && git commit -m "fix(agent): serialize StreamBatcher/pendingOut and bind reset PTY to daemon context"`

### Task 21: Agent `CronScheduler`, `StreamSessionManager`, Unix `ptmx` & Daemon Env

**Files:**
- Modify: `internal/agent/cron_scheduler.go:455-465,572-578,620-628`
- Modify: `internal/agent/session_manager.go:145-160,220-232`
- Modify: `internal/agent/pty_unix.go:109-158`
- Modify: `internal/agent/daemon.go:469-478`
- Test: `internal/agent/cron_test.go`, `internal/agent/runtime_test.go`, `internal/agent/pty_test.go`, `internal/agent/daemon_test.go`

- [ ] **Step 1: Write failing tests**
  - `cron_test.go`: `TestCronTimerReplaceAndAllowUniqueIDs` (stale timer callback does not delete replacement timer; two `"allow"` runs in the same millisecond get distinct `executionID`s; cache script writes via temp+rename).
  - `runtime_test.go`: `TestStreamSessionManagerRegistersBeforeTimerAndUnlocksClose` (tiny `TimeoutMs: 1` fires and kills session; `StartStream` replacement does not hold `m.mu` during `old.batcher.Close()`).
  - `pty_test.go` (`//go:build !windows`): `TestUnixPTYKillClosesPTMXWithChildHoldingSlave` (spawn `sh -c 'sleep 30 & exit 0'`, call `Kill("SIGKILL")`, assert `Read` returns promptly).
  - `daemon_test.go`: `TestUpsertEnvReplacesExistingKeys` (base env containing `GT_KEY=old` and `GT_REPLACE_PID=1` is replaced in-place with `GT_KEY=new` and `GT_REPLACE_PID=99` with no duplicates).
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestCronTimerReplaceAndAllowUniqueIDs|TestStreamSessionManagerRegistersBeforeTimer|TestUnixPTYKillClosesPTMXWithChildHoldingSlave|TestUpsertEnvReplacesExistingKeys' ./internal/agent`
  Expected: FAIL.
- [ ] **Step 3: Implement the four targeted fixes**
  - `cron_scheduler.go`: store `self = time.AfterFunc(...)` and delete `s.activeTimers[jobID]` only if `s.activeTimers[jobID] == self`; apply unique suffix/counter when `job.Concurrency == "allow"` collides (always append `atomic` seq or check existing); write Hub script cache via `os.CreateTemp` + `Chmod(0o755)` + `os.Rename`.
  - `session_manager.go`: insert `m.sessions[opts.TaskID] = sess` before creating `sess.timeoutTimer`; copy `old` out of `m.sessions` under `m.mu`, unlock, then call `old.batcher.Close()`.
  - `pty_unix.go`: replace manual `p.closed` check in `Wait()` with `p.closeOnce.Do(func() { _ = p.ptmx.Close() })` and invoke it in `Kill()` when `upper != "SIGINT"`.
  - `daemon.go`: add `upsertEnv(base []string, overrides map[string]string) []string` (case-insensitive key match on Windows) and use it for `GT_SERVER`, `GT_KEY`, and `GT_REPLACE_PID`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestCronTimerReplaceAndAllowUniqueIDs|TestStreamSessionManagerRegistersBeforeTimer|TestUnixPTYKillClosesPTMXWithChildHoldingSlave|TestUpsertEnvReplacesExistingKeys' ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/cron_scheduler.go internal/agent/session_manager.go internal/agent/pty_unix.go internal/agent/daemon.go internal/agent/cron_test.go internal/agent/runtime_test.go internal/agent/pty_test.go internal/agent/daemon_test.go && git commit -m "fix(agent): fix cron timer map, session lock, unix ptmx close, and daemon env override"`

### Task 22: Hub `ExecService` Fast-Task Callback Race & Wait Cancellation

**Files:**
- Modify: `internal/terminal/exec_service.go:150-275` (plus `HandleAgentTaskFinished`)
- Test: `internal/terminal/core_test.go`

- [ ] **Step 1: Write failing tests in `internal/terminal/core_test.go`**
  - `TestExecServiceFastFinishDeliversCallback`: mock agent calls `HandleAgentTaskFinished` synchronously before `SendCmdRPC` returns (both `waitMs=0` and `waitMs=50` timeout path); assert callback is always invoked once.
  - `TestExecServiceWaitHonorsContextCancel`: start `StartExecution` with `waitMs=10000`, cancel `ctx` after `30ms`; assert `StartExecution` returns within `200ms`.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestExecService(FastFinishDeliversCallback|WaitHonorsContextCancel)' ./internal/terminal`
  Expected: FAIL.
- [ ] **Step 3: Pre-register callback intent & listen on `ctx.Done()`**
  Before `SendCmdRPC` (when `opts.Callback != nil`), record a `pendingCallbackIntent` keyed by `taskID` (and re-keyed to `effectiveTaskID` if changed). On `cmd_task_finished` arrival, if an intent exists without a registered callback yet, register/buffer the completion so either `HandleAgentTaskFinished` delivers immediately (when `waitMs == 0`) or `StartExecution` delivers immediately upon registering/returning (and skips when completed within `waitMs`). Add `case <-ctx.Done():` in the `waitMs` `select`, cleaning up `taskWaiters` and returning cancellation error.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestExecService(FastFinishDeliversCallback|WaitHonorsContextCancel)' ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/terminal/exec_service.go internal/terminal/core_test.go && git commit -m "fix(terminal): fix fast-task webhook callback race and waitMs cancellation"`

### Task 23: Hub `handleConnect` Race & `SendControl` Error Rollback

**Files:**
- Modify: `internal/terminal/forward_proxy.go:450-535`
- Modify: `internal/terminal/proxy_bridge.go:1540-1565`
- Modify: `internal/terminal/exec_bridge.go:190-225`
- Test: `internal/terminal/proxy_test.go`, `internal/terminal/core_test.go`

- [ ] **Step 1: Write failing tests**
  - `TestForwardProxyHandleConnectEarlyCloseNoRace` (`proxy_test.go`): trigger `OnClose` synchronously inside `OpenLocalTCPStream` before it returns; assert zero `-race` reports and returned `handle.Close()` is invoked.
  - `TestProxyBridgeAndExecBridgeRollbackOnSendControlError` (`proxy_test.go` / `core_test.go`): inject a failing `SendControl` peer; assert `ProxyBridge` removes stream from all 4 maps and sends `proxy_tcp_close` to CLI, and `ExecBridge` removes `newTaskID` from `activeSessions` and sends an error frame instead of `exec_started`.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestForwardProxyHandleConnectEarlyCloseNoRace|TestProxyBridgeAndExecBridgeRollbackOnSendControlError' ./internal/terminal`
  Expected: FAIL.
- [ ] **Step 3: Guard `handle` with `handleMu` and check `SendControl` errors**
  In `forward_proxy.go`, add `handleMu sync.Mutex` + `cleaned bool`; in `cleanup`, read `handle` and set `cleaned = true` under `handleMu`; after `OpenLocalTCPStream` returns, set `handle = h` under `handleMu` and call `h.Close()` immediately if `cleaned`. In `proxy_bridge.go:1561` and `exec_bridge.go:208`, check the error return, roll back map entries under mutex, and notify `cliPeer`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestForwardProxyHandleConnectEarlyCloseNoRace|TestProxyBridgeAndExecBridgeRollbackOnSendControlError' ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/terminal/forward_proxy.go internal/terminal/proxy_bridge.go internal/terminal/exec_bridge.go internal/terminal/proxy_test.go internal/terminal/core_test.go && git commit -m "fix(terminal): fix handleConnect race and roll back state on SendControl errors"`

### Task 24: Terminal UTF-8 Boundary Buffering & `HostManager` Fixes

**Files:**
- Modify: `internal/terminal/session.go:175-215`
- Modify: `internal/terminal/host_manager.go:416-435,883-978`
- Test: `internal/terminal/core_test.go`

- [ ] **Step 1: Write failing tests in `internal/terminal/core_test.go`**
  - `TestSessionUTF8BoundaryBuffering`: feed a 4-byte emoji split across two chunks (`[:2]` then `[2:]`); assert every emitted WS text frame satisfies `utf8.ValidString` and concatenated output equals the original string.
  - `TestHostManagerReconnectClosedPeerAndCanceledRPC`: (a) mark existing peer closed (still `online` before `UnregisterAgent`) and reconnect with same `machineId` and new `hostId` -> succeeds; (b) pass an already-canceled `ctx` to `SendCmdRPC` and `SendFileRPC` -> returns canceled error with 0 frames sent to agent.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestSessionUTF8BoundaryBuffering|TestHostManagerReconnectClosedPeerAndCanceledRPC' ./internal/terminal`
  Expected: FAIL.
- [ ] **Step 3: Implement carry buffer and `HostManager` guards**
  In `session.go`, add `utf8Carry []byte` protected by `s.mu`: prepend carry bytes to incoming `batch`, hold back incomplete trailing UTF-8 sequence (using `utf8.RuneStart`/`utf8.FullRune`, max 3 bytes) for the next send, and flush remaining bytes on close/reset. In `host_manager.go:425`, require `existingPeer != nil && existingPeer.IsOpen()` before returning a `machineId` conflict. In `SendCmdRPC` and `SendFileRPC`, check `if err := ctx.Err(); err != nil` before sending.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestSessionUTF8BoundaryBuffering|TestHostManagerReconnectClosedPeerAndCanceledRPC' ./internal/terminal`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/terminal/session.go internal/terminal/host_manager.go internal/terminal/core_test.go && git commit -m "fix(terminal): buffer split UTF-8 frames and guard HostManager reconnect/cancel"`

### Task 25: `ConfigStore` Atomic Save & Non-Destructive Load

**Files:**
- Modify: `internal/config/store.go:76-151`
- Test: `internal/config/config_test.go`

- [ ] **Step 1: Write failing tests in `internal/config/config_test.go`**
  - `TestConfigStoreLoadPreservesCorruptFile`: write invalid JSON `"{corrupt"` to `config.json`, call `Load()`, assert it returns a non-nil error and `config.json` still contains `"{corrupt"`.
  - `TestConfigStoreSaveIsAtomicWith0600`: call `Save(...)` and verify file mode is `0600` (on Unix), no temp files remain in dir, and contents round-trip cleanly.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run 'TestConfigStore(LoadPreservesCorruptFile|SaveIsAtomicWith0600)' ./internal/config`
  Expected: FAIL (`Load` silently overwrites `config.json`).
- [ ] **Step 3: Fix `Load` and make `Save` atomic**
  In `Load`, treat `errors.Is(err, os.ErrNotExist)` as initial empty config; return any other read error or JSON unmarshal error without saving. In `Save`, write via `os.CreateTemp(s.dir, ".config.*.tmp")` -> `Chmod(0o600)` -> `Write` -> `Sync` -> `Close` -> `os.Rename` (cleaning up temp file on error).
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run 'TestConfigStore(LoadPreservesCorruptFile|SaveIsAtomicWith0600)' ./internal/config`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/config/store.go internal/config/config_test.go && git commit -m "fix(config): make Save atomic and stop overwriting corrupt config.json"`

### Task 26: `gt mcp` REST Adapter Status Checks, Body Limit & Timeout

**Files:**
- Modify: `internal/mcp/rest_adapter.go:22-100`
- Test: `internal/mcp/mcp_test.go`

- [ ] **Step 1: Write failing test in `internal/mcp/mcp_test.go`**
  Add `TestRestAdapterHTTPStatusAndSizeLimit`: assert HTTP `401`, `429`, and `500` responses return non-nil errors (even when JSON lacks `"success": false`), response body `> 16 MiB` returns an error, and default `client.Timeout == 90 * time.Second`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestRestAdapterHTTPStatusAndSizeLimit ./internal/mcp`
  Expected: FAIL.
- [ ] **Step 3: Enforce status codes, `16 MiB` cap, and `90s` timeout**
  Raise default `http.Client.Timeout` to `90 * time.Second`. Wrap `resp.Body` with `io.LimitReader(resp.Body, maxRestResponseBytes+1)` (`maxRestResponseBytes = 16 * 1024 * 1024`) and error if `len(raw) > maxRestResponseBytes`. On `resp.StatusCode < 200 || resp.StatusCode >= 300`, return an error containing the status code and JSON `error`/`message` (or truncated body snippet).
- [ ] **Step 4: Run test to verify pass**
  Run: `go test -race -count=1 -run TestRestAdapterHTTPStatusAndSizeLimit ./internal/mcp`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/mcp/rest_adapter.go internal/mcp/mcp_test.go && git commit -m "fix(mcp): surface non-2xx HTTP errors, cap response size, and raise timeout to 90s"`

### Task 27: `acceptsGzip` `q=0` Parsing & Gzip Download Error Trailer

**Files:**
- Modify: `internal/web/web.go:129-152`
- Modify: `internal/server/terminal_routes.go:477-490`
- Test: `internal/web/web_test.go`, `internal/server/modules_test.go`

- [ ] **Step 1: Write failing tests**
  - `TestAcceptsGzipQValues` (`internal/web/web_test.go`): verify `gzip;q=0`, `gzip;q=0.0000`, `gzip;q=0;level=1`, `gzip;foo=bar;q=0` return `false`; `gzip;q=0.5`, `gzip;level=1;q=1`, `br, gzip` return `true`.
  - `TestGzipDownloadErrorAbortsInsteadOfValidTrailer` (`internal/server/modules_test.go`): inject a reader that returns an error mid-stream; assert the handler panics with `http.ErrAbortHandler` instead of returning cleanly after `gz.Close()`.
- [ ] **Step 2: Run tests to verify failure**
  Run: `go test -race -count=1 -run TestAcceptsGzipQValues ./internal/web && go test -race -count=1 -run TestGzipDownloadErrorAbortsInsteadOfValidTrailer ./internal/server`
  Expected: FAIL.
- [ ] **Step 3: Fix `acceptsGzip` and `terminal_routes.go`**
  In `internal/web/web.go`, split each comma-separated encoding on `;`, trim each parameter, parse `q=<float>` with `strconv.ParseFloat`, and return `false` if `q == 0` (also handle `q=0` on `gzip` continuing to inspect remaining entries cleanly only if policy matches; return `false` on explicit `gzip;q=0`). In `internal/server/terminal_routes.go:485-488`, remove `defer gz.Close()`; call `gz.Close()` only after `io.Copy(gz, rc)` returns `nil`, and `panic(http.ErrAbortHandler)` if either `io.Copy` or `gz.Close` fails.
- [ ] **Step 4: Run tests to verify pass + Stage C gate**
  Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/... && bash scripts/build-go.sh --skip-frontend --all`
  Expected: All packages pass with `-race`, zero vet warnings, all 6 platform archives built.
- [ ] **Step 5: Commit**
  `git add internal/web/web.go internal/server/terminal_routes.go internal/web/web_test.go internal/server/modules_test.go && git commit -m "fix(web,server): parse gzip q=0 accurately and abort truncated gzip downloads"`

---

## Stage D — Windows Runtime Fixes & CI Regression Tests

### Task 28: Interactive Shell Branch & Shared `buildWindowsShellCmdLine`

**Files:**
- Modify: `internal/agent/pty.go:50-70`
- Modify: `internal/agent/pty_windows.go:32-52`
- Modify: `internal/agent/proc_windows.go:78-88`
- Test: `internal/agent/pty_test.go`

**Interfaces:**
- Produces: `buildWindowsShellCmdLine(shell, command string) string` in package `agent` (compiled cross-platform so Linux tests verify quoting logic too; called by `pty_windows.go` and `proc_windows.go`).

- [ ] **Step 1: Write failing tests in `internal/agent/pty_test.go`**
  - `TestBuildWindowsShellCmdLine`: verify:
    - empty command with `cmd.exe` -> `cmd.exe`;
    - shell path with spaces `C:\Program Files\Git\cmd.exe` and empty command -> `"C:\Program Files\Git\cmd.exe"`;
    - `cmd.exe` with `echo "a b" & echo "c"` -> `cmd.exe /s /c "echo "a b" & echo "c""` (no `\"` escaping);
    - `C:\Program Files\PowerShell\7\pwsh.exe` with empty command -> `"C:\Program Files\PowerShell\7\pwsh.exe"`;
    - `buildShellCmdAndArgs` with `powershell.exe` and `Write-Host "hi"` returns `("powershell.exe", []string{"-Command", `Write-Host "hi"`})`, and with empty command returns `("powershell.exe", nil)`.
  - Windows-only (`//go:build windows`) test `TestWindowsConPTYQuotesAndInteractive`: spawn `cmd.exe` with `echo "hello world"` and verify output contains `hello world`, and spawn interactive empty command and verify it stays alive until killed.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestBuildWindowsShellCmdLine ./internal/agent`
  Expected: FAIL (`buildWindowsShellCmdLine` undefined).
- [ ] **Step 3: Implement `buildWindowsShellCmdLine` and wire into `pty.go`, `pty_windows.go`, `proc_windows.go`**
  Put `isInteractiveWindowsShell(trimmed, effectiveShell string) bool` and `buildWindowsShellCmdLine(shell, command string) string` in `internal/agent/pty.go` (quoting `shell` if it contains whitespace and isn't already quoted). Return `(effectiveShell, nil)` from `buildShellCmdAndArgs` for interactive launches on Windows. In `pty_windows.go`, for non-PowerShell (`cmd.exe`) set `cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: buildWindowsShellCmdLine(prog, opts.Command)}` (supported by `go-pty@v0.2.3/cmd_windows.go:58-61`), and reuse `buildWindowsShellCmdLine` inside `proc_windows.go:newShellCmd`.
- [ ] **Step 4: Run tests to verify pass**
  Run: `go test -race -count=1 -run TestBuildWindowsShellCmdLine ./internal/agent`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/pty.go internal/agent/pty_windows.go internal/agent/proc_windows.go internal/agent/pty_test.go && git commit -m "fix(agent/windows): support interactive shells and native cmd.exe CmdLine quoting"`

### Task 29: Windows `KillProcessTree` Signal Separation & `HideWindow`

**Files:**
- Modify: `internal/agent/proc_windows.go:53-60`
- Modify: `internal/agent/pipe.go:100-112`
- Test: `internal/agent/pty_windows_test.go` (new, `//go:build windows`)

- [ ] **Step 1: Write failing test in `internal/agent/pty_windows_test.go`**
  Add `TestWindowsKillProcessTreeSeparatesSIGINT` verifying:
  - `buildTaskkillCmd(pid)` returns `*exec.Cmd` with `SysProcAttr != nil && SysProcAttr.HideWindow == true`;
  - `KillProcessTree(pid, "SIGINT")` invokes the console ctrl event helper (`CTRL_BREAK_EVENT`) rather than `taskkill /T /F` directly;
  - `KillProcessTree(pid, "SIGKILL")` and `KillProcessTree(pid, "SIGTERM")` invoke `buildTaskkillCmd(pid)`.
- [ ] **Step 2: Run test / check compile**
  Run: `GOOS=windows go test -c ./internal/agent -o /tmp/agent_win.test`
  Expected: FAIL (`buildTaskkillCmd` undefined).
- [ ] **Step 3: Implement `buildTaskkillCmd` and `SIGINT` console ctrl event in `proc_windows.go`**
  Load `GenerateConsoleCtrlEvent` from `kernel32.dll` (`syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")`) and send `CTRL_BREAK_EVENT (1)` to `uint32(pid)` when `strings.EqualFold(sig, "SIGINT")`. Use `buildTaskkillCmd(pid)` with `SysProcAttr: &syscall.SysProcAttr{HideWindow: true}` for `SIGTERM`/`SIGKILL`. In `pipe.go:104-106`, track `interrupted` so the first `0x03` sends `SIGINT` and a second `0x03` escalates to `SIGTERM` (force-kill fallback when `GenerateConsoleCtrlEvent` cannot reach a detached process).
- [ ] **Step 4: Cross-compile Windows test binary**
  Run: `GOOS=windows go test -c ./internal/agent -o /tmp/agent_win.test && rm -f /tmp/agent_win.test`
  Expected: PASS (runtime verified on `windows-latest` CI).
- [ ] **Step 5: Commit**
  `git add internal/agent/proc_windows.go internal/agent/pipe.go internal/agent/pty_windows_test.go && git commit -m "fix(agent/windows): hide taskkill window and send CTRL_BREAK_EVENT on SIGINT"`

### Task 30: Fix Windows `IsPIDAlive` Exit Code `259` False Positive

**Files:**
- Modify: `internal/agent/proc_windows.go:13-19,61-76`
- Test: `internal/agent/pty_windows_test.go`

- [ ] **Step 1: Write failing test in `internal/agent/pty_windows_test.go`**
  Add `TestWindowsIsPIDAliveExitCode259`: spawn `cmd.exe /c exit 259`, wait for exit, capture `pid`, and assert `IsPIDAlive(pid) == false`. Also verify a live sleeping child returns `true`.
- [ ] **Step 2: Cross-compile check**
  Run: `GOOS=windows go test -c ./internal/agent -o /tmp/agent_win.test && rm -f /tmp/agent_win.test`
  Expected: Compiles; fails at runtime on Windows before fix.
- [ ] **Step 3: Use `WaitForSingleObject(h, 0)` in `IsPIDAlive`**
  Open with `synchronizeAccess | processQueryLimited` (`0x00101000`); keep returning `true` on `syscall.ERROR_ACCESS_DENIED`. Call `event, err := syscall.WaitForSingleObject(h, 0)`: return `event == syscall.WAIT_TIMEOUT` when `err == nil`. Only fall back to `GetExitCodeProcess` if opening with `SYNCHRONIZE` fails with an unexpected error.
- [ ] **Step 4: Cross-compile check**
  Run: `GOOS=windows go test -c ./internal/agent -o /tmp/agent_win.test && rm -f /tmp/agent_win.test`
  Expected: PASS.
- [ ] **Step 5: Commit**
  `git add internal/agent/proc_windows.go internal/agent/pty_windows_test.go && git commit -m "fix(agent/windows): use WaitForSingleObject in IsPIDAlive to handle exit code 259"`

### Task 31: Case-Insensitive Environment Deduplication on Windows

**Files:**
- Modify: `internal/agent/task_manager.go:661-699`
- Test: `internal/agent/runtime_test.go`

**Interfaces:**
- Produces: `buildTaskEnvForOS(base []string, overrides map[string]string, caseInsensitive bool) []string` (`buildTaskEnv` delegates with `os.Environ()` and `runtime.GOOS == "windows"`).

- [ ] **Step 1: Write failing test in `internal/agent/runtime_test.go`**
  Add `TestBuildTaskEnvCaseInsensitiveDedupe`: pass `base = []string{"Path=C:\\old", "TERM=dumb"}` and `overrides = map[string]string{"PATH": "C:\\new"}` with `caseInsensitive = true`. Assert exactly one entry matches `strings.ToUpper(k) == "PATH"` with value `"C:\\new"`, and `TERM=dumb` is preserved. Also assert `caseInsensitive = false` keeps both `"Path"` and `"PATH"`.
- [ ] **Step 2: Run test to verify failure**
  Run: `go test -race -count=1 -run TestBuildTaskEnvCaseInsensitiveDedupe ./internal/agent`
  Expected: FAIL (`buildTaskEnvForOS` undefined).
- [ ] **Step 3: Implement `buildTaskEnvForOS` with canonical key index**
  Track `index map[string]string` mapping normalized key (`strings.ToUpper(k)` when `caseInsensitive`, else `k`) to the latest actual key name in `merged`, deleting/replacing prior entries on match (and similarly stripping `TMUX`/`TMUX_PANE`/`STY`/`WINDOW`/`TERM_SESSION_ID` case-insensitively on Windows). Emit entries sorted deterministically by key.
- [ ] **Step 4: Run test + final Stage D gate**
  Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/... && bash scripts/build-go.sh --skip-frontend --all`
  Expected: PASS across all packages and 6 targets; push PR to verify `windows-latest` CI runs Tasks 28–30.
- [ ] **Step 5: Commit**
  `git add internal/agent/task_manager.go internal/agent/runtime_test.go && git commit -m "fix(agent): deduplicate environment keys case-insensitively on Windows"`

---

## Self-Review Checklist

- **Spec coverage:** Every item from Spec Sections 2–5 maps to a task (A.1–A.8 → Tasks 1–8; B.1–B.7 → Tasks 9–15; C.1–C.3 → Tasks 16–27; D.1–D.4 → Tasks 28–31).
- **Step completeness:** Every task has failing test, verify failure, exact signatures/locations, verify pass, and commit step.
- **Type consistency:** `FileRPCOptions.TrustCallerPolicy`, `validateTaskID`, `ValidateSecurityConfig(...) error`, `HTTPProxyOpts.HubSecretKey`, `ParseTrustProxyConfig`, `ExtractClientIPWithHops`, `protocol.AsyncWriter`, `protocol.Conn.Caps()/SetCaps()`, `buildWindowsShellCmdLine`, `buildTaskkillCmd`, `buildTaskEnvForOS` match across producer and consumer tasks.
- **Review Focus:** All 5 edge cases are pinned in Tasks 2, 5, 9, 18, and 28.
