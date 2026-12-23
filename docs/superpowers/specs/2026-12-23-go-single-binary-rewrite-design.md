# gt-hub Go Single-Binary Full-Platform Rewrite Design

**Date:** 2026-12-23
**Status:** Draft (Pending User Spec Review)
**Branch Strategy:** Single long-lived branch `feat/go-rewrite` branched from `main`, delivered in 5 verified stages (Stages 0–4).

## 1. Intent & Scope

Rewrite `gt-hub` (currently ~28.6k LOC of TypeScript across Hub server, Terminal WS/services, Agent daemon, CLI, and shared protocol/MCP) in Go and ship it as a **single All-in-One executable (`gt`)** for all major desktop/server platforms:

- `linux/amd64` (`linux-x64`)
- `linux/arm64` (`linux-arm64`)
- `darwin/amd64` (`darwin-x64`)
- `darwin/arm64` (`darwin-arm64`)
- `windows/amd64` (`win32-x64`)
- `windows/arm64` (`win32-arm64`)

### Success Criteria

1. One static, zero-CGO (`CGO_ENABLED=0`) executable `gt` provides Hub (`gt hub` / `gt server`), Agent daemon (`gt agent ...`), CLI (`gt nodes`, `gt exec`, `gt cp`, etc.), and MCP stdio server (`gt mcp`), with the built React 18 SPA embedded via `//go:embed`.
2. Full wire, config, route, and security compatibility with the existing Node.js/TypeScript implementation and `docs/protocol.md` / `docs/rust-client-protocol.md` (including v1 `JSON:` text frames and v2 binary frames) so Go and Node/Rust peers interoperate seamlessly during staged migration.
3. Cross-platform compilation succeeds for all 6 targets without Node.js, `node-pty`, or Python 3 runtime dependencies.
4. Automated release artifacts follow the existing `gt-<version>-<platform>.tar.gz` / `.zip` + `SHA256SUMS.txt` convention published to `Tonyogo/gt-hub` GitHub Releases.

### Explicit Non-Goals

- Rewriting `frontend/` (React 18 + Vite + Tailwind + xterm.js + Monaco stays untouched; built output is embedded into Go).
- Redesigning the wire protocol, HTTP API, or `~/.gt/` config schema.
- Splitting Hub and CLI into separate binaries.

---

## 2. Technology Choices

| Concern | Choice | Rationale |
| :--- | :--- | :--- |
| Go version | Go `1.22+` (workspace runs `go1.26.0`) | Native `net/http.ServeMux` method/path pattern routing |
| CLI framework | `github.com/spf13/cobra` | Subcommands, aliases, `DisableFlagParsing` passthrough for `gt exec` |
| HTTP server/router | Stdlib `net/http` | Minimal dependencies, native streaming for `/api/proxy` & `CONNECT` |
| WebSocket transport | `github.com/coder/websocket` | Context-aware concurrency, `permessage-deflate` control; isolated behind an internal transport wrapper so swapping implementation if negotiation quirks arise does not leak into business logic |
| PTY (Unix) | `github.com/creack/pty` (`//go:build !windows`) | Pure Go, `CGO_ENABLED=0`, replaces `node-pty` and Python 3 fallback |
| PTY (Windows) | `github.com/aymanbagabas/go-pty` (`//go:build windows`) | Pure Go ConPTY support with pipe fallback when ConPTY is unavailable |
| Cron scheduler | `github.com/robfig/cron/v3` | Standard 5-field cron with timezone support; paired with `import _ "time/tzdata"` |
| Terminal raw mode | `golang.org/x/term` | Cross-platform raw TTY mode and terminal size queries for `gt exec -it` |
| MCP server | Stdlib `encoding/json` JSON-RPC 2.0 loop | Matches existing 659-line `McpEngine` behavior 1:1 with zero heavy SDK deps |
| Static compression | Stdlib `compress/gzip` | Zero extra deps, universally supported; avoids heavy pure-Go brotli deps |
| Template formatting | Stdlib `text/template` | Native compatibility with existing Docker/Go `--format` flag |
| Release pipeline | GoReleaser + GitHub Actions + `scripts/build-go.sh` | Single config for 6-target build, archive mapping, `SHA256SUMS.txt`, and GitHub Releases |

---

## 3. Architecture & Repository Layout

During migration on `feat/go-rewrite`, Go code coexists with `src/`, `frontend/`, and `tests/`. Existing TS source and tests remain untouched (except adding shared protocol test vectors) until Stage 4 cutover is approved.

```text
cmd/gt/
  main.go                       # Single binary entry point (imports _ "time/tzdata")
internal/
  version/                      # ldflags-injected Version, GitCommit, BuildTime + GOOS/GOARCH
  protocol/                     # v1/v2 frames (0x01–0x0a), CONTROL_JSON, JSON: prefix, capability negotiation, WS wrapper
  config/                       # ~/.gt/config.json (multi-context, machineId, agentName), env overrides, HubConfig
  security/                     # SHA-256 + ConstantTimeCompare, admin key extraction, proxy HMAC cookie, PathGuard
  mcp/                          # JSON-RPC 2.0 engine, tool definitions, security guard, truncation, REST/direct adapters
  web/                          # //go:embed all:dist (dist copied from dist/frontend at build time; gitignored)
  client/                       # Cobra commands, ConfigStore wiring, interactive exec, cp Range transfer, forward/proxy/speedtest, templates
  agent/                        # Daemon lifecycle, pty_unix/pty_windows, proc_unix/proc_windows, WS loop & data channels,
                                #   session/historyBuffer/streamBatcher/panePty, taskManager, fileRpc, cmdExec, cronScheduler, proxyHandler
  terminal/                     # hostManager, session, execBridge, execService, execCallbackService, proxyBridge,
                                #   httpForwardProxy, cronService, logService, fileService, rpcDispatcher
  server/                       # HTTP mux assembly, auth/ticket/rateLimiter, scripts API, download/gtReleaseService,
                                #   static gzip/ETag/SPA handler, security headers, graceful shutdown
scripts/
  build-go.sh                   # Local single-target or 6-target CGO_ENABLED=0 build + frontend copy
testdata/
  protocol_vectors.json         # Shared byte-level vectors asserted by both Jest (TS) and go test
```

### Entry Point & CLI Contract

- Running `gt` with no arguments prints CLI help (matches existing behavior).
- `gt hub` (alias: `gt server`) starts the Hub server with flags `--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`.
  - Precedence: `CLI flag > Environment variables > Defaults`.
  - Supported env vars (parity with `config/default.ts` and middleware): `GT_HOST`, `PORT`, `ADMIN_SECRET_KEY`, `GT_KEY`, `LOG_LEVEL`, `TIME_ZONE`, `TZ`, `ENABLE_UI`, `GT_PUBLIC_URL`, `TRUST_PROXY`, `GT_FRAME_ANCESTORS`, `GT_STRICT_FRAME_ANCESTORS`, `GT_SCRIPTS_DIR`, `GT_CLIENT_REPO`, `GT_CLIENT_VERSION`, `GT_CLIENT_CACHE_DIR`, `GT_CLIENT_MANIFEST_TTL_MS`, `GT_CLIENT_MANIFEST_TIMEOUT_MS`, `GT_GITHUB_TOKEN`, `GT_FORWARD_PROXY_ENABLED`, `GT_FORWARD_PROXY_LAN_NO_AUTH`.
  - Defaults: host `0.0.0.0`, port `8000`, admin key `gt-hub`, timezone `Asia/Shanghai`, UI enabled, forward proxy enabled.
- All existing CLI subcommands keep exact names, aliases, and global flags (`-c/--context`, `-s/--server`, `-k/--key`, `--json`, `--format`, `-v/--version`, `-h/--help`):
  `version`, `nodes [prune]`, `ps`, `exec`, `cp`, `forward`, `proxy`, `speedtest`, `task <ls|logs|kill>`, `cron <ls|add|rm|pause|resume|run|logs>`, `agent <start|stop|restart|status|logs|name>`, `auth <login|status|logout>`, `login`, `logout`, `config <get-contexts|current-context|use-context|set-context|delete-context|view|list>`, `mcp`.
- `gt exec` uses `DisableFlagParsing: true` and preserves the exact positional extraction of Hub flags before `<node>` and verbatim passthrough of flags/args after `<node>`.

### Version Injection

```go
package version

var (
    Version   = "dev"
    GitCommit = "unknown"
    BuildTime = "unknown"
)
```

Injected via:

```text
-trimpath -ldflags "-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=${VERSION} -X github.com/Tonyogo/gt-hub/internal/version.GitCommit=${COMMIT} -X github.com/Tonyogo/gt-hub/internal/version.BuildTime=${BUILD_TIME}"
```

`formatShortVersion` matches the existing string: `gt version <version> (commit: <commit>, built: <time>, <os>/<arch>)`.

---

## 4. Compatibility Contracts

### 4.1 Wire Protocol (`internal/protocol`)

- `PROTOCOL_VERSION = 2`.
- Binary frame types (`BIN_MSG_TYPE`): `0x01` `STREAM_INPUT`, `0x02` `STREAM_OUTPUT`, `0x03` `TERMINAL_RAW`, `0x04` `HISTORY_SYNC`, `0x05` `PROXY_HTTP_REQ_BODY`, `0x06` `PROXY_HTTP_RES_BODY`, `0x07` `PROXY_TCP_DATA`, `0x08` `CONTROL_JSON`, `0x09` `FILE_CHUNK_REQ`, `0x0a` `FILE_CHUNK_RES`.
- Packet layout: `[1B msgType][1B idLen (<=255)][idLen B ASCII id][payload]`.
- `FILE_CHUNK_REQ` / `FILE_CHUNK_RES` payload: `[4B uint32 BE metaLen][metaLen B UTF-8 JSON][rawData]`.
- `CONTROL_JSON` payload: UTF-8 JSON validated against the complete `VALID_CONTROL_TYPES` allowlist from `src/shared/protocol/binaryProtocol.ts`.
- Backward compatibility: accept and emit v1 text frames `JSON:{...}` when `binaryControl` is not negotiated; handle `PING` / `PONG` keepalives.
- Capability negotiation query params: `protocolVersion`, `binaryControl`, `binaryFile`, `framedTerminal`, `stdinEof`, `binaryExec`, `proxyDataChannels`, `maxProxyChunk` (clamped to `[32768, 65536]`, default `32768`).
- WebSocket routes (both `/api/terminal/*` and `/api/admin/terminal/*`):
  - `ws` (browser terminal) — `permessage-deflate`, `no_context_takeover`, 1024B threshold.
  - `agent-ws` (agent reverse tunnel) — `permessage-deflate`, `no_context_takeover`, 1024B threshold.
  - `agent-data-ws` (proxy data channel pool, recommended 4, max 16 per host) — compression **disabled**.
  - `exec-ws` (CLI streaming exec) — `permessage-deflate`, `no_context_takeover`, 1024B threshold.
  - `proxy-ws` (CLI TCP/HTTP tunnel) — `permessage-deflate`, `no_context_takeover`, 1024B threshold, `TCP_NODELAY`.
- Shared byte-level vectors in `testdata/protocol_vectors.json` verify exact parity between TS (`binaryProtocol.ts`) and Go (`internal/protocol`).

### 4.2 Auth & Security (`internal/security`, `internal/server`)

- **Admin key extraction precedence:** `x-admin-key` header → `Authorization: Bearer <token>` → query `admin_key` → `x-admin-key` → `key`.
- **Constant-time verification:** SHA-256 hash both inputs to 32 bytes, then compare via `crypto/subtle.ConstantTimeCompare`. When configured secret key is `""`, auth is disabled (matches `safeCompareSecret`).
- **Tickets:** 24 random bytes hex-encoded, 30s default TTL, single-use unless `reusable` is set, swept every 60s.
- **Rate limiter:** 1-minute window, max 15 failures, max 10,000 tracked IPs (evicts expired then oldest). `X-Forwarded-For` honored only when `TRUST_PROXY` is enabled (boolean/hop count/value parsed like `parseTrustProxySetting`).
- **Proxy session cookie:** `gt_proxy_session=<expiresAtMs>.<nonceHex>.<hmacSha256Hex>`, `HttpOnly; SameSite=Lax; Max-Age=43200`, `; Secure` when request is HTTPS or `x-forwarded-proto: https`.
- **Security headers:** `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, optional `Content-Security-Policy: frame-ancestors 'self' ...` controlled by `GT_FRAME_ANCESTORS` and `GT_STRICT_FRAME_ANCESTORS=true`.
- **Log redaction:** Mask `key`, `x-admin-key`, `admin_key`, and `ticket` query values as `***` in WebSocket upgrade logs.
- **PathGuard:** Enforce `--workspace` boundary containment and path traversal rejection for all Agent file RPC actions and Hub script/cron/release cache file paths.

### 4.3 Persistence & Directory Layout (`~/.gt/` Parity)

All existing files, paths, and JSON schemas remain unchanged:

- `~/.gt/config.json` (override: `GT_CONFIG_DIR`; dir `0700`, file `0600` on Unix): `currentContext`, `contexts`, `machineId`, `agentName`.
- Agent state: `~/.gt/agent.json`, `~/.gt/agent.log`, `~/.gt/cron.json`, `~/.gt/schedule/history.json` (max 100 entries), `~/.gt/scripts/cache/`.
- Hub state: `~/.gt/cron/<nodeId>.json` (max 100 executions), `~/.gt/scripts/<name>` (override: `GT_SCRIPTS_DIR`), `data/gt-releases/<tag>/<asset>` (override: `GT_CLIENT_CACHE_DIR`).
- Timezone resolution: `TIME_ZONE` → `TZ` → system timezone → `Asia/Shanghai`, backed by embedded `time/tzdata`.

---

## 5. Subsystem Designs

### 5.1 Agent Daemon (`internal/agent`)

- **PTY interface (`PtyProcess`):** `Read`, `Write`, `Resize(cols, rows)`, `Wait`, `Kill(sig)` (plus `CloseStdin` for pipe mode).
  - `pty_unix.go` (`//go:build !windows`): `creack/pty` spawning `<shell> -c <command>` or `<shell> -i` for simple shells; clamps cols `[10, 500]`, rows `[5, 200]`.
  - `pty_windows.go` (`//go:build windows`): `aymanbagabas/go-pty` ConPTY with `powershell -Command` / `cmd /c`; falls back to `PipeProcess` if ConPTY init fails.
  - `pipe.go`: Non-TTY fallback driver (`tty: false`, `rawBinaryStdin`, Ctrl+C → `SIGINT`, Ctrl+D → EOF, CRLF→LF normalization when pseudo-tty pipe mode).
- **Daemon & process tree (`proc_unix.go` / `proc_windows.go`):**
  - `gt agent start` spawns `os.Executable()` with `--internal-daemon` and original flags.
  - Unix: `SysProcAttr{Setsid: true}`, ignore `SIGHUP`, terminate process group via negative PID (`-pid`), escalate to `SIGKILL` after 1s.
  - Windows: `CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS`, terminate tree cleanly via Job Object / `taskkill /T /F`.
  - `gt agent status|stop|restart|logs|name` read/update `~/.gt/agent.json` and `~/.gt/agent.log` with output compatible with `install-gt.sh` (`Status     : Running`).
- **Connection & multiplexing:**
  - Connects to `/api/terminal/agent-ws` with 15s handshake timeout, 15s heartbeat interval, 60s timeout (doubled to 120s while file RPCs are active), and exponential reconnect backoff.
  - Opens up to 4 (server-recommended, cap 16) `/api/terminal/agent-data-ws` channels when `proxyDataChannels` is negotiated.
  - Handles `file_rpc` (including binary chunk Req/Res), `cmd_exec`, streaming `cmd_stream_*` (with `StreamBatcher`), split panes (`pane-*` via `SecondaryPanePtyManager`), `history_sync` (`TerminalHistoryBuffer`), `cron_*` (`CronScheduler` with `concurrency: forbid` and Hub script caching), and `proxy_*` (HTTP/TCP reverse tunneling, `list_ports`, `net_ping`, `net_probe`, `http://internal.speedtest/*`).

### 5.2 Hub Server & Terminal Services (`internal/terminal`, `internal/server`)

- **HTTP layering (matches `src/server/index.ts`):**
  1. Outermost `HttpForwardProxy` intercepts forward-proxy HTTP requests and `CONNECT` tunnels (`GT_FORWARD_PROXY_ENABLED`, `GT_FORWARD_PROXY_LAN_NO_AUTH`), using `net.Dial` + bidirectional `io.Copy`.
  2. Inner `net/http.ServeMux` mounts routes in parity with `src/server/app.ts`:
     - `/api/proxy/...` and `/api/admin/proxy/...` (raw streaming body, no JSON pre-parse; `proxyAuthMiddleware` with HMAC cookie).
     - `/install.sh`, `/install.ps1`, `/gt/latest`, `/gt/releases/{version}/{asset}`, `/gt` (plus `/api/terminal/*` aliases).
     - `/api/auth/status`, `/api/auth/login`, `/api/auth/ticket` (admin auth required on `ticket`).
     - `/api/terminal/...` and `/api/admin/terminal/...` (hosts, files including RESTful `/{hostId}/*` aliases, exec, cron, logs, version, mcp).
     - `/api/scripts/...` and `/api/admin/scripts/...`.
     - `/health` (`{"status":"ok","version":"..."}`).
     - Embedded frontend static handler (`internal/web`) with gzip response caching (for compressible files >=1KB and <=4MB, streaming gzip above 4MB), weak `ETag` + `If-None-Match` (`304`), `Cache-Control: public, max-age=31536000, immutable` for `assets/`, `no-cache` for `index.html`/favicons, and SPA fallback skipping `/api`, `/health`, `/install.*`, `/gt`, `/gt/*`.
     - When `ENABLE_UI=false` or `--no-ui`, UI static routes are disabled. When `internal/web/dist/index.html` is absent during dev builds, returns 404 with a build hint.
- **Hub Terminal Services:** `HostManager` (registration, conflict rejection `4009`, machineId uniqueness, touch/keepalive, RPC response routing, pane sessions), `ExecBridge` (`exec-ws` ↔ agent stream), `ExecService` + `ExecCallbackService`, `ProxyBridge` (HTTP/TCP mux over `agent-data-ws` / `agent-ws`, egress IP lookup via Cloudflare trace / ipify with 60s cache, speedtest endpoints), `CronService`, `LogService`, `FileService` (range downloads, chunked uploads, multipart streaming).
- **Hub WebSocket Upgrade:** Single upgrade dispatcher handling all 5 paths and `/api/admin/terminal/*` aliases, applying rate limiting, ticket/admin-key auth, `TCP_NODELAY` on proxy/agent sockets, and agent heartbeat sweep (30s interval, 75s timeout).
- **Graceful Shutdown:** On `SIGINT`/`SIGTERM`, close forward-proxy tunnels, send WS `1001 Going Away` to all active clients across all 5 WS pools, then run `http.Server.Shutdown` with a 5s deadline.

### 5.3 CLI & MCP (`internal/client`, `internal/mcp`)

- **CLI commands:** Full parity with `src/client/index.ts`, including:
  - `gt cp` chunked HTTP Range downloads and chunked uploads.
  - `gt exec` interactive raw TTY (`-it`), piped stdin EOF (`stdinEof`), detached mode (`-d`), WS streaming (`--stream`, default) and HTTP polling (`--poll`), remote exit code forwarding, `SIGWINCH` resize forwarding.
  - `gt forward` / `gt proxy` / `gt speedtest` using `/api/terminal/proxy-ws` and local TCP/HTTP listeners.
  - `gt nodes`/`ps`/`task`/`cron` supporting `--json` and Go `text/template` `--format` (`table ...` prefix handling matching `formatTemplate`).
- **MCP:** Shared `McpEngine` with `guard` (`--read-only`, `--nodes` allowlist, `--max-output` truncation) serving both `gt mcp` (stdio JSON-RPC 2.0) and Hub `/api/terminal/mcp` (`GET`/`POST` via direct adapter).

---

## 6. Cross-Platform Build & Release Pipeline

### Target Matrix (`CGO_ENABLED=0`)

| Platform ID | `GOOS` | `GOARCH` | Archive |
| :--- | :--- | :--- | :--- |
| `linux-x64` | `linux` | `amd64` | `.tar.gz` |
| `linux-arm64` | `linux` | `arm64` | `.tar.gz` |
| `darwin-x64` | `darwin` | `amd64` | `.tar.gz` |
| `darwin-arm64` | `darwin` | `arm64` | `.tar.gz` |
| `win32-x64` | `windows` | `amd64` | `.zip` |
| `win32-arm64` | `windows` | `arm64` | `.zip` |

### Release & Download Changes

- **`.goreleaser.yaml`:**
  - `before.hooks`: build `frontend/` and copy `dist/frontend` to `internal/web/dist`.
  - Build `./cmd/gt` with `CGO_ENABLED=0`, `-trimpath`, version ldflags across all 6 targets.
  - Archive filename template maps to `gt-<version>-<platform>.tar.gz` (Windows: `.zip`), matching `gtReleaseService.ts`.
  - Checksum file named `SHA256SUMS.txt`.
  - Publishes directly to `Tonyogo/gt-hub` GitHub Releases.
- **`scripts/build-go.sh`:** Builds frontend + copies into `internal/web/dist` (optional `--skip-frontend`), then compiles either host target or `--all` (all 6 targets) + generates `SHA256SUMS.txt`.
- **Release proxy (`gtReleaseService.ts` & Go `internal/server/download`):** Default repo updated to `Tonyogo/gt-hub` in Stage 4; platform allowlist/regex extended with `win32-arm64`.
- **Installers (`scripts/install-gt.sh`, `scripts/install-gt.ps1`):** Default repo updated to `Tonyogo/gt-hub` in Stage 4; `install-gt.ps1` detects ARM64 (`win32-arm64`). Node bundle fallback stays intact until Stage 4 cutover, then becomes a clear deprecation/guidance message (or removed after approval).

---

## 7. Staged Migration Plan (`feat/go-rewrite`)

Every stage ends with green `go test ./...`, green `go vet ./...`, green `npm test` (while TS coexists), and verified cross-compilation.

| Stage | Scope | Verification Gate |
| :--- | :--- | :--- |
| **Stage 0** | `go.mod`, `cmd/gt/main.go`, `internal/version`, `internal/protocol`, `internal/config`, `internal/security`, `internal/mcp`, `internal/web` (empty placeholder), `testdata/protocol_vectors.json` | TS & Go pass shared `protocol_vectors.json` byte-for-byte; `gt mcp` unit tests pass; `CGO_ENABLED=0` builds all 6 targets; `npm test` green |
| **Stage 1** | `internal/client` (all CLI commands except daemon runtime hooks): `version`, `auth`/`login`/`logout`, `config`, `nodes`/`ps`, `exec`, `cp`, `task`, `cron`, `forward`, `proxy`, `speedtest`, `mcp` | Go unit tests + E2E against live **Node.js Hub** (exec `-it`/piped/detached, cp upload/download, forward/proxy/speedtest, cron, task, MCP stdio) |
| **Stage 2** | `internal/agent`: `pty_unix`/`pty_windows`, `proc_unix`/`proc_windows`, daemon lifecycle, WS reconnect/heartbeat & `agent-data-ws`, `fileRpc`+`pathGuard`, `cmdExec`, `taskManager`, `cronScheduler`, `proxyHandler`, `panePtyManager` | Go Agent connects to live **Node.js Hub** and passes browser terminal, split pane, file manager, task, cron, proxy & speedtest checks; 6-target cross-build passes |
| **Stage 3** | `internal/terminal` + `internal/server` + `internal/web` embedding (`gt hub` / `gt server`): all HTTP/WS routes, `/api/admin/*` aliases, auth/ticket/rateLimiter, `httpForwardProxy`, scripts, downloads, gzip/ETag/SPA, graceful shutdown | Full self-hosted Go loop (`gt hub` + embedded UI + Go `gt agent` + Go `gt` CLI) passes; existing **Node.js CLI/Agent** also connect cleanly to Go `gt hub` |
| **Stage 4** | `.goreleaser.yaml`, `scripts/build-go.sh`, CI matrix (`.github/workflows/ci.yml` including `windows-latest` Go test), `install-gt.sh` / `install-gt.ps1` updates, `CLAUDE.md` update, and post-approval removal of obsolete TS server/agent/CLI code (keeping `frontend/`) | CI passes on Linux + Windows; 6-target release dry-run produces valid archives and `SHA256SUMS.txt`; user approves merge to `main` |

---

## 8. Key Risks & Mitigations

1. **`permessage-deflate` interop between `coder/websocket` and Node `ws`:** Tested immediately in Stage 0/1 against a real Node `ws` server. If negotiation differs, adjustments stay encapsulated inside `internal/protocol`'s WS wrapper (or swap transport library inside that wrapper only).
2. **Windows ConPTY runtime behavior:** Cross-compilation only guarantees compilation. Stage 4 adds a `windows-latest` GitHub Actions job running `go test` on PTY, pipe fallback, path handling, and process-tree termination before cutting the first release.
3. **Binary size with embedded frontend (xterm.js + Monaco):** Mitigated with `-s -w`, `-trimpath`, and release archive compression (`.tar.gz`/`.zip`). No runtime bloat outside `internal/web/dist`.
4. **Missing tzdata in minimal containers (Alpine/scratch):** Mitigated unconditionally by `import _ "time/tzdata"` in `cmd/gt/main.go`.
