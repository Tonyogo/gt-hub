# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commonly Used Commands

### Build & Run (Go Single Binary + Embedded Frontend)
- Build host single binary (`./dist/gt`, embeds `internal/web/dist` via `-tags embed_web`): `bash scripts/build-go.sh`
- Build all 6 platform release archives (`linux-{x64,arm64}`, `darwin-{x64,arm64}`, `win32-{x64,arm64}`) + `SHA256SUMS.txt`: `bash scripts/build-go.sh --all`
- Skip frontend rebuild during Go-only iteration: `bash scripts/build-go.sh --skip-frontend`
- Override injected version: `bash scripts/build-go.sh --version <ver>`
- Run Go Hub server: `./dist/gt hub` (alias: `./dist/gt server`; flags `--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`)
- Run Go Agent / CLI: `./dist/gt agent start`, `./dist/gt nodes`, `./dist/gt exec <node> <cmd>`

### Testing & Static Checks
- Run full Go test suite & vet (always specify explicit packages `./cmd/... ./internal/...`):
  `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`
- Run targeted package tests during iteration:
  `go test -race -count=1 ./internal/<pkg>`

### Frontend Development (`frontend/`)
- Install frontend dependencies: `npm --prefix frontend ci --no-audit --no-fund`
- Frontend dev server (Vite at `http://localhost:5174`, proxies `/api/terminal` to port 8000): `npm --prefix frontend run dev`
- Build frontend bundle (`dist/frontend`): `npm --prefix frontend run build`

### Build & Versioning Rules
- Always build Go binaries with `CGO_ENABLED=0` and include `-tags embed_web` once `internal/web/dist/index.html` exists (`scripts/build-go.sh` handles this automatically).
- Git tags (`v*`) are the single source of truth for versioning: `scripts/build-go.sh` injects `Version` from `--version` or `git describe --tags --abbrev=0` (stripping leading `v`, fallback `dev`) into `github.com/Tonyogo/gt-hub/internal/version.{Version,GitCommit,BuildTime}` via `-ldflags`.
- Release automation uses `.goreleaser.yaml` + `.github/workflows/release.yml` (pushing tag `v*` publishes to `Tonyogo/gt-hub`). CI runs `.github/workflows/ci.yml` (`go-test-linux`, `go-test-windows`, `go-build-matrix`).

## High-Level Architecture

`gt-hub` is a single-binary Go (`go1.26`) WebSocket Hub, WebTerminal service, reverse agent cluster manager, CLI, and MCP server for Gemini Terminal (`gt`).

### Directory Layout

- **`cmd/gt/` (`cmd/gt/main.go`)**:
  - Cobra-based unified entrypoint for the `gt` CLI, `gt hub`/`server`, `gt agent`, and `gt mcp`.
  - Commands: `auth` (`login`, `status`, `logout`), `config`, `nodes`/`ps`, `exec`, `cp`, `task`, `cron`, `forward`, `proxy`, `speedtest`, `version`/`-v`, `agent`, `mcp`, `hub`/`server`.

- **`internal/server/`**:
  - HTTP server & middleware (`server.go`), admin/ticket authentication & rate limiting (`auth.go`, `rate_limiter.go`, `ticket_manager.go`), REST routes (`terminal_routes.go`, `proxy_routes.go`, `scripts.go`), and installer/release caching (`download.go` serving `/install.sh`, `/install.ps1`, `/gt/latest`, `/gt/releases/{version}/{asset}`).
  - WebSocket multiplexer (`ws.go`): Handles `/api/terminal/ws` (browser terminal), `/api/terminal/agent-ws` (reverse agent tunnel), `/api/terminal/agent-data-ws` (proxy data channels), `/api/terminal/exec-ws` (CLI streaming exec), and `/api/terminal/proxy-ws` (CLI reverse proxy tunnel), plus `/api/admin/terminal/*` aliases.

- **`internal/terminal/`**:
  - Core Hub services: `HostManager` (`host_manager.go`), `Session` (`session.go`), `ExecBridge` (`exec_bridge.go`), `ExecService` (`exec_service.go`), `ExecCallbackService` (`exec_callback.go`), `FileService` (`file_service.go`), `CronService` (`cron_service.go`), `LogService` (`log_service.go`), `ProxyBridge` (`proxy_bridge.go`), `HTTPForwardProxy` (`forward_proxy.go`), `RPCDispatcher` (`rpc_dispatcher.go`), and `DirectMCPAdapter` (`mcp_adapter.go`).

- **`internal/agent/`**:
  - Reverse agent daemon (`daemon.go`, `runner.go`, `session_manager.go`, `pane_pty.go`, `pty*.go`, `pipe.go`, `history.go`, `batcher.go`) connecting out to `/api/terminal/agent-ws`.
  - Handles command/task execution (`cmd_exec.go`, `task_manager.go`), file RPC (`file_rpc.go`), reverse proxy tunneling (`proxy_handler.go`, `ports_*.go`), and local cron scheduling (`cron_handler.go`, `cron_scheduler.go`).

- **`internal/client/`**:
  - CLI command implementations (`auth.go`, `config_cmd.go`, `hosts.go`, `exec.go`, `cp.go`, `task.go`, `cron.go`, `proxy.go`, `version.go`, `helpers.go`, `errors.go`).

- **`internal/protocol/` & `testdata/protocol_vectors.json`**:
  - Protocol v2 capability negotiation, binary packet framing (`0x01..0x0a`), async outbound WebSocket writer, and `coder/websocket` wrapper (`protocol.go`, `ws.go`, `async_queue.go`).
  - `testdata/protocol_vectors.json` holds cross-language wire test vectors verified by `internal/protocol/protocol_test.go`.

- **`internal/config/`, `internal/security/`, `internal/mcp/`, `internal/version/`**:
  - `config`: Hub config (`hub.go`) and `~/.gt/config.json` multi-context store (`store.go`).
  - `security`: Timing-safe secret comparison (`auth.go`) and agent path guard (`pathguard.go`).
  - `mcp`: MCP JSON-RPC 2.0 engine, 17 tools, security guard (`--read-only`, `--nodes`, `--max-output`), and REST adapter.
  - `version`: Build metadata injected via `-ldflags`.

- **`internal/web/` & `frontend/`**:
  - `frontend/`: React 18 SPA built with Vite, TypeScript, Tailwind CSS, xterm.js, and Monaco Editor.
  - `internal/web/`: Embeds `internal/web/dist` (`embed_on.go` with `-tags embed_web`, `embed_off.go` disk fallback) and serves SPA static assets with gzip LRU caching and reserved path protection (`web.go`).
