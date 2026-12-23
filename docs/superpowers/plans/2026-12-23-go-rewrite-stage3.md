# gt-hub Go Single-Binary Rewrite — Stage 3 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Implement Stage 3 (`internal/terminal`, `internal/server`, gzip/ETag/embed upgrade in `internal/web`, and `gt hub` / `gt server` wiring in `cmd/gt/main.go`) on `feat/go-rewrite`, achieving a complete self-hosted single-binary Go Hub that interoperates with both Go and Node.js Agents/CLIs and embeds the built React 18 SPA.

**Architecture:** Mirrors `src/server/` and `src/terminal/` with a clean one-way DAG: `cmd/gt` → `internal/server` → `internal/terminal` → `internal/{agent,client,config,mcp,protocol,security,version,web}`. `internal/server` layers `HttpForwardProxy` outside `net/http.ServeMux` (Go 1.22+ patterns) plus a single WebSocket upgrade dispatcher handling all 5 WS endpoints (and `/api/admin/terminal/*` aliases). `internal/terminal` reuses `agent.HistoryBuffer`, `agent.StreamBatcher`, `agent.ListeningPortInfo`, and `agent.TargetProbeResult` directly rather than duplicating them.

**Tech Stack:** Go `1.26.0`, `github.com/coder/websocket`, `github.com/robfig/cron/v3`, `github.com/spf13/cobra`, Go stdlib (`net/http`, `net`, `compress/gzip`, `embed`, `io/fs`, `crypto/hmac`, `crypto/sha256`, `crypto/rand`, `mime/multipart`, `sync`, `time/tzdata`).

**Spec:** `docs/superpowers/specs/2026-12-23-go-single-binary-rewrite-design.md`

## Global Constraints

- Stay on branch `feat/go-rewrite`; do not modify `src/`, `frontend/`, or `tests/` (Stage 4 handles CI, installer defaults, release config, and TS retirement).
- Zero CGO (`CGO_ENABLED=0`); all 6 targets must cross-compile cleanly: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`.
- `internal/web/dist/` remains gitignored; `embed.go` uses a `//go:build embed_web` tag (plus a default `!embed_web` fallback returning `nil`, or embeds a checked-in `.gitkeep` placeholder dir — choose the `embed_web` build tag so fresh git clones always compile without pre-building frontend, and Stage 4's `build-go.sh` / `.goreleaser.yaml` builds with `-tags embed_web`).
- Preserve exact HTTP route paths, `/api/admin/*` compatibility aliases, HTTP status codes, JSON shapes, cookie attributes, security headers, and WS close codes (`4009` conflict, `1008` offline/missing hostId, `1001` shutdown).
- Never log unredacted `key`, `x-admin-key`, `admin_key`, or `ticket` query params during WS upgrade.
- Every task passes `go test -race ./...` and `go vet ./...`; final Stage 3 gate also passes 6-target `CGO_ENABLED=0` builds (including verifying `-tags embed_web` compiles when `internal/web/dist` exists) and `npm test`.

## Review Focus

- WebSocket auth & redaction: `x-admin-key`, `Authorization: Bearer`, query `admin_key`/`x-admin-key`/`key`, and single-use/reusable `ticket` all authenticate upgrades; failed attempts increment `AuthRateLimiter` and return `401` (`429` with `Retry-After` when limited); logs mask secrets as `***`.
- Host registration conflict & machineId uniqueness: registering a second online agent with a conflicting `machineId`/`hostId` or duplicate active name rejects with `rejected` control frame (`code: 4009`) and closes the socket with `4009`; disconnecting a stale WS that was already replaced by a newer WS must NOT mark the host offline or tear down the newer socket's exec/proxy bridges.
- Forward proxy LAN & SSRF safety: `isLanClientAddress` parses strict IPv4/IPv6 (including `::ffff:` mapped IPv4, `127/8`, `10/8`, `172.16/12`, `192.168/16`, `169.254/16`, `100.64/10`, `::1`, `fc00::/7`, `fe80::/10`); `gtReleaseService` only fetches `https://` URLs on `github.com`, `api.github.com`, or `*.githubusercontent.com` without userinfo, validates tag/asset regexes, enforces `100 MiB` cap, verifies SHA-256 against `SHA256SUMS.txt`, and supports `win32-arm64`.
- Proxy route raw body preservation: `/api/proxy/...` and `/api/admin/proxy/...` stream request/response bodies without JSON pre-parsing; `gt_proxy_session` cookie is stripped before forwarding upstream; `_gt_host`, `_gt_proto`, `key`, `x-admin-key`, and `ticket` query params are stripped from forwarded target URLs.
- Static gzip + SPA fallback: compressible files >= 1 KiB honor `Accept-Encoding: gzip` with weak `ETag` + `If-None-Match` (`304`) and `Vary: Accept-Encoding` (cached <= 4 MiB, streamed > 4 MiB, max 64 entries); Range requests bypass compression; `/api`, `/health`, `/install.sh`, `/install.ps1`, `/gt`, `/gt/*` are never rewritten to `index.html`.

---

## File Structure

- `internal/web/web.go`, `internal/web/embed_on.go` (`//go:build embed_web`), `internal/web/embed_off.go` (`//go:build !embed_web`), `internal/web/web_test.go`: Static handler with LRU gzip cache (64 entries, 1 KiB–4 MiB, streaming > 4 MiB), weak ETag/304, cache-control rules, SPA fallback, and `DefaultFS()` (`embed.FS` when built with `-tags embed_web`).
- `internal/terminal/log_service.go`: Ring buffer (100 entries) + subscriber fanout.
- `internal/terminal/rpc_dispatcher.go`: Correlation-ID async RPC registry with timeouts & disconnect cancellation.
- `internal/terminal/host_manager.go` & `internal/terminal/session.go`: `ManagedHost`, `HostManager` (register/conflict `4009`/unregister/prune/resolve/pane sessions/RPC routing), `TerminalSession` (attach/detach/write/resize/reset/history replay/batch broadcast).
- `internal/terminal/exec_bridge.go`, `internal/terminal/exec_service.go`, `internal/terminal/exec_callback.go`: `/api/terminal/exec-ws` relay, HTTP exec orchestration (start/waitMs/poll/kill/list/script injection), and completion callback validation/delivery.
- `internal/terminal/file_service.go`: Remote file RPC wrapper (`list`/`read`/`write`/`mkdir`/`rename`/`delete`), range download, chunked upload, multipart streaming upload.
- `internal/terminal/cron_service.go`: `~/.gt/cron/<nodeId>.json` persistence (canonical nodeId validation, max 100 executions), Hub→Agent `cron_sync`/`cron_trigger`/`cron_list`/`cron_history` bridge, and `cron_report` recording.
- `internal/terminal/mcp_adapter.go`: `DirectMCPAdapter` implementing `mcp.BackendAdapter` directly over `HostManager`, `ExecService`, `FileService`, and `CronService`.
- `internal/terminal/proxy_bridge.go` & `internal/terminal/forward_proxy.go`: `ProxyBridge` (`agent-data-ws` pool max 16, HTTP/TCP mux, egress IP Cloudflare/ipify 60s cache, speedtest ping/download/upload/probe) and `HTTPForwardProxy` (`isLanClientAddress`, HTTP forward & `CONNECT` tunnel, `CloseAll`).
- `internal/terminal/*_test.go`: Unit and integration tests covering `HostManager`, `ExecBridge`, `ProxyBridge`, `HTTPForwardProxy`, `CronService`, `FileService`, and `DirectMCPAdapter`.
- `internal/server/rate_limiter.go` & `internal/server/ticket_manager.go`: `AuthRateLimiter`, `ParseTrustProxy`, `ExtractClientIP`, `TicketManager`.
- `internal/server/auth.go`: `AdminAuthMiddleware`, `ProxyAuthMiddleware`, `AuthHandler` (`status`, `login`, `ticket`), `ResolveAllowedParentOrigins`.
- `internal/server/scripts.go`: `ScriptService` (`~/.gt/scripts/`, metadata header parsing, 1 MiB limit, traversal guard) and `/api/scripts` HTTP handlers.
- `internal/server/download.go`: `ReleaseService` (safe HTTPS allowlist, redirects <= 5, tag/asset validation incl. `win32-arm64`, SHA-256 verification, single-flight downloads, offline fallback), `DownloadHandler` (`/install.sh`, `/install.ps1`, `/gt/latest`, `/gt/releases/{version}/{asset}`, `/gt`, URL injection sanitization).
- `internal/server/terminal_routes.go` & `internal/server/proxy_routes.go`: All `/api/terminal/*` and `/api/proxy/*` HTTP endpoints (plus `/api/admin/*` compatibility mounts).
- `internal/server/ws.go`: `RedactWSURLSecrets` and unified WS upgrade dispatcher for `ws`, `agent-ws`, `agent-data-ws`, `exec-ws`, `proxy-ws` (and `/api/admin/terminal/*`), heartbeats (30s/75s), `TCP_NODELAY`, and `CloseAllClients(1001, ...)`.
- `internal/server/server.go`: `Server` struct assembling `HTTPForwardProxy`, security headers, routes, `/health`, `internal/web`, startup security validation, and 5s graceful shutdown.
- `internal/server/server_test.go`: Full HTTP/WS/auth/scripts/download/security-header/graceful-shutdown tests.
- `cmd/gt/main.go` & `cmd/gt/main_test.go`: Wire `gt hub` (alias `gt server`) flags and signal shutdown, plus end-to-end Go Hub ↔ Go Agent ↔ Go CLI self-hosted test.

---

### Task 1: Upgrade `internal/web` with Gzip LRU Cache, ETag/304 & `embed_web` Build Tag

**Files:**
- Modify: `internal/web/web.go`
- Create: `internal/web/embed_on.go`
- Create: `internal/web/embed_off.go`
- Modify: `internal/web/web_test.go`

**Interfaces:**
- Produces:
  - `func DefaultFS() fs.FS` (`embed.FS` subbed to `"dist"` under `//go:build embed_web`, `nil` under `//go:build !embed_web`)
  - `func NewHandler(fsys fs.FS, enabled bool) http.Handler`
  - `func DefaultHandler(enabled bool) http.Handler` (uses `DefaultFS()`, falling back to disk `dist/frontend` if `DefaultFS() == nil`)

- [ ] **Step 1: Extend failing tests in `internal/web/web_test.go`**

Add tests asserting:
- Compressible asset >= 1 KiB with `Accept-Encoding: gzip` returns `Content-Encoding: gzip`, `Vary: Accept-Encoding`, weak `ETag` (`W/"..."`), decodes identically to original, and repeating with `If-None-Match: <etag>` returns `304 Not Modified`.
- Range request (`Range: bytes=0-10`) bypasses gzip compression and returns `206` or uncompressed content.
- Files under 1 KiB bypass gzip compression.
- `HEAD` with `Accept-Encoding: gzip` returns `Content-Encoding: gzip` and empty body.
- `/assets/*` keeps `Cache-Control: public, max-age=31536000, immutable`; `index.html` and favicons keep `no-cache`.
- Reserved paths (`/api/foo`, `/health`, `/install.sh`, `/install.ps1`, `/gt`, `/gt/latest`) are never rewritten to `index.html`.
- `DefaultHandler(false)` returns `404` without reading files.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/web -v`
Expected: FAIL.

- [ ] **Step 3: Implement `web.go`, `embed_on.go`, and `embed_off.go`**

Mirror `src/server/modules/static/staticMiddleware.ts`:
- Compressible exts: `.js`, `.mjs`, `.css`, `.html`, `.htm`, `.svg`, `.json`, `.txt`, `.map`, `.xml`.
- LRU cache: max 64 entries, min 1024 bytes, max cached 4 MiB (stream via `gzip.NewWriter` above 4 MiB), only cache when compressed bytes < raw bytes.
- `embed_on.go` (`//go:build embed_web`): `//go:embed all:dist` and `fs.Sub(embeddedDist, "dist")`.
- `embed_off.go` (`//go:build !embed_web`): returns `nil`.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -race ./internal/web -v && go vet ./internal/web`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web/
git commit -m "feat(go): add gzip LRU caching, ETag/304, and embed_web tag to internal/web"
```

---

### Task 2: `internal/terminal` Core (Logs, RPC, HostManager, Session, Exec, File, Cron, MCP Adapter)

**Files:**
- Create: `internal/terminal/log_service.go`
- Create: `internal/terminal/rpc_dispatcher.go`
- Create: `internal/terminal/host_manager.go`
- Create: `internal/terminal/session.go`
- Create: `internal/terminal/exec_bridge.go`
- Create: `internal/terminal/exec_service.go`
- Create: `internal/terminal/exec_callback.go`
- Create: `internal/terminal/file_service.go`
- Create: `internal/terminal/cron_service.go`
- Create: `internal/terminal/mcp_adapter.go`
- Create: `internal/terminal/core_test.go`

**Interfaces:**
- Consumes: `internal/protocol`, `internal/agent` (`HistoryBuffer`, `StreamBatcher`, `ListeningPortInfo`, `TargetProbeResult`), `internal/mcp` (`BackendAdapter`), `internal/config`.
- Produces:
  - `type LogEntry struct { ID int64; Timestamp, Level, Message string }`, `type LogService struct` (`AddLog`, `History`, `Subscribe`)
  - `type RPCDispatcher struct` (`Create`, `Resolve`, `CancelForHost`, `PendingCount`)
  - `type ManagedHost struct` (JSON matching `src/terminal/services/terminalHostManager.ts:12-24`)
  - `type HostManager struct` (`RegisterAgent`, `TouchAgent`, `UnregisterAgent`, `IsCurrentAgentWS`, `GetHosts`, `GetHost`, `ResolveCanonicalHostID`, `PruneOfflineHosts`, `GetSession`, `DestroyPaneSession`, `HandleAgentData`, `HandleAgentPaneData`, `HandleAgentPaneExit`, `HandleAgentHistorySync`, `HandleAgentPaneHistorySync`, `HandleAgentRPCResponse`, `HandleAgentCmdRPCResponse`, `SendFileRPC`, `SendCmdRPC`, `SendControlToAgent`)
  - `type ExecBridge struct` (`HandleCLIConnection`, `HandleAgentStreamMessage`, `HandleAgentDisconnected`)
  - `type ExecService struct` (`StartExecution`, `GetExecutionStatus`, `KillExecution`, `ListExecutions`, `HandleAgentTaskFinished`)
  - `func ValidateCallbackConfig(raw map[string]any) (CallbackConfig, error)`
  - `type FileService struct` (`ListFiles`, `ReadFileContent`, `SaveFileContent`, `CreateDirectory`, `RenameFile`, `DeleteItem`, `StatFile`, `DownloadChunk`, `UploadChunk`)
  - `type CronService struct` (`NewCronService(storageDir, timezone string, hm *HostManager) *CronService`, `SyncOnConnect`, `GetJobs`, `AddJob`, `UpdateJob`, `DeleteJob`, `TriggerJob`, `GetJobLogs`, `RecordExecution`)
  - `type DirectMCPAdapter struct` implementing `mcp.BackendAdapter`

- [ ] **Step 1: Write failing tests in `internal/terminal/core_test.go`**

Test:
- `LogService`: caps at 100 entries, notifies subscribers, invalid level coerced to `"info"`.
- `RPCDispatcher`: resolves matching `reqId`, times out pending request cleanly, cancels pending requests for a disconnected host.
- `HostManager`:
  - Registers agent, resolves canonical ID by ID / name / prefix, rejects duplicate online `machineId` or conflicting active host with error (for `4009`).
  - `UnregisterAgent(hostId, oldWS)` is a no-op if a newer WS replaced `oldWS` (no false offline event).
  - `PruneOfflineHosts` removes only offline hosts and returns pruned IDs.
  - `TerminalSession`: replays `HistoryBuffer` on attach, broadcasts output to multiple attached browser sockets, sends `resize`/`reset` control frames to agent, handles split pane IDs (`pane-*`).
- `ExecBridge`: routes `exec_start` → `cmd_exec` (`start_stream`), replies `exec_started`, relays binary stdin/output, `exec_stdin_eof` → `cmd_stream_eof`, `exec_kill` → `cmd_stream_kill`, `cmd_stream_exit` → `exec_exit`.
- `CronService`: rejects path traversal nodeIds (`"../x"`, `"a/b"`, `"."`, `".."`), persists `~/.gt/cron/<nodeId>.json` (`0600`), records up to 100 executions, syncs on connect.
- `DirectMCPAdapter`: implements `mcp.BackendAdapter` and lists nodes from `HostManager`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/terminal -run 'Test(Log|RPC|Host|Session|ExecBridge|CronService|MCPAdapter)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement the 10 core service files**

Reuse `agent.NewHistoryBuffer` and `agent.NewStreamBatcher`. Use `sync.RWMutex` cleanly (never hold locks while invoking WebSocket writes or RPC callbacks to avoid deadlocks). Match exact JSON field names and error messages from `src/terminal/services/`.

- [ ] **Step 4: Run test with race detector**

Run: `go test -race ./internal/terminal -run 'Test(Log|RPC|Host|Session|ExecBridge|CronService|MCPAdapter)' -v && go vet ./internal/terminal`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/terminal/log_service.go internal/terminal/rpc_dispatcher.go internal/terminal/host_manager.go internal/terminal/session.go internal/terminal/exec_bridge.go internal/terminal/exec_service.go internal/terminal/exec_callback.go internal/terminal/file_service.go internal/terminal/cron_service.go internal/terminal/mcp_adapter.go internal/terminal/core_test.go
git commit -m "feat(go): add terminal HostManager, ExecBridge, File, Cron, and MCP core services"
```

---

### Task 3: `ProxyBridge` & `HTTPForwardProxy`

**Files:**
- Create: `internal/terminal/proxy_bridge.go`
- Create: `internal/terminal/forward_proxy.go`
- Create: `internal/terminal/proxy_test.go`

**Interfaces:**
- Consumes: `internal/terminal.HostManager`, `internal/protocol`, `internal/security`, `internal/agent` (`ListeningPortInfo`, `TargetProbeResult`).
- Produces:
  - `type EgressIPInfo struct { IP, Loc, Colo, Source string; CheckedAt int64 }`
  - `func ParseCloudflareTrace(text string) (ip, loc, colo string)`
  - `func ParseIpifyJSON(text string) string`
  - `func StripProxySessionCookie(cookieHeader string) string`
  - `type ProxyBridge struct` with `NewProxyBridge(hm *HostManager) *ProxyBridge`, `RegisterAgentSession(hostID, sessionID string)`, `HandleAgentDataConnection(ctx context.Context, conn *protocol.Conn, r *http.Request)`, `HandleCLIConnection(ctx context.Context, conn *protocol.Conn, r *http.Request)`, `HandleAgentControlMessage(hostID string, msg map[string]any) bool`, `HandleAgentBinaryFrame(hostID string, pkt protocol.BinaryPacket) bool`, `HandleAgentDisconnected(hostID string)`, `HandleHTTPProxyRequest(w http.ResponseWriter, r *http.Request, opts HTTPProxyOpts)`, `ListListeningPorts(ctx context.Context, hostID string, timeout time.Duration) ([]agent.ListeningPortInfo, int, error)`, `GetEgressIP(ctx context.Context, hostID string, refresh bool) (*EgressIPInfo, int, error)`, `PingAgent(ctx context.Context, hostID string, timeout time.Duration) (int64, int64, int, error)`, `ProbeTargets(ctx context.Context, hostID string, targets []string, timeout time.Duration) ([]agent.TargetProbeResult, int, error)`
  - `func IsLanClientAddress(remoteAddr string) bool`
  - `type HTTPForwardProxy struct` with `NewHTTPForwardProxy(enabled, lanNoAuth bool, secretKey string, hm *HostManager, pb *ProxyBridge) *HTTPForwardProxy`, `WrapHandler(inner http.Handler) http.Handler`, `CloseAll()`

- [ ] **Step 1: Write failing tests in `internal/terminal/proxy_test.go`**

Test:
- `IsLanClientAddress`: accepts `127.0.0.1`, `::ffff:192.168.1.5`, `10.0.0.1`, `172.16.5.4`, `100.64.0.1`, `169.254.1.2`, `::1`, `fc00::1`, `fe80::1%en0`; rejects `8.8.8.8`, `1.1.1.1`, `172.32.0.1`, `100.128.0.1`, `2001:db8::1`.
- `ParseCloudflareTrace` / `ParseIpifyJSON` / `StripProxySessionCookie` (removes `gt_proxy_session=...`, preserves other cookies).
- `ProxyBridge`:
  - Multiplexes `proxy_http_start` / `PROXY_HTTP_REQ_BODY` / `proxy_http_req_end` → `proxy_http_headers` / `PROXY_HTTP_RES_BODY` / `proxy_http_end`, stripping `gt_proxy_session` and hop-by-hop headers.
  - Multiplexes `proxy_tcp_connect` / `proxy_tcp_connected` / `PROXY_TCP_DATA` / `proxy_tcp_close` between `proxy-ws` CLI and agent (preferring registered `agent-data-ws` channels when present, capped at 16 channels/host).
  - Handles `proxy_net_ping_res`, `proxy_list_ports_res`, `proxy_net_probe_res`, and caches `GetEgressIP` for 60s.
- `HTTPForwardProxy`: routes normal relative HTTP requests to `inner`, handles `CONNECT` and absolute-URL proxy requests through `ProxyBridge` (rejecting non-LAN unauthenticated clients when `lanNoAuth: true` and `secretKey != ""`), and `CloseAll()` tears down active tunnels.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/terminal -run 'Test(IsLan|ParseCloudflare|StripProxy|ProxyBridge|HTTPForward)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `proxy_bridge.go` and `forward_proxy.go`**

Use `http.Hijacker` inside `WrapHandler` for `CONNECT` tunnels. Mirror `src/terminal/services/terminalProxyBridge.ts` and `src/terminal/services/httpForwardProxy.ts` (including hop-by-hop header stripping and 32 KiB chunks).

- [ ] **Step 4: Run test with race detector**

Run: `go test -race ./internal/terminal -v && go vet ./internal/terminal`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/terminal/proxy_bridge.go internal/terminal/forward_proxy.go internal/terminal/proxy_test.go
git commit -m "feat(go): add ProxyBridge and HTTPForwardProxy"
```

---

### Task 4: `internal/server` Auth, Rate Limiter, Ticket Manager, Scripts & Download/Release Service

**Files:**
- Create: `internal/server/rate_limiter.go`
- Create: `internal/server/ticket_manager.go`
- Create: `internal/server/auth.go`
- Create: `internal/server/scripts.go`
- Create: `internal/server/download.go`
- Create: `internal/server/modules_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/security`, `internal/version`.
- Produces:
  - `func ParseTrustProxy(raw string) bool`, `func ExtractClientIP(r *http.Request, trustProxy bool) string`
  - `type AuthRateLimiter struct` (`IsRateLimited(ip string) (bool, int)`, `RecordFailure(ip string)`, `Clear(ip string)`, `Reset()`)
  - `type TicketManager struct` (`CreateTicket(ttl time.Duration, reusable bool) string`, `ConsumeTicket(ticket string) bool`, `Sweep()`, `Close()`)
  - `type AuthModule struct` (`AdminAuthMiddleware`, `ProxyAuthMiddleware`, `RegisterRoutes(mux *http.ServeMux)`)
  - `type ScriptService struct` (`List`, `Get`, `Save`, `Delete`), `func RegisterScriptRoutes(mux *http.ServeMux, svc *ScriptService, auth func(http.Handler) http.Handler)`
  - `type ReleaseService struct` (`NewReleaseService(opts ReleaseOptions) *ReleaseService`, `ResolveLatestManifest`, `EnsureReleaseAsset`), `func IsAllowedUpstreamURL(raw string) bool`, `func ValidateReleaseAsset(raw, expectedTag string) error`, `func ParseChecksumForAsset(content, asset string) string`
  - `type DownloadHandler struct` (`RegisterRoutes(mux *http.ServeMux)`)

- [ ] **Step 1: Write failing tests in `internal/server/modules_test.go`**

Test:
- `AuthRateLimiter`: allows 14 failures, limits on 15th with `Retry-After >= 1`, evicts expired/oldest beyond `maxEntries`, clears on success.
- `TicketManager`: single-use ticket consumed once, reusable ticket valid across multiple reads until expiry.
- `AuthModule`: `GET /api/auth/status` returns `authRequired`/`authenticated`/`allowedParentOrigins`; `POST /api/auth/login` verifies secret and rate-limits; `POST /api/auth/ticket` requires admin auth and returns `30s` (or `60s` when `reusable: true`). `ProxyAuthMiddleware` accepts admin key, ticket, or valid `gt_proxy_session` HMAC cookie and sets `HttpOnly; SameSite=Lax; Max-Age=43200` (with `; Secure` on `x-forwarded-proto: https`).
- `ScriptService` + routes: CRUD lifecycle, parses `# @title:`, `# @description:`, `# @interpreter:`, rejects names with `..` or `/` and bodies > 1 MiB.
- `ReleaseService` + `DownloadHandler`:
  - `IsAllowedUpstreamURL` allows `https://github.com/...`, `https://api.github.com/...`, `https://objects.githubusercontent.com/...`; rejects `http://`, userinfo URLs, `evil.com`.
  - `ValidateReleaseAsset` accepts `gt-1.3.2-win32-arm64.zip`, `gt-1.3.2-linux-x64.tar.gz`, `SHA256SUMS.txt`, rejects version mismatch and path traversal.
  - `EnsureReleaseAsset` downloads `SHA256SUMS.txt`, verifies SHA-256 (rejects mismatch without leaving corrupt file), caches atomically.
  - `GET /install.sh` and `GET /install.ps1` inject sanitized `INJECTED_HUB_URL`, `INJECTED_GT_REPO`, `INJECTED_GT_VERSION` (stripping injection chars `" ' ` \ $ \r \n`).

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/server -run 'Test(RateLimiter|Ticket|Auth|Script|Release|Download)' -v`
Expected: FAIL.

- [ ] **Step 3: Implement `rate_limiter.go`, `ticket_manager.go`, `auth.go`, `scripts.go`, and `download.go`**

Default `ReleaseService.Repo` stays `"Tonyogo/gt-client"` here (Stage 4 switches defaults & installers to `"Tonyogo/gt-hub"` once GoReleaser publishes). Support `GT_CLIENT_REPO`, `GT_CLIENT_VERSION`, `GT_CLIENT_CACHE_DIR`, `GT_GITHUB_TOKEN`, `GT_PUBLIC_URL`, and `GT_SCRIPTS_DIR`. Resolve `install-gt.sh` / `install-gt.ps1` from `scripts/` or `dist/` (and `dist/gt.js` for `/gt`, returning `503` if absent).

- [ ] **Step 4: Run test with race detector**

Run: `go test -race ./internal/server -run 'Test(RateLimiter|Ticket|Auth|Script|Release|Download)' -v && go vet ./internal/server`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/server/rate_limiter.go internal/server/ticket_manager.go internal/server/auth.go internal/server/scripts.go internal/server/download.go internal/server/modules_test.go
git commit -m "feat(go): add Hub auth, rate limiter, ticket manager, scripts, and release downloads"
```

---

### Task 5: Hub Routes, WS Upgrade Multiplexer, Graceful Shutdown & `gt hub` Wiring

**Files:**
- Create: `internal/server/terminal_routes.go`
- Create: `internal/server/proxy_routes.go`
- Create: `internal/server/ws.go`
- Create: `internal/server/server.go`
- Create: `internal/server/server_test.go`
- Modify: `cmd/gt/main.go`
- Modify: `cmd/gt/main_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/terminal`, `internal/server` (Task 4), `internal/mcp`, `internal/web`, `internal/version`, `internal/protocol`.
- Produces:
  - `func RedactWSURLSecrets(rawURL string) string`
  - `type Server struct` with `New(cfg config.HubConfig, opts ...Option) *Server`, `Handler() http.Handler`, `ListenAndServe(ctx context.Context) error`, `Shutdown(timeout time.Duration) error`, `HostManager() *terminal.HostManager`
  - `gt hub` (alias `gt server`) command in `cmd/gt/main.go` with flags `--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`.

- [ ] **Step 1: Write failing tests in `internal/server/server_test.go` and update `cmd/gt/main_test.go`**

Test:
- Security headers (`X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, CSP `frame-ancestors` per `GT_FRAME_ANCESTORS` / `GT_STRICT_FRAME_ANCESTORS`).
- `GET /health` returns `{"status":"ok","version":"..."}`.
- `RedactWSURLSecrets` redacts `key`, `x-admin-key`, `admin_key`, `ticket` as `***` while keeping `hostId`.
- All route aliases work identically: `/api/terminal/hosts` & `/api/admin/terminal/hosts`, `/api/terminal/files/{hostId}/list` & `/api/terminal/files/list?hostId=...`, `/api/proxy/{hostId}/ports` & `/api/admin/proxy/{hostId}/ports`, `/api/scripts` & `/api/admin/scripts`, `/api/terminal/mcp` (`GET` & `POST`).
- **Full self-hosted Go loop (in-process `httptest.NewServer` running `server.New(...)`)**:
  1. Start Go `agent.RunDaemon` connected to the Go Hub's `/api/terminal/agent-ws` (and `agent-data-ws`).
  2. Call `client.RunNodes`, `client.RunExec` (streaming WS), `client.RunCp` (upload & download), `client.RunTaskList`, `client.RunCronList`, `mcp.NewEngine(mcp.NewRestAdapter(...))` (`gt_list_nodes`, `gt_exec`), and `client.TCPTunnelClient` port forward to a local echo server — all succeed end-to-end!
  3. Attach a browser WS client to `/api/terminal/ws?hostId=<id>&ticket=<ticket>`, send resize + input, receive PTY output.
  4. Duplicate online agent registration with same `machineId` is rejected with `4009`.
- `Shutdown` closes WS clients with `1001 Going Away` cleanly.
- `cmd/gt/main_test.go`: asserts `gt hub` and alias `gt server` are registered with flags `--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/server -run 'Test(Server|Redact|FullGoLoop)' -v && go test ./cmd/gt -v`
Expected: FAIL.

- [ ] **Step 3: Implement `terminal_routes.go`, `proxy_routes.go`, `ws.go`, `server.go`, and wire `gt hub` in `cmd/gt/main.go`**

- `terminal_routes.go`: register all endpoints from `src/terminal/routes/terminalRoutes.ts` (hosts, files query + RESTful `/{hostId}/*`, exec, cron, logs, version, mcp) under both `/api/terminal` and `/api/admin/terminal` wrapped by `AdminAuthMiddleware`.
- `proxy_routes.go`: register `ports`, `egress`, `speedtest/{ping,download,upload,probe}`, `{hostId}/port/{port}`, `{hostId}/port/{port}/{rest...}`, `{hostId}/request` under both `/api/proxy` and `/api/admin/proxy` wrapped by `ProxyAuthMiddleware` (no JSON pre-parse on streaming routes).
- `ws.go`: multiplex all 5 WS endpoints (`/api/terminal/{ws,agent-ws,agent-data-ws,exec-ws,proxy-ws}` and `/api/admin/terminal/*`), apply rate limiting + ticket/admin-key auth, enable `permessage-deflate` on all except `agent-data-ws`, run 30s/75s agent heartbeat sweep, handle v1 `JSON:` and v2 binary frames (`CONTROL_JSON`, `STREAM_OUTPUT`, `TERMINAL_RAW`, `FILE_CHUNK_RES`, `HISTORY_SYNC`, `PROXY_*`), and expose `CloseAllClients(code, reason)`.
- `server.go`: wrap mux with security headers + `HTTPForwardProxy`, validate security config warning on default key, handle `SIGINT`/`SIGTERM` via 5s graceful shutdown.
- `cmd/gt/main.go`: add `newHubCmd` (`Use: "hub"`, `Aliases: []string{"server"}`) calling `config.LoadHubConfig` overridden by explicit flags, and `srv.ListenAndServe(ctx)`.

- [ ] **Step 4: Run Stage 3 full verification gate**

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
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=1.3.2-dev" -o "/tmp/gt-stage3-${os}-${arch}${ext}" ./cmd/gt || exit 1
done
rm -f /tmp/gt-stage3-*
npm test
```
Expected: `go test -race ./...` and `go vet ./...` pass (including full Go Hub ↔ Go Agent ↔ Go CLI E2E test), all 6 `CGO_ENABLED=0` binaries compile cleanly, and existing Jest `npm test` suite passes.

- [ ] **Step 5: Commit**

```bash
git add internal/server/terminal_routes.go internal/server/proxy_routes.go internal/server/ws.go internal/server/server.go internal/server/server_test.go cmd/gt/main.go cmd/gt/main_test.go go.mod go.sum
git commit -m "feat(go): add Hub server, WS multiplexer, graceful shutdown, and gt hub command"
```
