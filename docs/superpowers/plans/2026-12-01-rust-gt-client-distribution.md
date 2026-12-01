# Rust `gt` Client Distribution & Cross-Platform Installer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace `gt-hub`'s Node-dependent, dead-fallback `gt` CLI installer with a cached Hub release proxy serving `Tonyogo/gt-client` Rust binaries, cross-platform `install.sh` / `install.ps1` installers with Node fallback, updated Web UI onboarding commands, and a Rust-first `deploy.yml` pipeline.

**Architecture:** `gt-hub` acts as a zero-compile caching proxy (`gtReleaseService`) in front of `Tonyogo/gt-client` GitHub Releases (supporting pinned offline directories and single-flight SHA-256 verified downloads), exposed via `/gt/latest`, `/gt/releases/:version/:asset`, `/install.sh`, and `/install.ps1` while keeping legacy `/gt` compatible. `install-gt.sh` and `install-gt.ps1` verify SHA-256 checksums, perform atomic binary replacement, migrate running Node `gt agent` daemons seamlessly via shared `~/.gt/` state, and pair with updated Web UI instructions and a 3-tier CI deploy acquisition flow.

**Tech Stack:** Node.js 20, TypeScript, Express, Jest + Supertest (`--detectOpenHandles --forceExit`), Bash (`install-gt.sh`), PowerShell (`install-gt.ps1`), React 18 (`TerminalHostSelector.tsx`), GitHub Actions YAML.

**Spec:** `docs/superpowers/specs/2026-12-01-rust-gt-client-distribution-design.md`

## Global Constraints

- Two repos stay decoupled: `gt-hub` does not compile Rust; binaries originate from `Tonyogo/gt-client` GitHub Releases or pre-populated `GT_CLIENT_CACHE_DIR` (`<cwd>/data/gt-releases`, listed in `.gitignore`).
- Supported platforms: `linux-x64`, `linux-arm64`, `darwin-arm64`, `darwin-x64`, `win32-x64`.
- Release version whitelist: `'latest'` or `/^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/`; asset whitelist: `'SHA256SUMS.txt'` or `/^gt-\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?-(linux-x64|linux-arm64|darwin-arm64|darwin-x64|win32-x64)\.(tar\.gz|zip)$/`.
- Zero breaking changes to `~/.gt/` state (`config.json`, `agent.json`, `agent.log`, `cron.json`), `Status     : Running` daemon detection, or `PROTOCOL_VERSION = 2`.
- Keep `/gt` and `/api/terminal/gt` serving `dist/gt.js` for legacy compatibility, never leaking repo-only `scripts/gt.js`.
- Targeted Jest execution during development: always run `npm test -- tests/<file>.test.ts` (never raw `jest` without `--detectOpenHandles --forceExit`).

## Review Focus

1. **Malicious upstream redirect or path traversal on release download**: Requesting `version="../etc"`, `asset="../../secret"`, or encountering an upstream redirect outside `github.com` / `*.githubusercontent.com` must fail cleanly (`400`/`502`), never touch paths outside `cacheDir`, and strip `GT_GITHUB_TOKEN` when redirecting to CDN — pinned in Task 1 (`tests/gtReleaseService.test.ts`).
2. **Corrupted or missing `SHA256SUMS.txt` entry poisoning disk cache**: Any SHA-256 mismatch or missing asset checksum entry must unlink the `.tmp` download, leave no cached archive on disk, and return `502` — pinned in Task 1 (`tests/gtReleaseService.test.ts`).
3. **Header injection via `X-Forwarded-Prefix` or `X-Forwarded-Host` in dynamic `/install.sh` and `/install.ps1`**: Payloads containing quotes, `$()`, `;`, `..`, or spaces must be sanitized/dropped — pinned in Task 2 (`tests/gtInstallEndpoints.test.ts` and `tests/gtReleaseService.test.ts`).
4. **Upgrading running `gt agent` without `ETXTBSY` and preserving daemon continuity**: Running `install-gt.sh` when an existing `gt` binary reports `Status     : Running` must stage inside the target directory, atomically `mv -f`, and run `gt agent restart` — pinned in Task 3 (`tests/gtInstallEndpoints.test.ts`).
5. **Deploying when Hub lacks `/gt/latest` or external network fails**: `deploy.yml` must fall through Hub → GitHub Release → local `npm run build:gt` (`./gt.cjs`) without failing early — pinned in Task 5 (`tests/deployPipeline.test.ts`).

---

## File Map

| File | Action | Responsibility |
| --- | --- | --- |
| `.gitignore` | Modify | Ignore runtime `data/gt-releases/` cache directory |
| `src/server/modules/download/gtReleaseService.ts` | Create | Whitelist validation, `latest` TTL + offline dir resolution, single-flight GitHub proxy, SHA-256 verified atomic cache |
| `src/server/modules/download/downloadRoutes.ts` | Modify | Register `/install.ps1`, `/gt/latest`, `/gt/releases/:version/:asset` (plus `/api/terminal/*` aliases) |
| `src/server/modules/download/downloadController.ts` | Modify | Add `X-Forwarded-Prefix` support, PS1/manifest/release handlers, remove `scripts/gt.js` leak in `getGtBundle` |
| `src/server/modules/static/staticMiddleware.ts` | Modify | Bypass `/install.ps1`, `/api/terminal/install.ps1`, and `/gt/` before static & SPA fallback |
| `scripts/install-gt.sh` | Modify | Rewrite for Rust-first multi-arch install, Hub-first + GitHub fallback, SHA-256 check, atomic same-dir replace, Node >= 18 fallback |
| `scripts/install-gt.ps1` | Create | Windows PowerShell installer with SHA-256 check, running `gt.exe` stop-replace-start, and User `PATH` setup |
| `frontend/src/components/terminal/TerminalHostSelector.tsx` | Modify | Add OS toggle (`install.sh` / `install.ps1`) and fix `agentCommand` to `gt agent name "my-server" && gt agent start` |
| `frontend/src/i18n/locales/en.ts` & `zh.ts` | Modify | Update `installRequirements` and `addNodeTip` for zero-dep multi-OS binaries and `gt agent name` |
| `.github/workflows/deploy.yml` | Modify | 3-tier `Acquire gt CLI` (Hub Rust → GitHub Release → local `gt.cjs` fallback) & unified exec dispatch |
| `tests/gtReleaseService.test.ts` | Create | Unit + HTTP integration tests for `gtReleaseService`, download routes, prefix sanitization, and `/gt` 503 safety |
| `tests/gtInstallEndpoints.test.ts` | Modify | Extend with `bash -n` + sandbox `install-gt.sh` execution, `/install.ps1` injection, `X-Forwarded-Prefix`, and Node fallback guard tests |
| `tests/terminalHostSelector.test.ts` | Modify | Assert OS command toggle, `gt agent name "my-server"`, `gt agent start`, and zero legacy `gt run` / `Node.js 18+` text |
| `tests/deployPipeline.test.ts` | Modify | Assert 3-tier Rust-first + `gt.cjs` fallback contract in `.github/workflows/deploy.yml` |

---

### Task 1: `gtReleaseService` Proxy, Cache, Offline Fallback & SHA-256 Verification

**Files:**
- Create: `src/server/modules/download/gtReleaseService.ts`
- Modify: `.gitignore:1-10`
- Test: `tests/gtReleaseService.test.ts`

**Interfaces:**
- Consumes: Node built-ins (`fs`, `path`, `crypto`, `stream/promises`, global `fetch`).
- Produces in `src/server/modules/download/gtReleaseService.ts`:
  - `export const SUPPORTED_RELEASE_PLATFORMS = ['linux-x64', 'linux-arm64', 'darwin-arm64', 'darwin-x64', 'win32-x64'] as const;`
  - `export interface GtReleaseManifest { repo: string; tag: string; version: string; platforms: readonly string[]; cached: string[]; }`
  - `export interface GtReleaseServiceOptions { repo?: string; pinnedVersion?: string; cacheDir?: string; manifestTtlMs?: number; githubToken?: string; fetchImpl?: typeof fetch; }`
  - `export class GtReleaseError extends Error { readonly statusCode: number; }`
  - `export class GtReleaseService`:
    - `constructor(options?: GtReleaseServiceOptions)`
    - `getRepo(): string`
    - `getConfiguredVersion(): string`
    - `resolveLatestManifest(): Promise<GtReleaseManifest>`
    - `ensureReleaseAsset(versionParam: string, assetParam: string): Promise<{ filePath: string; tag: string; asset: string; contentType: string; immutable: boolean }>`
    - `clearMemoryCache(): void`
  - `export function validateClientRepo(raw?: string): string`
  - `export function validateReleaseVersion(raw: string): string`
  - `export function validateReleaseAsset(raw: string, expectedTag?: string): string`
  - `export function isAllowedUpstreamUrl(rawUrl: string): boolean`
  - `export function parseChecksumForAsset(sumsContent: string, asset: string): string | null`
  - `export const gtReleaseService: GtReleaseService`

- [ ] **Step 1: Write failing unit tests for `gtReleaseService` validation, offline fallback, single-flight proxy, redirect safety, and SHA-256 rejection**

Create `tests/gtReleaseService.test.ts` with the unit suite covering:
1. `validateClientRepo` accepts `Tonyogo/gt-client` and falls back/rejects malformed specs (`../evil`, spaces, missing slash).
2. `validateReleaseVersion` accepts `'latest'` and `'v0.1.0'`, rejects `'../etc'`, `'v1.0.0/../../x'`, `'main'`.
3. `validateReleaseAsset` accepts `'SHA256SUMS.txt'` and `'gt-0.1.0-linux-x64.tar.gz'`, rejects `'../passwd'`, `'gt-0.1.0-linux-x64.tar.gz?x=1'`, version mismatch against `v0.1.0` (`gt-0.2.0-linux-x64.tar.gz`), and unknown extensions.
4. `isAllowedUpstreamUrl` allows `https://github.com/...`, `https://objects.githubusercontent.com/...`, `https://release-assets.githubusercontent.com/...`, rejects `http://` and non-GitHub hosts (`https://evil.com/...`, `http://169.254.169.254/...`).
5. `resolveLatestManifest`:
   - Returns pinned version immediately with zero `fetch` calls when `pinnedVersion: 'v0.1.0'`.
   - Parses GitHub `302` `Location` header `.../releases/tag/v0.2.0`, caches for `manifestTtlMs`, and falls back to REST API `json.tag_name` if redirect fails.
   - Falls back to highest semver cached tag (`v0.1.5` > `v0.1.0`) containing valid archive in `cacheDir` when upstream `fetch` throws (offline mode).
6. `ensureReleaseAsset`:
   - Serves pre-populated file directly from `cacheDir/v0.1.0/gt-0.1.0-linux-x64.tar.gz` without calling `fetch`.
   - Deduplicates 5 concurrent requests for the same uncached `v0.1.0/gt-0.1.0-linux-x64.tar.gz` into a single archive fetch + single `SHA256SUMS.txt` fetch, verifying SHA-256 and writing atomically.
   - Strips `Authorization` header when following redirect from `github.com` to `objects.githubusercontent.com`, and rejects redirects to disallowed hosts (`https://evil.com`) with `GtReleaseError(502)`.
   - Rejects corrupted archive (SHA-256 mismatch) or missing entry in `SHA256SUMS.txt` with `GtReleaseError(502)`, leaving zero `.tmp` or archive files in `cacheDir/v0.1.0/`.

- [ ] **Step 2: Run test to verify it fails**

Run: `npm test -- tests/gtReleaseService.test.ts`
Expected: FAIL with `Cannot find module '../src/server/modules/download/gtReleaseService'`.

- [ ] **Step 3: Implement `src/server/modules/download/gtReleaseService.ts` and ignore `data/gt-releases/` in `.gitignore`**

1. Append `data/gt-releases/` to `.gitignore`.
2. Implement `src/server/modules/download/gtReleaseService.ts`:
   - Enforce `MAX_ASSET_BYTES = 100 * 1024 * 1024`, `UPSTREAM_TIMEOUT_MS = 60000`, `MAX_REDIRECTS = 5`, `DEFAULT_MANIFEST_TTL_MS = 300000`.
   - Manual redirect loop (`redirect: 'manual'`): check `isAllowedUpstreamUrl(nextUrl)` at each hop; strip `Authorization` header whenever target host !== `github.com` and !== `api.github.com`.
   - `ensureReleaseAsset` validates inputs, resolves `versionParam === 'latest'` via `resolveLatestManifest()`, computes `path.resolve` containment against `cacheDir`, serves existing valid file immediately, or coalesces concurrent downloads via `inFlightDownloads` Map (`tag/asset`).
   - For `.tar.gz`/`.zip` assets, fetch/ensure `SHA256SUMS.txt` first, parse expected hex digest (`parseChecksumForAsset`), stream upstream body to `${filePath}.${pid}.${rand}.tmp` tracking byte count (`<= MAX_ASSET_BYTES`) and SHA-256 hash; on mismatch or stream error unlink `.tmp` and throw `new GtReleaseError(..., 502)`; on success atomically `fs.promises.rename(tmpPath, filePath)`.

- [ ] **Step 4: Run test to verify it passes**

Run: `npm test -- tests/gtReleaseService.test.ts`
Expected: PASS (all unit tests green).

- [ ] **Step 5: Commit**

```bash
git add .gitignore src/server/modules/download/gtReleaseService.ts tests/gtReleaseService.test.ts
git commit -m "feat(download): add GtReleaseService with GitHub proxy cache, offline fallback, and SHA-256 verification"
```

---

### Task 2: Download Routes, Subpath-Aware `DownloadController`, `/install.ps1` & `staticMiddleware` Bypass

**Files:**
- Modify: `src/server/modules/download/downloadRoutes.ts:1-10`
- Modify: `src/server/modules/download/downloadController.ts:1-131`
- Modify: `src/server/modules/static/staticMiddleware.ts:300-358`
- Modify: `tests/gtReleaseService.test.ts` (add Express/Supertest endpoint integration suite)
- Modify: `tests/gtInstallEndpoints.test.ts`

**Interfaces:**
- Consumes: `gtReleaseService`, `GtReleaseError` from `./gtReleaseService`.
- Produces:
  - Routes in `downloadRoutes.ts`:
    - `GET /install.sh`, `GET /api/terminal/install` → `DownloadController.getInstallScript`
    - `GET /install.ps1`, `GET /api/terminal/install.ps1` → `DownloadController.getInstallPowerShellScript`
    - `GET /gt/latest`, `GET /api/terminal/gt/latest` → `DownloadController.getLatestManifest`
    - `GET /gt/releases/:version/:asset`, `GET /api/terminal/gt/releases/:version/:asset` → `DownloadController.getReleaseAsset`
    - `GET /gt`, `GET /api/terminal/gt` → `DownloadController.getGtBundle`
  - Exports in `downloadController.ts`:
    - `export function sanitizePrefix(raw?: string): string`
    - `export function resolveHubPublicUrl(req: Request): { hubUrl: string; isPinned: boolean }`
    - `export function createDownloadController(deps?: { releaseService?: GtReleaseService; resolveScriptPath?: (filename: string) => string | null; resolveGtBundlePath?: () => string | null }): { getInstallScript; getInstallPowerShellScript; getLatestManifest; getReleaseAsset; getGtBundle }`
    - `export const DownloadController` (backed by `createDownloadController()`)

- [ ] **Step 1: Add failing HTTP integration tests in `tests/gtReleaseService.test.ts` and `tests/gtInstallEndpoints.test.ts`**

Add assertions covering:
1. `GET /gt/latest` and `GET /api/terminal/gt/latest` return `200` JSON with `Cache-Control: no-store` and expected manifest shape `{ repo, tag, version, platforms, cached }`.
2. `GET /gt/releases/v0.1.0/gt-0.1.0-linux-x64.tar.gz` and `/api/terminal/gt/releases/latest/SHA256SUMS.txt` serve files with proper `Content-Type` and `Cache-Control` (`public, max-age=31536000, immutable` vs `no-cache`), and reject traversal (`%2e%2e`) or bad assets with `400`.
3. `GET /gt` returns `503` error message when `dist/gt.js` is missing instead of serving `scripts/gt.js`.
4. `GET /install.ps1` and `GET /api/terminal/install.ps1` return `200` with `text/plain` / PowerShell content-type, injecting `$InjectedHubUrl`, `$InjectedGtRepo`, `$InjectedGtVersion`, and escaping/neutralizing malicious `X-Forwarded-Prefix` / `X-Forwarded-Host` (e.g., `X-Forwarded-Prefix: /gt-hub/` injects `https://terminal.example.com/gt-hub`, while `/evil'; rm -rf /` is dropped).
5. `GET /install.sh` honors valid `X-Forwarded-Prefix: /gt-hub` and ignores malicious `X-Forwarded-Prefix: /bad$(id)`.
6. `staticMiddleware` does not swallow `/install.ps1` or `/gt/latest` into `index.html`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `npm test -- tests/gtReleaseService.test.ts tests/gtInstallEndpoints.test.ts`
Expected: FAIL (missing `/gt/latest`, `/gt/releases/...`, `/install.ps1` routes, missing `X-Forwarded-Prefix` support, and `/gt` missing-bundle behavior).

- [ ] **Step 3: Update `downloadRoutes.ts`, `downloadController.ts`, and `staticMiddleware.ts`**

1. In `src/server/modules/download/downloadRoutes.ts`: mount `/install.ps1`, `/api/terminal/install.ps1`, `/gt/latest`, `/api/terminal/gt/latest`, `/gt/releases/:version/:asset`, `/api/terminal/gt/releases/:version/:asset`.
2. In `src/server/modules/download/downloadController.ts`:
   - Add `sanitizePrefix(raw?: string): string` accepting only safe URL path segments (`/^[a-zA-Z0-9._~/-]+$/`, no `..`, stripping trailing slashes; invalid returns `''`).
   - Refactor `resolveHubPublicUrl(req)` (allow `GT_PUBLIC_URL` including subpath with trailing slash stripped; otherwise `${proto}://${host}${prefix}` and set `Cache-Control: no-store`).
   - Update `getInstallScript` to inject `INJECTED_HUB_URL`, `INJECTED_GT_REPO`, `INJECTED_GT_VERSION`.
   - Add `getInstallPowerShellScript` reading `install-gt.ps1` and injecting `$InjectedHubUrl`, `$InjectedGtRepo`, `$InjectedGtVersion` using single-quoted escaping (`val.replace(/'/g, "''")`).
   - Add `getLatestManifest` and `getReleaseAsset` delegating to `gtReleaseService` (can take optional service param or default `gtReleaseService` for clean testing) and mapping `GtReleaseError` status codes.
   - Update `getGtBundle`: resolve ONLY `dist/gt.js` (remove `scripts/gt.js` candidates); return `503` with `'gt.js bundle is not built yet. Run npm run build:gt or use /install.sh for native binaries.'` when missing.
3. In `src/server/modules/static/staticMiddleware.ts`: add `req.path === '/install.ps1'`, `req.path === '/api/terminal/install.ps1'`, `req.path.startsWith('/gt/')`, and `req.path.startsWith('/api/terminal/gt/')` to both static bypass guards (lines 302-309 and 348-357).

- [ ] **Step 4: Run tests to verify they pass**

Run: `npm test -- tests/gtReleaseService.test.ts tests/gtInstallEndpoints.test.ts tests/staticMiddlewareCompression.test.ts`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add src/server/modules/download/downloadRoutes.ts src/server/modules/download/downloadController.ts src/server/modules/static/staticMiddleware.ts tests/gtReleaseService.test.ts tests/gtInstallEndpoints.test.ts
git commit -m "feat(download): wire Rust release endpoints, install.ps1, subpath injection, and static bypass"
```

---

### Task 3: Cross-Platform Installers (`scripts/install-gt.sh` & `scripts/install-gt.ps1`)

**Files:**
- Modify: `scripts/install-gt.sh` (full rewrite preserving banner & injection hooks)
- Create: `scripts/install-gt.ps1`
- Modify: `tests/gtInstallEndpoints.test.ts`

**Interfaces:**
- Consumes: Hub endpoints `/gt/latest`, `/gt/releases/:version/:asset`, `/gt`, and GitHub Releases fallback `Tonyogo/gt-client`.
- Produces:
  - `scripts/install-gt.sh` (executable `0755`) honoring `INJECTED_HUB_URL`, `INJECTED_GT_REPO`, `INJECTED_GT_VERSION`, plus env overrides `GT_RUNTIME`, `GT_VERSION`, `GT_REPO`, `GT_INSTALL_DIR`, `GT_DOWNLOAD_URL`, `GT_SERVER_URL`, `GT_SHA256`.
  - `scripts/install-gt.ps1` honoring `$InjectedHubUrl`, `$InjectedGtRepo`, `$InjectedGtVersion`, plus `$env:GT_VERSION`, `$env:GT_REPO`, `$env:GT_INSTALL_DIR`, `$env:GT_DOWNLOAD_URL`, `$env:GT_SERVER_URL`, `$env:GT_SHA256`.

- [ ] **Step 1: Add failing installer behavioral & contract tests in `tests/gtInstallEndpoints.test.ts`**

Update the old `Node.js >= 18` top-level assertion and add tests that:
1. Run `bash -n scripts/install-gt.sh` (zero syntax errors) and assert `set -euo pipefail`, `INJECTED_GT_REPO=`, `INJECTED_GT_VERSION=`, zero `raw.githubusercontent.com/Tonyogo/gt-hub/main/dist/gt.js`, and presence of Node fallback `node >= 18` check (`[ "$NODE_MAJOR" -lt 18 ]`, `brew install node@20`, `nodesource`).
2. Sandbox-execute `scripts/install-gt.sh` with a mock `curl` (serving mock `gt-0.1.0-<platform>.tar.gz` + real SHA-256 `SHA256SUMS.txt` from a temp local directory), custom `GT_INSTALL_DIR`, and a pre-existing fake `gt` binary whose `gt agent status` prints `Status     : Running` (recording calls to `agent restart` in a marker file), verifying:
   - Succeeds even with zero `node` on `PATH`!
   - Installs extracted binary atomically to `$GT_INSTALL_DIR/gt` with `0755` permissions and leaves zero `.tmp` files behind.
   - Triggers `gt agent restart` on upgrade.
   - Fails cleanly without overwriting `$GT_INSTALL_DIR/gt` when `SHA256SUMS.txt` digest mismatches.
3. Sandbox-execute `scripts/install-gt.sh` with `GT_RUNTIME=node` without `node` on `PATH`, verifying it cleanly exits non-zero with the Node 18+ install guide; and with a mock `node v20.11.0` + mock `curl` serving `/gt` bundle, verifying it installs the Node bundle.
4. Assert `scripts/install-gt.ps1` contains `$InjectedHubUrl`, `$InjectedGtRepo`, `$InjectedGtVersion`, `Get-FileHash -Algorithm SHA256`, `Expand-Archive`, running `gt.exe` `agent stop` / `agent start` lock-safe replacement, and User `PATH` registration.

- [ ] **Step 2: Run test to verify it fails**

Run: `npm test -- tests/gtInstallEndpoints.test.ts`
Expected: FAIL (existing `install-gt.sh` fails without `node` in `PATH` and lacks Rust archive / SHA-256 / `install-gt.ps1` support).

- [ ] **Step 3: Implement `scripts/install-gt.sh` and `scripts/install-gt.ps1`**

1. Rewrite `scripts/install-gt.sh` (`chmod +x`):
   - `set -euo pipefail`, preserve header comment `# Gemini Terminal (gt) CLI One-Line Installer` and `INJECTED_HUB_URL="${INJECTED_HUB_URL:-}"`, add `INJECTED_GT_REPO="${INJECTED_GT_REPO:-Tonyogo/gt-client}"`, `INJECTED_GT_VERSION="${INJECTED_GT_VERSION:-latest}"`.
   - Implement OS/Arch detection (`linux-x64`, `linux-arm64`, `darwin-arm64`, `darwin-x64`, including macOS Rosetta `sysctl -n sysctl.proc_translated` native arm64 detection).
   - Resolve runtime (`GT_RUNTIME="${GT_RUNTIME:-auto}"`): default Rust when platform supported; if unsupported and `auto`, fall back to Node (running `print_node_guide` if `node < 18` or missing, downloading `${HUB_URL}/gt`).
   - Implement `GT_DOWNLOAD_URL` override (if ending in `.tar.gz`/`.tgz` extract `gt` from archive; otherwise install directly as executable, verifying `GT_SHA256` if set), Hub-first (`/gt/latest`, `/gt/releases/${TAG}/...`) + GitHub Release fallback downloads, mandatory SHA-256 verification (`sha256sum` / `shasum -a 256` / `openssl dgst -sha256`), `"$TMP_DIR/gt" -v` smoke check, target dir selection (`GT_INSTALL_DIR` → `/usr/local/bin` → `$HOME/.local/bin`, dropping dead `SUDO_USER` branch), same-directory staging (`install -m 0755` to `.gt.tmp.$$` + `mv -f`), prepended `PATH` profile injection + shadow check, running agent restart (`Status     : Running` → `agent restart`), and accurate Quickstart (`gt auth login`, `gt agent name`, `gt agent start`, `gt nodes`, `gt exec`).
2. Create `scripts/install-gt.ps1` implementing TLS 1.2 setup, x64 (`win32-x64`) check, Hub-first + GitHub fallback, `Get-FileHash -Algorithm SHA256`, `Expand-Archive`, `-v` smoke test, running `gt.exe` `agent stop` → `Move-Item -Force` → `agent start`, `%LOCALAPPDATA%\gt\bin` default dir, User `PATH` deduplicated update, and Quickstart.

- [ ] **Step 4: Run test to verify it passes**

Run: `npm test -- tests/gtInstallEndpoints.test.ts`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add scripts/install-gt.sh scripts/install-gt.ps1 tests/gtInstallEndpoints.test.ts
git commit -m "feat(cli): upgrade install.sh for Rust gt binaries with SHA-256 & atomic install and add install.ps1"
```

---

### Task 4: Web UI Add Node Modal & i18n Updates

**Files:**
- Modify: `frontend/src/components/terminal/TerminalHostSelector.tsx:325-336, 682-762`
- Modify: `frontend/src/i18n/locales/en.ts:82-116`
- Modify: `frontend/src/i18n/locales/zh.ts:84-118`
- Modify: `tests/terminalHostSelector.test.ts:14-18, 72-101`

**Interfaces:**
- Consumes: `/install.sh` and `/install.ps1` Hub endpoints; `gt login`, `gt agent name`, `gt agent start` CLI commands.
- Produces: Updated Add Node modal UI with OS switcher (`unix` | `windows`) and valid CLI commands.

- [ ] **Step 1: Update `tests/terminalHostSelector.test.ts` with failing assertions for new onboarding commands and OS toggle**

Assert:
1. `TerminalHostSelector.tsx` contains `gt agent name "my-server"` and `gt agent start`, and does NOT contain `gt run` or `--name="my-server"`.
2. `TerminalHostSelector.tsx` provides OS toggle supporting both `/install.sh` and `/install.ps1` (`irm `).
3. `en.ts` and `zh.ts` `webTerminal.hostSelector.installRequirements` and `addNodeTip` do NOT mention `Node.js 18+` or `--name`, and mention `gt agent name`.

- [ ] **Step 2: Run test to verify it fails**

Run: `npm test -- tests/terminalHostSelector.test.ts`
Expected: FAIL (existing code still uses `gt run -d --name="my-server"`, single `/install.sh`, and `Node.js 18+` strings).

- [ ] **Step 3: Update `TerminalHostSelector.tsx`, `en.ts`, and `zh.ts`**

1. In `frontend/src/components/terminal/TerminalHostSelector.tsx`:
   - Add `const [installPlatform, setInstallPlatform] = useState<'unix' | 'windows'>('unix');`
   - Update `installCommand` memo to return `curl -fsSL "${origin}/install.sh" | bash` for `'unix'` and `irm "${origin}/install.ps1" | iex` for `'windows'`.
   - Update `agentCommand` memo to `gt login "${origin}" "${effectiveKey}" && gt agent name "my-server" && gt agent start`.
   - Render compact `Linux / macOS` | `Windows` toggle pills next to Step 1 header using existing Obsidian Azure control tokens (`bg-[var(--bg-control)]`, active `bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]`).
2. In `frontend/src/i18n/locales/zh.ts` and `en.ts`:
   - Update `installRequirements` to `'零依赖单二进制，支持 Linux & macOS (x64/arm64) 与 Windows (x64)'` / `'Zero-dependency native binary for Linux, macOS & Windows'`.
   - Update `addNodeTip` to explain `gt agent name "my-server"` persistent host naming without `--name` flag.

- [ ] **Step 4: Run tests and frontend typecheck/build**

Run: `npm test -- tests/terminalHostSelector.test.ts tests/enterpriseThemeSystem.test.ts && npm --prefix frontend run build`
Expected: PASS, frontend build exits `0`.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/components/terminal/TerminalHostSelector.tsx frontend/src/i18n/locales/en.ts frontend/src/i18n/locales/zh.ts tests/terminalHostSelector.test.ts
git commit -m "fix(ui): update Add Node onboarding to Rust gt commands and add Windows installer toggle"
```

---

### Task 5: Upgrade `.github/workflows/deploy.yml` to Rust-First Acquisition with Local Fallback

**Files:**
- Modify: `.github/workflows/deploy.yml:28-132`
- Modify: `tests/deployPipeline.test.ts:264-305`

**Interfaces:**
- Consumes: `${GT_SERVER%/}/gt/latest`, `${GT_SERVER%/}/gt/releases/${TAG}/gt-${VER}-linux-x64.tar.gz`, `${GT_SERVER%/}/gt/releases/${TAG}/SHA256SUMS.txt`, GitHub Release `Tonyogo/gt-client`, and local `npm run build:gt` fallback.
- Produces: Executable `./gt` (Rust) or `./gt.cjs` (Node fallback) + uniform remote `exec --poll --verbose` invocation.

- [ ] **Step 1: Update `tests/deployPipeline.test.ts` with failing assertions for 3-tier acquisition and remote execution**

Assert in `describe('deploy.yml')`:
1. Tier 1 probes `${GT_SERVER%/}/gt/latest`, downloads `gt-${VER}-linux-x64.tar.gz` and `SHA256SUMS.txt`, verifies with `sha256sum`, extracts `./gt`, and validates `./gt -v`.
2. Tier 2 falls back to `Tonyogo/gt-client` GitHub Release `linux-x64` archive with `sha256sum` check.
3. Tier 3 falls back to `npm install --no-audit --no-fund --prefer-offline` + `npm run build:gt` + `cp ./dist/gt.js ./gt.cjs`.
4. Execution step sets `GT_BIN` to `./gt` (Rust) or `node ./gt.cjs` (Node fallback) and invokes `$GT_BIN exec --poll --verbose` with valid bash syntax (`bash -n`).

- [ ] **Step 2: Run test to verify it fails**

Run: `npm test -- tests/deployPipeline.test.ts`
Expected: FAIL (`deploy.yml` still fetches `${GT_SERVER%/}/gt` into `./gt.cjs`).

- [ ] **Step 3: Update `.github/workflows/deploy.yml`**

1. Replace `Acquire gt CLI` step with the 3-tier acquisition script:
   - Export `GT_RUNTIME=rust` vs `GT_RUNTIME=node` via `$GITHUB_ENV` (or create a small wrapper / resolve `./gt` vs `node ./gt.cjs`). Writing `GT_CLI_BIN=./gt` vs `GT_CLI_BIN="node ./gt.cjs"` to `$GITHUB_ENV` keeps the next step clean.
   - Tier 1 (Hub): fetch `${GT_SERVER%/}/gt/latest` (`curl -fsSL -m 10`), parse `tag`/`version` via `python3` or `jq`, fetch `SHA256SUMS.txt` and `gt-${VER}-linux-x64.tar.gz`, verify `sha256sum`, extract `./gt`, `chmod +x ./gt`, run `./gt -v`.
   - Tier 2 (GitHub Release): resolve `Tonyogo/gt-client` latest release tag, download `SHA256SUMS.txt` + `gt-${VER}-linux-x64.tar.gz`, verify `sha256sum`, extract `./gt`, `chmod +x ./gt`, run `./gt -v`.
   - Tier 3 (Local Node fallback): run `npm install --no-audit --no-fund --prefer-offline`, `npm run build:gt`, `cp ./dist/gt.js ./gt.cjs`, verify `grep -q 'gt (Gemini Terminal)' ./gt.cjs`.
2. In `Validate configuration & Deploy via gt`: execute `${GT_CLI_BIN:-./gt} exec --poll --verbose -e DEPLOY_PATH="$DEPLOY_PATH" "$TARGET_HOST" bash -c '...'` (preserving existing remote bash deploy logic untouched).

- [ ] **Step 4: Run targeted tests, full typecheck, full build, and full test suite**

Run:
1. `npm test -- tests/deployPipeline.test.ts tests/gtReleaseService.test.ts tests/gtInstallEndpoints.test.ts tests/terminalHostSelector.test.ts`
2. `npm run typecheck && npm run build`
3. `npm test`

Expected: All targeted tests pass, `typecheck` & `build` exit `0`, and `npm test` has zero new failures (note any pre-existing `tests/protocolStandardization.test.ts` timeout if still present).

- [ ] **Step 5: Commit**

```bash
git add .github/workflows/deploy.yml tests/deployPipeline.test.ts
git commit -m "ci(deploy): prefer Rust gt binary from Hub/GitHub with SHA-256 verification and Node build fallback"
```
