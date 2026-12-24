# Remove Legacy Node.js/TypeScript Code & Refresh Documentation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Remove all legacy Node.js/TypeScript Hub, Agent, CLI, test, deployment, and installer fallback code so Go + `frontend/` is the sole stack, and bring active docs and CI into alignment with the `v2.0.0` single-binary architecture.

**Architecture:** Clean up the repository in 5 focused, independently verifiable tasks on branch `chore/remove-legacy-node`: (1) remove the legacy `/gt` (`gt.js`) server endpoint and update `internal/web` build hints with Go tests, (2) update `scripts/install-gt.sh` and `scripts/build-go.sh` to pure Go + Git-tag versioning, (3) remove legacy tracked files/directories, untracked local Node artifacts, `.github/workflows/ci.yml` legacy job, and `.gitignore` entry, (4) update `README.md`, `CLAUDE.md`, `docs/mcp.md`, and `docs/protocol.md`, and (5) run final cross-platform build, checksum, test, and reference-sweep verification.

**Tech Stack:** Go (`go1.26.0`, `CGO_ENABLED=0`, `embed_web`), Bash, GitHub Actions, React 18 + Vite (`frontend/` only).

**Spec:** `docs/superpowers/specs/2026-12-24-remove-legacy-node-design.md`

## Global Constraints

- Preserve `cmd/`, `internal/`, `go.mod`, `go.sum`, `.goreleaser.yaml`, `.github/workflows/release.yml`, `frontend/` (including `frontend/package.json` and `frontend/package-lock.json`), `testdata/protocol_vectors.json`, `scripts/install-gt.ps1`, `docs/superpowers/`, and `docs/rust-client-protocol.md`.
- Always run Go tests on explicit packages: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`.
- Always build Go binaries with `CGO_ENABLED=0` and `-tags embed_web` (via `bash scripts/build-go.sh`).
- Do NOT alter wire protocol semantics in `docs/protocol.md` — only update stale source-path and runtime labels.
- Keep `AGENTS.md` as a symlink pointing to `CLAUDE.md`.
- Keep `p == "/gt" || strings.HasPrefix(p, "/gt/")` inside `internal/web/web.go` `isReservedPath` so requests under `/gt` never fall back to `index.html`.
- Keep `GT_RUNTIME=rust` as a compatibility alias pointing to native binary installation in `scripts/install-gt.sh`.
- Local build version source is Git tags (`git describe --tags --abbrev=0`, stripping leading `v`), falling back to `dev`.

## Review Focus

- `GET /gt` and `GET /api/terminal/gt` must return `404 Not Found` (not `503` and never SPA `index.html`) after removing `handleGtBundle` — pinned in Task 1 (`internal/server/modules_test.go` and existing `internal/web/web_test.go` reserved-path assertion).
- `scripts/install-gt.sh` invoked with `GT_RUNTIME=node` must exit non-zero with `Invalid GT_RUNTIME='node'. Expected auto, go, or rust.` and never attempt to download `/gt` or invoke `node` — pinned in Task 2.
- `scripts/build-go.sh` must resolve version without any root `package.json` (using `--version` when provided, else `git describe --tags --abbrev=0` without leading `v`, else `dev`) — pinned in Task 2 (tested with and without `--version`, and in a tagless temp git repo or check).
- `frontend/` build (`npm --prefix frontend run build`) must still succeed after deleting root `node_modules/`, `package.json`, `tsconfig.json`, and `.prettierrc` — pinned in Task 5 (`bash scripts/build-go.sh --all --out dist/releases`).
- `testdata/protocol_vectors.json` must remain intact so `go test ./internal/protocol` passes after deleting root `tests/` — pinned in Task 3 and Task 5.

---

### Task 1: Remove Legacy `/gt` (`gt.js`) Endpoint & Update Web Build Hints

**Files:**
- Modify: `internal/server/download.go:777-845,932-947,1045-1054`
- Modify: `internal/server/modules_test.go:386-434`
- Modify: `internal/web/web.go:340-378`
- Modify: `internal/web/web_test.go:16-22`

**Interfaces:**
- Consumes: none (first task)
- Produces:
  - `DownloadHandlerOptions` without `ResolveGtBundlePath` (only `ReleaseService` and `ResolveScriptPath`)
  - `DownloadHandler.RegisterRoutes` serving only `/install.sh`, `/install.ps1`, `/gt/latest`, `/gt/releases/{version}/{asset}` and their `/api/terminal/*` aliases
  - `internal/web` returning `"UI not built yet. Run bash scripts/build-go.sh."` on missing FS/index

- [ ] **Step 1: Update failing tests in `internal/server/modules_test.go` and `internal/web/web_test.go`**

In `internal/server/modules_test.go`:
- Remove `ResolveGtBundlePath: func() string { return "" },` from `DownloadHandlerOptions{...}`.
- Replace the `/gt` 503 assertion with checks that both `GET /gt` and `GET /api/terminal/gt` return `http.StatusNotFound`:

```go
	// Legacy /gt bundle routes are removed -> 404
	for _, legacyPath := range []string{"/gt", "/api/terminal/gt"} {
		recGt := httptest.NewRecorder()
		dlMux.ServeHTTP(recGt, httptest.NewRequest(http.MethodGet, legacyPath, nil))
		if recGt.Code != http.StatusNotFound {
			t.Fatalf("%s code = %d, want 404", legacyPath, recGt.Code)
		}
	}
```

In `internal/web/web_test.go:20`, replace `"UI not built yet. Run npm run build."` with `"UI not built yet. Run bash scripts/build-go.sh."`.

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test -count=1 ./internal/server ./internal/web`
Expected: FAIL (`unknown field ResolveGtBundlePath` or `404` vs `503`, and web hint mismatch).

- [ ] **Step 3: Remove `/gt` bundle handler in `internal/server/download.go` and update `internal/web/web.go`**

In `internal/server/download.go`:
- Remove `ResolveGtBundlePath func() string` from `DownloadHandlerOptions`.
- Remove `resolveGtBundlePath func() string` from `DownloadHandler` and its initialization in `NewDownloadHandler`.
- Remove `defaultResolveGtBundlePath()`.
- Remove `mux.HandleFunc("GET /gt", h.handleGtBundle)` and `mux.HandleFunc("GET /api/terminal/gt", h.handleGtBundle)` from `RegisterRoutes`.
- Remove `handleGtBundle`.

In `internal/web/web.go`:
- Replace all three occurrences of `"UI not built yet. Run npm run build."` (lines 343, 368, 376) with `"UI not built yet. Run bash scripts/build-go.sh."`.
- Do NOT remove `/gt` or `/gt/` from `isReservedPath`.

- [ ] **Step 4: Run Go tests & vet for touched packages**

Run: `go test -race -count=1 ./internal/server ./internal/web && go vet ./internal/server ./internal/web`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/server/download.go internal/server/modules_test.go internal/web/web.go internal/web/web_test.go
git commit -m "refactor(server): remove legacy /gt bundle endpoint and update UI build hint"
```

---

### Task 2: Switch `scripts/install-gt.sh` and `scripts/build-go.sh` to Pure Go & Git-Tag Versioning

**Files:**
- Modify: `scripts/install-gt.sh`
- Modify: `scripts/build-go.sh`

**Interfaces:**
- Consumes: none (independent shell scripts)
- Produces:
  - `scripts/install-gt.sh` supporting `GT_RUNTIME=auto|go|rust` only (native binary installation via `install_native_binary()`)
  - `scripts/build-go.sh` resolving default version via `git describe --tags --abbrev=0` (leading `v` stripped), fallback `dev`

- [ ] **Step 1: Update `scripts/install-gt.sh`**

- Delete `print_node_guide()` (lines 51-89) and `install_node_bundle()` (lines 346-397).
- Rename `try_install_rust()` (line 241) to `install_native_binary()`.
- Replace the `case "$GT_RUNTIME"` block (lines 401-431) so:
  - `auto|go|rust` calls `install_native_binary`; on failure prints an error message referencing `GT_RUNTIME=$GT_RUNTIME` and exits `1` (no Node fallback, no Hub `/gt` fallback).
  - `*` prints `Invalid GT_RUNTIME='$GT_RUNTIME'. Expected auto, go, or rust.` to stderr and exits `1`.
- Preserve Hub-first download, GitHub Releases fallback, SHA-256 verification, atomic same-filesystem install, PATH registration, self-check (`gt -v`), and active `gt agent restart`.

- [ ] **Step 2: Update `scripts/build-go.sh`**

- Update `--version` help line in `usage()` to:
  `  --version <ver>   Override version (default: latest git tag, or dev)`
- Replace `resolve_version()` so it:
  1. Returns `${VERSION_OVERRIDE#v}` when `VERSION_OVERRIDE` is non-empty.
  2. Otherwise queries `git describe --tags --abbrev=0 2>/dev/null || true`, strips leading `v`, and returns it when non-empty.
  3. Otherwise prints `dev`.
- Remove all references to `package.json` and `node -p`.

- [ ] **Step 3: Verify shell syntax and behavior**

Run:
```bash
bash -n scripts/install-gt.sh scripts/build-go.sh
GT_RUNTIME=node bash scripts/install-gt.sh 2>&1; rc=$?; echo "GT_RUNTIME=node rc=$rc"
GT_RUNTIME=invalid bash scripts/install-gt.sh 2>&1; rc=$?; echo "GT_RUNTIME=invalid rc=$rc"
bash scripts/build-go.sh --help
```
Expected:
- `bash -n` exits `0`.
- `GT_RUNTIME=node` exits non-zero with `Invalid GT_RUNTIME='node'. Expected auto, go, or rust.`
- `GT_RUNTIME=invalid` exits non-zero with `Invalid GT_RUNTIME='invalid'. Expected auto, go, or rust.`
- `--help` prints `default: latest git tag, or dev`.

Also verify `resolve_version` fallback inside a tagless directory without modifying repo tags:
```bash
(cd "$(mktemp -d)" && bash "$OLDPWD/scripts/build-go.sh" --help >/dev/null && source <(sed -n '/^resolve_version()/,/^}/p' "$OLDPWD/scripts/build-go.sh") && VERSION_OVERRIDE="" && echo "tagless=$(resolve_version)")
```
Expected: `tagless=dev`.

- [ ] **Step 4: Commit**

```bash
git add scripts/install-gt.sh scripts/build-go.sh
git commit -m "chore(scripts): drop Node fallback from install-gt.sh and use git tags in build-go.sh"
```

---

### Task 3: Remove Legacy Node.js/TS Code, Configs, Tests, CI Job & `.gitignore` Entry

**Files:**
- Delete (tracked via `git rm`): `src/`, `config/`, `tests/`, `package.json`, `package-lock.json`, `tsconfig.json`, `jest.config.js`, `eslint.config.mjs`, `.prettierrc`, `.prettierignore`, `ecosystem.config.js`, `scripts/build-gt.js`, `scripts/gt.js`, `scripts/deploy.sh`
- Delete (local untracked): `node_modules/`, `dist/gt.js`, `dist/src/`, `dist/config/`
- Modify: `.github/workflows/ci.yml`
- Modify: `.gitignore`

**Interfaces:**
- Consumes: Task 1 and Task 2 (so Go code and scripts no longer reference any deleted file)
- Produces: Clean Go + `frontend/` repository layout with CI running only Go jobs

- [ ] **Step 1: Delete tracked legacy files and directories**

```bash
git rm -r src config tests \
  package.json package-lock.json tsconfig.json jest.config.js \
  eslint.config.mjs .prettierrc .prettierignore ecosystem.config.js \
  scripts/build-gt.js scripts/gt.js scripts/deploy.sh
```

Verify kept paths still exist: `ls -d cmd internal frontend/package.json frontend/package-lock.json testdata/protocol_vectors.json scripts/build-go.sh scripts/install-gt.sh scripts/install-gt.ps1 docs/superpowers docs/rust-client-protocol.md`.

- [ ] **Step 2: Remove untracked legacy local artifacts**

```bash
rm -rf node_modules dist/gt.js dist/src dist/config
```

- [ ] **Step 3: Update `.github/workflows/ci.yml` and `.gitignore`**

- In `.github/workflows/ci.yml`: remove the entire `test-and-build:` (`Legacy TS Test and Build`) job (lines 77-109). Keep `go-test-linux`, `go-test-windows`, and `go-build-matrix`.
- In `.gitignore`: remove the `src/shared/version.json` line (line 7).

- [ ] **Step 4: Run Go test suite & vet to confirm nothing depended on deleted files**

Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`
Expected: PASS (including `internal/protocol` reading `testdata/protocol_vectors.json`).

- [ ] **Step 5: Commit**

```bash
git add .github/workflows/ci.yml .gitignore
git commit -m "chore: remove legacy Node.js/TypeScript backend, CLI, tests, and CI job"
```

---

### Task 4: Update Active Documentation (`README.md`, `CLAUDE.md`, `docs/mcp.md`, `docs/protocol.md`)

**Files:**
- Modify: `README.md`
- Modify: `CLAUDE.md` (symlink `AGENTS.md -> CLAUDE.md` stays untouched)
- Modify: `docs/mcp.md:28,60-85`
- Modify: `docs/protocol.md`

**Interfaces:**
- Consumes: Task 1, Task 2, Task 3 (accurate file paths, endpoints, scripts, and CLI behavior)
- Produces: Up-to-date docs reflecting the pure Go single-binary `v2.0.0` repository

- [ ] **Step 1: Rewrite `README.md`**

Cover:
- Project summary: single static `CGO_ENABLED=0` Go binary (`gt`) containing Hub, reverse Agent, CLI, MCP server, and embedded React 18 SPA.
- Installation:
  - macOS / Linux one-line installer (`install-gt.sh` from GitHub or `http://<hub-host>:8000/install.sh`, with `GT_VERSION` / `GT_INSTALL_DIR` notes).
  - Windows PowerShell installer (`install-gt.ps1` from GitHub or `http://<hub-host>:8000/install.ps1`).
  - Manual download from `https://github.com/Tonyogo/gt-hub/releases`.
  - Build from source (`bash scripts/build-go.sh`, `--all`, `--skip-frontend`).
- Running the Hub server: `gt hub` (alias: `gt server`) flags (`--host`, `--port`, `--key`, `--no-ui`, `--log-level`, `--time-zone`) and production secret validation (`NODE_ENV=production` / `GT_ENV=production`).
- CLI overview matching `cmd/gt/main.go`: `auth`, `config`, `nodes`/`ps`, `exec`, `cp`, `task`, `cron`, `forward`/`proxy`/`speedtest`, `version`/`-v`, `agent`, `mcp`.
- Release & versioning: Git tag `vX.Y.Z` as single source of truth; pushing `v*` triggers `.github/workflows/release.yml` (GoReleaser) to publish 6 platform archives + `SHA256SUMS.txt`.

- [ ] **Step 2: Rewrite `CLAUDE.md`**

- Remove legacy TypeScript build/test/deploy/Jest/esbuild/`package.json` sections completely.
- Keep and refine:
  - Build commands (`bash scripts/build-go.sh`, `--all`, `--skip-frontend`, `--version`).
  - Test & vet command (`go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`).
  - Frontend dev/build commands (`npm --prefix frontend ci`, `npm --prefix frontend run dev`, `npm --prefix frontend run build`).
  - High-level architecture mapped to `cmd/gt/`, `internal/{agent,client,config,mcp,protocol,security,server,terminal,version,web}/`, `frontend/`, `testdata/protocol_vectors.json`, `scripts/`, `.goreleaser.yaml`, `.github/workflows/`.
  - Versioning rule: Git tags (`v*`) drive both `scripts/build-go.sh` and GoReleaser.
- Verify `AGENTS.md` is still a symlink to `CLAUDE.md` (`ls -la AGENTS.md`).

- [ ] **Step 3: Update `docs/mcp.md`**

- Line 28: replace `基于 Express 服务端内存直调，受 \`adminAuthMiddleware\` 保护` with `基于 Go Hub 服务端内存直调，受 admin 鉴权中间件保护`.
- Lines 76-83: remove the `node` / `dist/gt.js` Claude Desktop fallback snippet; keep only the absolute-path hint (e.g., `/usr/local/bin/gt`).

- [ ] **Step 4: Update stale source-path and runtime labels in `docs/protocol.md`**

Replace only code-path and runtime labels (do NOT change wire semantics):
- Line 3: `src/shared/protocol/*`, `src/terminal/*`, `src/agent/*`, `src/client/*`, and `frontend/*` -> `internal/protocol/*`, `internal/terminal/*`, `internal/agent/*`, `internal/client/*`, `internal/server/*`, `internal/security/*`, and `frontend/*`.
- Line 11: `src/shared/protocol/events.ts` -> `internal/protocol/protocol.go`.
- Line 23: `src/terminal/routes/terminalWs.ts` -> `internal/server/ws.go`.
- Line 34: `src/shared/protocol/wsOptions.ts` -> `internal/protocol/ws.go` (and note `sendWsSafe` -> `protocol.Conn`).
- Line 42: `All Node.js clients` -> `CLI and Agent clients`; `src/shared/utils/security.ts` -> `internal/security/auth.go` (`SafeCompareSecret`).
- Line 43: `Node WebSocket clients (daemon.ts, exec.ts, interactiveExec.ts, proxy.ts, ...)` -> `Go WebSocket clients (internal/agent/runner.go, internal/client/exec.go, internal/client/proxy.go)`; remove `NativeWebSocketAdapter` (`src/shared/utils/wsAdapter.ts`) wording or replace with a concise note that Go clients send `x-admin-key` via HTTP Upgrade header and only browser `WebSocket` clients use `?x-admin-key=` / `?ticket=`.
- Line 44: `src/terminal/routes/proxyRoutes.ts` -> `internal/server/proxy_routes.go`.
- Line 45: note `RedactWSURLSecrets` in `internal/server/ws.go`.
- Line 53: `daemon.ts` -> `internal/agent/runner.go`.
- Line 61: `negotiateProtocolCapabilities` in `src/shared/protocol/binaryProtocol.ts` -> `NegotiateCapabilities` in `internal/protocol/protocol.go`.
- Line 63: `terminalHostManager.registerAgent(...)` -> `HostManager` (`internal/terminal/host_manager.go`).
- Line 81: `src/agent/daemon.ts` -> `internal/agent/runner.go`.
- Line 104: `terminalExecBridge.ts` -> `internal/terminal/exec_bridge.go`.
- Line 124-130: reword "In Node `ws` v8+..." to describe standard WebSocket text (`0x1`) vs binary (`0x2`) frame opcode discrimination (`coder/websocket` `MessageText` vs `MessageBinary` in Go).
- Line 132: `src/shared/protocol/binaryProtocol.ts` -> `internal/protocol/protocol.go`.
- Line 174: `TerminalExecBridge` -> `internal/terminal/exec_bridge.go`.
- Line 175: `terminalProxyBridge.ts` -> `internal/terminal/proxy_bridge.go`.
- Line 226: `exec.ts` / `interactiveExec.ts` -> `internal/client/exec.go` (`RunStreamExec`, `RunInteractiveExec`).
- Line 246: `terminalProxyBridge.ts` -> `internal/terminal/proxy_bridge.go`.
- Line 262-265: update file references (`internal/agent/runner.go`, `internal/server/ws.go`, `internal/client/exec.go`, `internal/client/proxy.go`).
- Line 278: `src/client/utils/terminalUI.ts` -> `internal/client/helpers.go` (`ResolveHost` / HTTP helper).
- Line 280: `src/client/commands/cp.ts` & `src/client/commands/proxy.ts` -> `internal/client/cp.go` & `internal/client/proxy.go`.

- [ ] **Step 5: Commit**

```bash
git add README.md CLAUDE.md docs/mcp.md docs/protocol.md
git commit -m "docs: update README, CLAUDE.md, mcp.md, and protocol.md for Go v2 architecture"
```

---

### Task 5: End-to-End Verification & Reference Sweep

**Files:**
- None (verification only; fix anything discovered before claiming completion)

**Interfaces:**
- Consumes: Tasks 1–4
- Produces: Verified build, test, checksum, and reference-clean branch ready for PR/merge

- [ ] **Step 1: Full Go test suite and vet**

Run: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`
Expected: PASS

- [ ] **Step 2: Frontend build + 6-platform Go cross-build + SHA-256 verification**

Run:
```bash
bash scripts/build-go.sh --all --out dist/releases
if command -v sha256sum >/dev/null 2>&1; then
  (cd dist/releases && sha256sum -c SHA256SUMS.txt)
else
  (cd dist/releases && shasum -a 256 -c SHA256SUMS.txt)
fi
```
Expected: All 6 archives built cleanly with embedded frontend (`-tags embed_web`), version resolved from Git tag `2.0.0`, and all checksums `OK`.

- [ ] **Step 3: Local host binary smoke check**

Run:
```bash
bash scripts/build-go.sh --skip-frontend
./dist/gt -v
```
Expected: Exits `0` and prints `gt version 2.0.0 (...)`.

- [ ] **Step 4: Sweep for leftover legacy references**

Run:
```bash
grep -rnE "build-gt|scripts/gt\.js|deploy\.sh|ecosystem\.config\.js|dist/gt\.js|dist/src|src/shared/version\.json|GT_RUNTIME=node|install_node_bundle" \
  . --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=dist --exclude-dir=docs/superpowers --exclude-dir=internal/web/dist || true
```
Expected: Zero matches. Also run:
```bash
git status
git diff --stat main...HEAD
```
Expected: Clean working tree with only the intended deletions/updates on `chore/remove-legacy-node`.
