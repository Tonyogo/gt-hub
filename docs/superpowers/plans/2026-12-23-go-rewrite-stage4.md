# gt-hub Go Single-Binary Rewrite — Stage 4 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Ship Stage 4 (cross-platform release packaging, CI matrix including `windows-latest`, installer & Hub release-default switch to `Tonyogo/gt-hub`, and `CLAUDE.md` docs) on `feat/go-rewrite`, producing verified 6-target single-binary archives (`tar.gz`/`zip`) + `SHA256SUMS.txt` with the embedded React 18 SPA, while keeping legacy TS code intact until explicit user approval to retire `src/`/`tests/`.

**Architecture:** Adds `.goreleaser.yaml` and `scripts/build-go.sh` driving the exact same frontend-copy → `CGO_ENABLED=0 -tags embed_web -trimpath -ldflags ...` → archive → `SHA256SUMS.txt` pipeline for all 6 platforms. Updates `.github/workflows/ci.yml` with Linux race/vet + Windows `go test` + frontend-embedded 6-target build verification. Switches `internal/server/download.go`, `scripts/install-gt.sh`, and `scripts/install-gt.ps1` defaults to `Tonyogo/gt-hub` and adds `win32-arm64` support in `install-gt.ps1`.

**Tech Stack:** Go `1.26.0`, GoReleaser v2 config (`.goreleaser.yaml`), Bash (`scripts/build-go.sh`, `scripts/install-gt.sh`), PowerShell (`scripts/install-gt.ps1`), GitHub Actions (`.github/workflows/ci.yml`).

**Spec:** `docs/superpowers/specs/2026-12-23-go-single-binary-rewrite-design.md`

## Global Constraints

- Stay on branch `feat/go-rewrite`.
- **Do NOT delete `src/`, `tests/`, or `package.json` in this plan** — TS retirement happens only in a separate user-approved cutover commit before/after merging to `main`.
- Zero CGO (`CGO_ENABLED=0`) and `-tags embed_web` for release binaries; target matrix is exactly 6 platforms:
  - `linux-x64` (`linux/amd64`, `.tar.gz`)
  - `linux-arm64` (`linux/arm64`, `.tar.gz`)
  - `darwin-x64` (`darwin/amd64`, `.tar.gz`)
  - `darwin-arm64` (`darwin/arm64`, `.tar.gz`)
  - `win32-x64` (`windows/amd64`, `.zip`)
  - `win32-arm64` (`windows/arm64`, `.zip`)
- Version ldflags must match `internal/version/version.go`:
  `-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=<ver> -X github.com/Tonyogo/gt-hub/internal/version.GitCommit=<commit> -X github.com/Tonyogo/gt-hub/internal/version.BuildTime=<iso8601>`.
- Checksum file name must be `SHA256SUMS.txt` matching `internal/server/download.go`, `scripts/install-gt.sh`, and `scripts/install-gt.ps1`.
- Preserve `GT_RUNTIME=auto|rust|node` fallback acceptance in `scripts/install-gt.sh` (adding `go` as native alias for `auto`/native path) so existing Jest installer tests keep passing during coexistence.

## Review Focus

- `scripts/build-go.sh` archive & checksum format: every `.tar.gz` / `.zip` contains a top-level `gt` (or `gt.exe`), `SHA256SUMS.txt` contains lowercase 64-hex SHA-256 digests matching the exact archive filenames (no `./` or absolute path prefixes), and `internal/web/dist` is cleaned up or left intact reliably without dirtying `git status`.
- Version derivation in `scripts/build-go.sh`: reads `package.json` version (or `--version <ver>` override), strips any leading `v` for archive names, embeds short git commit (`git rev-parse --short HEAD`) and UTC ISO-8601 timestamp, and produces a binary whose `-v` prints the exact version string.
- `.goreleaser.yaml` platform mapping: `darwin/amd64` → `darwin-x64`, `darwin/arm64` → `darwin-arm64`, `linux/amd64` → `linux-x64`, `linux/arm64` → `linux-arm64`, `windows/amd64` → `win32-x64`, `windows/arm64` → `win32-arm64`, with `zip` only for `windows` and `tar.gz` for Unix.
- `scripts/install-gt.ps1` ARM64 detection: detects `$env:PROCESSOR_ARCHITECTURE -eq 'ARM64'` as `win32-arm64` (instead of throwing unsupported error) and keeps `win32-x64` for 64-bit x86; rejects 32-bit OS.
- CI `go test` package scoping: pass explicit `./cmd/... ./internal/...` instead of `./...` in `.github/workflows/ci.yml` so `node_modules/flatted/golang/...` is never swept during coexistence.

---

## File Structure

- `scripts/build-go.sh`: Executable build & packaging script (`[--all] [--skip-frontend] [--version <ver>] [--out <dir>]`).
- `.goreleaser.yaml`: GoReleaser v2 config for `Tonyogo/gt-hub` GitHub Releases (6 targets, `embed_web`, `SHA256SUMS.txt`).
- `.github/workflows/release.yml`: Tag-triggered (`v*`) GoReleaser release workflow (using `softprops`/GoReleaser official action with `permissions: contents: write`).
- `.github/workflows/ci.yml`: Updated CI running Go `1.26.0` (`go vet`, `go test -race ./cmd/... ./internal/...` on `ubuntu-latest`, `go test ./cmd/... ./internal/...` on `windows-latest`, and `scripts/build-go.sh --all --skip-frontend` smoke check) alongside existing frontend build check.
- `internal/server/download.go` & `internal/server/modules_test.go`: Switch `DefaultClientRepo` from `"Tonyogo/gt-client"` to `"Tonyogo/gt-hub"` (keeping `GT_CLIENT_REPO` override intact) and verify tests pass.
- `scripts/install-gt.sh` & `scripts/install-gt.ps1`: Switch default repo to `Tonyogo/gt-hub`, add `win32-arm64` detection in `install-gt.ps1`, add `go` native runtime alias & Go wording in `install-gt.sh` while keeping Node fallback intact.
- `CLAUDE.md`: Document Go single-binary build/test/run commands (`gt hub`, `gt agent`, `scripts/build-go.sh`, `go test -race ./cmd/... ./internal/...`, `-tags embed_web`) alongside existing frontend/legacy TS commands.

---

### Task 1: `scripts/build-go.sh`, `.goreleaser.yaml`, and `.github/workflows/release.yml`

**Files:**
- Create: `scripts/build-go.sh`
- Create: `.goreleaser.yaml`
- Create: `.github/workflows/release.yml`

- [ ] **Step 1: Write `scripts/build-go.sh` (chmod `+x`)**

Requirements:
- Flags:
  - `--all`: build & archive all 6 platforms into `--out` (default `dist/releases`) and emit `SHA256SUMS.txt`.
  - `--skip-frontend`: skip running `npm --prefix frontend run build` and copying `dist/frontend` into `internal/web/dist` (when `internal/web/dist/index.html` already exists, still passes `-tags embed_web`; if absent, builds without `embed_web`).
  - `--version <ver>`: override version (default: read `"version"` from `package.json`, stripping leading `v`).
  - `--out <dir>`: output directory (default: `dist/releases`).
- When not `--all`, build only host `GOOS`/`GOARCH` to `dist/gt` (or `dist/gt.exe` on Windows).
- Always run `CGO_ENABLED=0`, `-trimpath`, and exact ldflags injecting `Version`, `GitCommit`, `BuildTime`.
- For `--all`: create `gt-<version>-<platform>.tar.gz` (Unix, containing `gt`) and `gt-<version>-<platform>.zip` (Windows, containing `gt.exe`), and compute `SHA256SUMS.txt` using `sha256sum` / `shasum -a 256` with bare filenames.
- Handle macOS/Linux portably (`zip` fallback via `python3 -m zipfile` if `zip` binary is unavailable).

- [ ] **Step 2: Write `.goreleaser.yaml`**

Configure GoReleaser `version: 2`:
- `project_name: gt`
- `before.hooks`: `["npm --prefix frontend ci --no-audit --no-fund", "npm --prefix frontend run build", "sh -c 'rm -rf internal/web/dist && cp -R dist/frontend internal/web/dist'"]`
- `builds`: `id: gt`, `main: ./cmd/gt`, `binary: gt`, `env: [CGO_ENABLED=0]`, `flags: [-trimpath]`, `tags: [embed_web]`, exact `ldflags`, `goos: [linux, darwin, windows]`, `goarch: [amd64, arm64]`.
- `archives`: `id: gt`, `name_template` mapping `amd64` → `x64`, `darwin` → `darwin`, `linux` → `linux`, `windows` → `win32` (`gt-{{ .Version }}-{{ os }}-{{ arch }}`), `format_overrides` (`windows` → `zip`, default `tar.gz`).
- `checksum`: `name_template: "SHA256SUMS.txt"`, `algorithm: sha256`.
- `release`: `github: { owner: Tonyogo, name: gt-hub }`.

- [ ] **Step 3: Write `.github/workflows/release.yml`**

Trigger on `push.tags: ["v*"]` and `workflow_dispatch`; `permissions: { contents: write }`; setup Go `1.26.0` and Node `20`, run `goreleaser/goreleaser-action@v6` (`version: "~> v2"`, `args: release --clean`).

- [ ] **Step 4: Test `scripts/build-go.sh --all` locally**

Run:
```bash
bash -n scripts/build-go.sh
bash scripts/build-go.sh --all --out /tmp/gt-release-test
ls -lh /tmp/gt-release-test
cat /tmp/gt-release-test/SHA256SUMS.txt
./dist/gt-self-check 2>/dev/null || true
tar -xzf /tmp/gt-release-test/gt-*-$(uname -s | tr '[:upper:]' '[:lower:]')-$(uname -m | sed 's/x86_64/x64/;s/aarch64/arm64/').tar.gz -C /tmp/gt-release-test
/tmp/gt-release-test/gt -v
rm -rf /tmp/gt-release-test
```
Expected: All 6 archives + `SHA256SUMS.txt` created with exact naming (`gt-1.3.2-linux-x64.tar.gz`, `gt-1.3.2-linux-arm64.tar.gz`, `gt-1.3.2-darwin-x64.tar.gz`, `gt-1.3.2-darwin-arm64.tar.gz`, `gt-1.3.2-win32-x64.zip`, `gt-1.3.2-win32-arm64.zip`), checksums verify cleanly (`shasum -a 256 -c SHA256SUMS.txt`), extracted binary embeds the real frontend and prints `gt version 1.3.2 ...`.

- [ ] **Step 5: Commit**

```bash
git add scripts/build-go.sh .goreleaser.yaml .github/workflows/release.yml
git commit -m "build(go): add build-go.sh, GoReleaser v2 config, and release workflow"
```

---

### Task 2: Update Hub Release Default & Installer Scripts (`download.go`, `install-gt.sh`, `install-gt.ps1`)

**Files:**
- Modify: `internal/server/download.go:25-27`
- Modify: `internal/server/modules_test.go`
- Modify: `scripts/install-gt.sh`
- Modify: `scripts/install-gt.ps1`

- [ ] **Step 1: Update `DefaultClientRepo` and test in `internal/server/download.go` & `modules_test.go`**

Change `DefaultClientRepo` from `"Tonyogo/gt-client"` to `"Tonyogo/gt-hub"`, and update the fallback repo literal inside `DownloadHandler` (`"Tonyogo/gt-client"` → `"Tonyogo/gt-hub"`) if present. Update/add assertion in `internal/server/modules_test.go` confirming default repo is `"Tonyogo/gt-hub"` and `GT_CLIENT_REPO` override still works.

- [ ] **Step 2: Update `scripts/install-gt.sh`**

- Change `INJECTED_GT_REPO="${INJECTED_GT_REPO:-Tonyogo/gt-hub}"`.
- Update native-binary messages to reference the Go single-binary `gt` release while keeping `GT_RUNTIME=auto|go|rust|node` working identically (`go` and `rust` both invoke native binary download; `node` remains fallback).

- [ ] **Step 3: Update `scripts/install-gt.ps1`**

- Change `$InjectedGtRepo = 'Tonyogo/gt-hub'`.
- Replace ARM64 rejection with `win32-arm64` / `win32-x64` detection:
  - If `-not [Environment]::Is64BitOperatingSystem`, throw unsupported 32-bit OS error.
  - If `$env:PROCESSOR_ARCHITECTURE -eq 'ARM64'`, set `$Platform = 'win32-arm64'`; else `$Platform = 'win32-x64'`.

- [ ] **Step 4: Run targeted Go and shell/installer verification**

Run:
```bash
bash -n scripts/install-gt.sh
go test -race -count=1 ./internal/server -run 'Test(Release|Download)' -v
npm test -- tests/gtInstallEndpoints.test.ts
```
Expected: All pass.

- [ ] **Step 5: Commit**

```bash
git add internal/server/download.go internal/server/modules_test.go scripts/install-gt.sh scripts/install-gt.ps1
git commit -m "feat(release): point default release repo to Tonyogo/gt-hub and add win32-arm64 installer support"
```

---

### Task 3: Update `.github/workflows/ci.yml` & `CLAUDE.md`

**Files:**
- Modify: `.github/workflows/ci.yml`
- Modify: `CLAUDE.md`

- [ ] **Step 1: Update `.github/workflows/ci.yml`**

Add Go CI jobs alongside frontend build verification:
- `go-test-linux` (`ubuntu-latest`): checkout, setup Go `1.26.0`, run `go vet ./cmd/... ./internal/...` and `go test -race -count=1 ./cmd/... ./internal/...`.
- `go-test-windows` (`windows-latest`): checkout, setup Go `1.26.0`, run `go test -count=1 ./cmd/... ./internal/...` (exercises ConPTY / pipe fallback, Windows path guard, and process helpers on real Windows).
- `go-build-matrix` (`ubuntu-latest`): checkout, setup Go `1.26.0` + Node `20`, build `frontend/` via `npm --prefix frontend ci --no-audit --no-fund && npm --prefix frontend run build`, then run `bash scripts/build-go.sh --all --out dist/releases` and verify `SHA256SUMS.txt` with `sha256sum -c SHA256SUMS.txt`.
- Keep existing Node/TS `test-and-build` job until TS retirement is approved (note: if running against existing Jest suite, keep command as `npm test`).

- [ ] **Step 2: Update `CLAUDE.md`**

Document the Go single-binary workflow at the top of `CLAUDE.md` (alongside legacy TS commands labeled as transitioning):
- Build host binary (with embedded frontend): `bash scripts/build-go.sh`
- Build all 6 platform archives + `SHA256SUMS.txt`: `bash scripts/build-go.sh --all`
- Run Go tests & vet: `go test -race -count=1 ./cmd/... ./internal/... && go vet ./cmd/... ./internal/...`
- Run Hub / Agent / CLI: `./dist/gt hub`, `./dist/gt agent start`, `./dist/gt nodes`
- Version source & `-tags embed_web` / `CGO_ENABLED=0` notes.

- [ ] **Step 3: Validate YAML syntax, full Go verification, and commit**

Run:
```bash
python3 -c 'import yaml, sys; [yaml.safe_load(open(p)) for p in sys.argv[1:]]' .goreleaser.yaml .github/workflows/ci.yml .github/workflows/release.yml
go vet ./cmd/... ./internal/...
go test -race -count=1 ./cmd/... ./internal/...
```
Expected: YAML parses cleanly, `go vet` and `go test -race` pass across all 11 packages.

- [ ] **Step 4: Commit**

```bash
git add .github/workflows/ci.yml CLAUDE.md
git commit -m "ci(go): add Linux/Windows Go tests and 6-target build matrix; update CLAUDE.md"
```

---

## Post-Stage 4 Cutover Gate (Requires Explicit User Approval)

Once Stage 4 is verified and `windows-latest` CI is green on PR:
1. Confirm retiring `src/`, `tests/`, `config/`, root TS build/deploy configs (`tsconfig.json`, `jest.config.js`, `scripts/build-gt.js`, `scripts/gt.js`, `scripts/deploy.sh`, root `node_modules`).
2. Keep `frontend/`, `cmd/`, `internal/`, `testdata/`, `scripts/build-go.sh`, `scripts/install-gt.{sh,ps1}`, `.goreleaser.yaml`, and `.github/workflows/`.
3. Tag `v2.0.0` (or target version) to trigger `.github/workflows/release.yml` and publish all 6 platform binaries + `SHA256SUMS.txt` to `Tonyogo/gt-hub`.
