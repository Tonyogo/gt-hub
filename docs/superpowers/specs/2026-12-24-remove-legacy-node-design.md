# Remove Legacy Node.js/TypeScript Code & Refresh Documentation Design

**Date:** 2026-12-24
**Status:** Draft (Pending User Spec Review)
**Target Branch:** `chore/remove-legacy-node` (branched from `main`)

## 1. Intent & Scope

Following the Go single-binary `v2.0.0` release, remove all legacy Node.js/TypeScript Hub, Agent, CLI, test, deployment, and installer fallback code from the repository, make Go + `frontend/` the sole supported stack, and update active documentation to match the actual codebase.

### Confirmed Decisions

1. **Root `tests/` and root Node tooling:** Delete the entire root `tests/` directory (including the ~17 frontend-oriented Jest tests), root `package.json`, `package-lock.json`, `jest.config.js`, `tsconfig.json`, `eslint.config.mjs`, `.prettierrc`, and `.prettierignore`. Keep `frontend/` build-only (`tsc --noEmit && vite build`), with `go test` covering backend, agent, CLI, MCP, and protocol behavior.
2. **Deployment & installer fallbacks:** Switch completely to pure Go mode. Delete `ecosystem.config.js` and `scripts/deploy.sh`, remove the `GT_RUNTIME=node` / `gt.js` fallback branch from `scripts/install-gt.sh`, and remove the legacy `GET /gt` and `GET /api/terminal/gt` (`gt.js`) bundle endpoints from `internal/server/download.go`.
3. **Local build version source:** Git tags are the single source of truth. `scripts/build-go.sh` resolves the default version from `git describe --tags --abbrev=0` (stripping leading `v`), falling back to `dev` when no tag is found (matching GoReleaser release semantics).
4. **Historical archives:** Leave `docs/superpowers/` untouched to preserve historical design decisions and plans. Leave `docs/rust-client-protocol.md` untouched (it documents the wire contract for an external Rust client and already has no legacy `src/`/`npm` references).

### Explicitly Kept

- `cmd/` and `internal/` (Go Hub, Agent, CLI, MCP, Web embed)
- `go.mod`, `go.sum`, `.goreleaser.yaml`, `.github/workflows/release.yml`
- `frontend/` (React 18 + Vite + Tailwind + xterm.js + Monaco, including `frontend/package.json` and `frontend/package-lock.json`)
- `testdata/protocol_vectors.json` (actively read by `internal/protocol/protocol_test.go`)
- `scripts/build-go.sh`, `scripts/install-gt.sh`, `scripts/install-gt.ps1`
- `docs/superpowers/`, `docs/rust-client-protocol.md`

---

## 2. File Deletions

### Tracked Files & Directories (`git rm`)

- Directories: `src/`, `config/`, `tests/`
- Root config files: `package.json`, `package-lock.json`, `tsconfig.json`, `jest.config.js`, `eslint.config.mjs`, `.prettierrc`, `.prettierignore`, `ecosystem.config.js`
- Legacy scripts: `scripts/build-gt.js`, `scripts/gt.js`, `scripts/deploy.sh`

### Local Untracked Artifacts (working tree cleanup)

- `node_modules/`
- `dist/gt.js`, `dist/src/`, `dist/config/`
- `src/shared/version.json` (removed with `src/`)

Note: `dist/frontend/`, `dist/gt`, `dist/releases/`, and `internal/web/dist/` are gitignored Go/frontend outputs; they may be regenerated during verification.

---

## 3. Code & CI Changes

### 3.1 `internal/server/download.go` and `internal/server/modules_test.go`

- Remove `DownloadHandlerOptions.ResolveGtBundlePath`, `DownloadHandler.resolveGtBundlePath`, `defaultResolveGtBundlePath`, `handleGtBundle`, and the two routes:
  - `GET /gt`
  - `GET /api/terminal/gt`
- Keep all active distribution routes and their `/api/terminal/*` aliases:
  - `GET /install.sh` / `GET /api/terminal/install`
  - `GET /install.ps1` / `GET /api/terminal/install.ps1`
  - `GET /gt/latest` / `GET /api/terminal/gt/latest`
  - `GET /gt/releases/{version}/{asset}` / `GET /api/terminal/gt/releases/{version}/{asset}`
- In `internal/server/modules_test.go`: remove `ResolveGtBundlePath` from the handler fixture and assert that `GET /gt` returns `404 Not Found`.

### 3.2 `internal/web/web.go` and `internal/web/web_test.go`

- Replace the three `"UI not built yet. Run npm run build."` responses in `internal/web/web.go` (lines 343, 368, 376) with `"UI not built yet. Run bash scripts/build-go.sh."`.
- Update the matching assertion in `internal/web/web_test.go:20`.
- Keep `p == "/gt" || strings.HasPrefix(p, "/gt/")` in `isReservedPath` so requests under `/gt` never fall back to `index.html`.

### 3.3 `scripts/install-gt.sh`

- Remove `print_node_guide()`, `install_node_bundle()`, the `GT_RUNTIME=node` case, and all Node.js fallback messages/paths.
- Rename `try_install_rust()` to `install_native_binary()`.
- Supported `GT_RUNTIME` values: `auto` (default), `go`, `rust` (`rust` kept as a compatibility alias pointing to native binary installation). Any other value exits non-zero with `Invalid GT_RUNTIME='<val>'. Expected auto, go, or rust.`
- Keep Hub-first download, GitHub Releases fallback, SHA-256 verification, atomic same-filesystem install, PATH registration, self-check (`gt -v`), and active `gt agent restart`.

### 3.4 `scripts/build-go.sh`

- Update `usage()` line for `--version` to:
  `--version <ver>   Override version (default: latest git tag, or dev)`
- Replace `resolve_version()` with:
  1. If `--version` is set, return `${VERSION_OVERRIDE#v}`.
  2. Otherwise run `git describe --tags --abbrev=0 2>/dev/null`; if non-empty, strip leading `v` and return it.
  3. Otherwise return `dev`.
- Remove all references to `package.json` and `node -p`.

### 3.5 `.github/workflows/ci.yml`

- Delete the `test-and-build` (`Legacy TS Test and Build`) job.
- Retain `go-test-linux`, `go-test-windows`, and `go-build-matrix`.

### 3.6 `.gitignore`

- Remove the obsolete `src/shared/version.json` entry.

---

## 4. Documentation Updates

### 4.1 `README.md`

Rewrite for the Go single-binary `v2.0.0` architecture:
- Overview: single `CGO_ENABLED=0` executable (`gt`) bundling Hub, reverse Agent, CLI, MCP server, and embedded React 18 SPA.
- Installation:
  - One-line installers (`install-gt.sh` / `install-gt.ps1`, via GitHub or Hub `/install.sh` / `/install.ps1`).
  - Manual archive download from `https://github.com/Tonyogo/gt-hub/releases`.
  - Building from source (`bash scripts/build-go.sh`, `--all`, `--skip-frontend`).
- Running the Hub server: `gt hub` (alias: `gt server`) with key flags (`--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`) and note about production secret validation (`NODE_ENV=production` / `GT_ENV=production`).
- CLI overview: `gt auth`, `gt config`, `gt nodes`/`gt ps`, `gt exec`, `gt cp`, `gt task`, `gt cron`, `gt forward`/`gt proxy`/`gt speedtest`, `gt version`/`gt -v`, `gt agent`, `gt mcp`.
- Release & versioning: Git tag (`vX.Y.Z`) is the single source of truth; pushing a `v*` tag triggers `.github/workflows/release.yml` (GoReleaser) to build all 6 platform archives + `SHA256SUMS.txt` and publish the GitHub Release.

### 4.2 `CLAUDE.md` (`AGENTS.md` symlink stays intact)

- Remove the "Build Commands (Legacy TypeScript, Coexisting Until Cutover)" section, Jest/esbuild/PM2/`deploy.sh`/`build-gt.js` rules, and `package.json` versioning notes.
- Keep and tighten:
  - Go single-binary build, cross-build, test, vet, and run commands.
  - Frontend dev/build commands (`npm --prefix frontend ci`, `npm --prefix frontend run dev`, `npm --prefix frontend run build`).
  - Updated High-Level Architecture mapped to `cmd/gt/` and `internal/{agent,client,config,mcp,protocol,security,server,terminal,version,web}/`, plus `frontend/`, `testdata/protocol_vectors.json`, and `scripts/`.
  - Versioning rule: Git tags (`v*`) drive both `scripts/build-go.sh` and GoReleaser.

### 4.3 `docs/mcp.md`

- Replace `"基于 Express 服务端内存直调，受 adminAuthMiddleware 保护"` with `"基于 Go Hub 服务端内存直调，受 admin 鉴权中间件保护"`.
- Remove the obsolete `node /Users/yourname/github/gt-hub/dist/gt.js mcp` Claude Desktop fallback snippet; show only `gt mcp` (or absolute path such as `/usr/local/bin/gt`).

### 4.4 `docs/protocol.md`

Update stale source-path and runtime references to match the Go implementation:
- Header note: `internal/protocol/*`, `internal/terminal/*`, `internal/agent/*`, `internal/client/*`, `internal/server/*`, `internal/security/*`, and `frontend/*`.
- `PROTOCOL_VERSION`: `internal/protocol/protocol.go`.
- WebSocket multiplexing: `internal/server/ws.go` (including `/api/terminal/agent-data-ws` if referenced alongside the existing endpoints, without redesigning protocol semantics).
- Auth/security/deflate references: `internal/security/auth.go`, `internal/protocol/ws.go`, `internal/server/proxy_routes.go`.
- Client references: replace "Node.js clients" / "Node WebSocket clients" with "CLI and Agent clients" / `internal/client/*` / `internal/agent/runner.go` / `internal/terminal/exec_bridge.go` / `internal/terminal/proxy_bridge.go`.

Note: Only code-path and runtime-label references change in `docs/protocol.md`; wire-protocol semantics stay unchanged.

---

## 5. Verification Plan

1. Verify branch is `chore/remove-legacy-node` created from `main`.
2. Run Go test suite and static analysis:
   - `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`
3. Check shell script syntax:
   - `bash -n scripts/build-go.sh scripts/install-gt.sh`
   - Exercise `scripts/install-gt.sh` argument validation (`GT_RUNTIME=node` fails cleanly; invalid value fails cleanly).
4. Verify full frontend build + 6-platform Go cross-build + checksum verification:
   - `bash scripts/build-go.sh --all --out dist/releases`
   - `(cd dist/releases && shasum -a 256 -c SHA256SUMS.txt)` (or `sha256sum -c` if available)
   - Smoke-test local host build (`bash scripts/build-go.sh --skip-frontend && ./dist/gt -v`).
5. Confirm no active references remain outside `docs/superpowers/`, `frontend/`, `node_modules/`, `dist/`, and `.git/`:
   - Grep for `build-gt`, `scripts/gt.js`, `deploy.sh`, `ecosystem.config.js`, `dist/gt.js`, `dist/src`, `src/shared/version.json`, `GT_RUNTIME=node`, `install_node_bundle`.
6. Review `git status` and `git diff --stat`.
