# gt-hub Go Single-Binary Rewrite — Stage 0 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Stand up the Stage 0 Go foundation on branch `feat/go-rewrite` — module layout, ldflags versioning, byte-compatible v1/v2 wire protocol with shared TS/Go test vectors, `~/.gt/` config compatibility, security primitives, MCP JSON-RPC 2.0 engine (`gt mcp`), embed-ready `internal/web` placeholder, and 6-target `CGO_ENABLED=0` cross-compilation — without disturbing existing TS code or tests.

**Architecture:** Coexists cleanly alongside `src/`, `frontend/`, and `tests/` inside `github.com/Tonyogo/gt-hub`. Each package mirrors a single cohesive subsystem from `src/shared/` and `src/agent/security/` behind clean Go interfaces so Stages 1–3 (`internal/client`, `internal/agent`, `internal/terminal`, `internal/server`) build directly on verified primitives. Stage 1 (CLI), Stage 2 (Agent), Stage 3 (Hub Server), and Stage 4 (Release & Cutover) each get their own follow-up plan after Stage 0 passes its gate.

**Tech Stack:** Go `1.22+` (workspace: `go1.26.0`), `github.com/spf13/cobra`, `github.com/coder/websocket`, Go stdlib (`net/http`, `encoding/binary`, `encoding/json`, `crypto/subtle`, `crypto/hmac`, `crypto/sha256`, `embed`, `time/tzdata`).

**Spec:** `docs/superpowers/specs/2026-12-23-go-single-binary-rewrite-design.md`

## Global Constraints

- Single module path: `github.com/Tonyogo/gt-hub`, Go version floor `go 1.22`, zero CGO (`CGO_ENABLED=0`).
- Target build matrix (all 6 must compile cleanly with `CGO_ENABLED=0`): `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, `windows/arm64`.
- Existing `src/`, `frontend/`, and `tests/` stay untouched except adding shared vector assertions in `tests/binaryProtocol.test.ts` and ignoring `internal/web/dist/` in `.gitignore`.
- Every task leaves `go test ./...` and `go vet ./...` green; final Stage 0 gate also passes `npm test`.
- `cmd/gt/main.go` unconditionally imports `_ "time/tzdata"` for minimal containers.
- Preserve exact wire format, JSON field names, file modes (`0700` dir / `0600` file on Unix), and error/output formats from the existing TS implementation.

## Review Focus

- Binary packet codec edge cases: `idLen > 255` rejected on encode; truncated header, `metaLen` exceeding remaining bytes (including overflow-safe check using `len(payload)-4`), and malformed/non-object JSON rejected cleanly with `nil, false` or error.
- Auth & secret edge cases: `expected == ""` disables auth (`true`); `x-admin-key` beats `Authorization: Bearer` beats query `admin_key` → `x-admin-key` → `key`; differing secret lengths compare in constant time via SHA-256 digests; case-insensitive `Bearer` scheme and whitespace trimming.
- Legacy `config.json` round-trip: existing unknown top-level keys and top-level `server`/`key` without `contexts` are preserved on load/save, default context is synthesized, and Unix permissions are clamped to `0700`/`0600`.
- `CheckPathPermission` symlink & workspace escapes: symlinks pointing to `~/.ssh`, `~/.gnupg`, `~/.gt/config.json`, `~/.gt/agent.json`, `/etc/shadow`, or outside `workspace` (including non-existent leaf paths under symlinked parents) are denied in `default` mode and allowed in `bypass` mode.
- `McpEngine` protocol edge cases: blank lines and JSON-RPC notifications (missing `id` or `notifications/*`) return empty/nil response; empty batch `[]` returns `-32600`; unknown tool returns error; read-only mode blocks non-read-only tools; truncation slices on UTF-8 rune boundaries and formats `...[TRUNCATED: showing N of M chars. Use offset=K to read more]`.

---

## File Structure

- `go.mod` / `go.sum`: Go module definition (`github.com/Tonyogo/gt-hub`, `cobra`, `coder/websocket`).
- `.gitignore`: Add `internal/web/dist/`.
- `testdata/protocol_vectors.json`: Shared byte-level test vectors for `encodeBinaryPacket`, `encodeBinaryJsonBufferPacket`, and `encodeControlJsonPacket`.
- `internal/version/version.go` & `internal/version/version_test.go`: Build-time injected version metadata and `FormatShortVersion`.
- `internal/protocol/protocol.go`, `internal/protocol/ws.go`, `internal/protocol/protocol_test.go`: Frame types `0x01`–`0x0a`, packet codecs, `ValidControlTypes`, capability negotiation, WS transport wrapper over `coder/websocket` (with deflate & no-deflate modes).
- `tests/binaryProtocol.test.ts`: Add vector-driven assertions matching `testdata/protocol_vectors.json`.
- `internal/config/store.go`, `internal/config/hub.go`, `internal/config/config_test.go`: `ConfigStore` (`~/.gt/config.json`) and `HubConfig` (env/defaults/timezone).
- `internal/security/auth.go`, `internal/security/pathguard.go`, `internal/security/security_test.go`: `SafeCompareSecret`, `ExtractAdminKeyFromRequest`, proxy HMAC cookie tokens, and `CheckPathPermission`.
- `internal/mcp/types.go`, `internal/mcp/tools.go`, `internal/mcp/guard.go`, `internal/mcp/engine.go`, `internal/mcp/rest_adapter.go`, `internal/mcp/mcp_test.go`: Full MCP JSON-RPC 2.0 server mirroring `src/shared/mcp/` and `RestApiClientAdapter`.
- `internal/web/web.go` & `internal/web/web_test.go`: Embed-ready static/SPA handler placeholder (serves `404` build hint until Stage 3 copies `dist/frontend`).
- `cmd/gt/main.go` & `cmd/gt/main_test.go`: Root Cobra CLI with `version` (`--client`, `--json`) and `mcp` (`--read-only`, `--nodes`, `--max-output`, `-s`, `-k`, `-c`) commands, plus `_ "time/tzdata"`.

---

### Task 1: Go Module, `.gitignore`, and `internal/version`

**Files:**
- Create: `go.mod`
- Create: `internal/version/version.go`
- Create: `internal/version/version_test.go`
- Modify: `.gitignore`

**Interfaces:**
- Produces:
  - `version.Version`, `version.GitCommit`, `version.BuildTime` (`var string`, defaults `"dev"`, `"unknown"`, `"unknown"`)
  - `type Info struct { Version, GitCommit, BuildTime, Platform string }` (JSON tags `version`, `gitCommit`, `buildTime`, `platform`)
  - `func Get() Info`
  - `func FormatShort(info Info) string` → `"gt version <version> (commit: <commit>, built: <time>, <platform>)"`

- [ ] **Step 1: Initialize `go.mod` and update `.gitignore`**

Create `go.mod` with `module github.com/Tonyogo/gt-hub` and `go 1.22` (no dependencies added yet; Tasks 2 and 7 run `go get`). Append `internal/web/dist/` to `.gitignore`.

- [ ] **Step 2: Write the failing test in `internal/version/version_test.go`**

```go
func TestGetAndFormatShort(t *testing.T) {
    origV, origC, origT := Version, GitCommit, BuildTime
    t.Cleanup(func() { Version, GitCommit, BuildTime = origV, origC, origT })

    Version, GitCommit, BuildTime = "1.3.2", "abc1234", "2026-12-23T00:00:00Z"
    info := Get()
    if info.Version != "1.3.2" || info.GitCommit != "abc1234" || info.BuildTime != "2026-12-23T00:00:00Z" {
        t.Fatalf("unexpected info: %+v", info)
    }
    wantPlatform := runtime.GOOS + "/" + runtime.GOARCH
    if info.Platform != wantPlatform {
        t.Fatalf("platform = %q, want %q", info.Platform, wantPlatform)
    }
    want := "gt version 1.3.2 (commit: abc1234, built: 2026-12-23T00:00:00Z, " + wantPlatform + ")"
    if got := FormatShort(info); got != want {
        t.Fatalf("FormatShort() = %q, want %q", got, want)
    }
}
```

- [ ] **Step 3: Run test to verify it fails**

Run: `go test ./internal/version -v`
Expected: FAIL (`undefined: Version` / missing package implementation).

- [ ] **Step 4: Implement `internal/version/version.go`**

Define `Version`, `GitCommit`, `BuildTime`, `Info`, `Get()`, and `FormatShort(info Info) string` matching `src/shared/version.ts:75-77`.

- [ ] **Step 5: Run test to verify it passes**

Run: `go test ./internal/version -v && go vet ./internal/version`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add go.mod .gitignore internal/version/
git commit -m "feat(go): initialize module and version package"
```

---

### Task 2: Wire Protocol (`internal/protocol`) & Shared TS/Go Vectors

**Files:**
- Create: `testdata/protocol_vectors.json`
- Create: `internal/protocol/protocol.go`
- Create: `internal/protocol/ws.go`
- Create: `internal/protocol/protocol_test.go`
- Modify: `tests/binaryProtocol.test.ts` (append vector assertions)
- Modify: `go.mod` / `go.sum` (`go get github.com/coder/websocket`)

**Interfaces:**
- Produces:
  - Constants: `ProtocolVersion = 2`, `MsgStreamInput = 0x01`, `MsgStreamOutput = 0x02`, `MsgTerminalRaw = 0x03`, `MsgHistorySync = 0x04`, `MsgProxyHTTPReqBody = 0x05`, `MsgProxyHTTPResBody = 0x06`, `MsgProxyTCPData = 0x07`, `MsgControlJSON = 0x08`, `MsgFileChunkReq = 0x09`, `MsgFileChunkRes = 0x0a`, `WSPrefixJSON = "JSON:"`, `WSPrefixPing = "PING"`, `WSPrefixPong = "PONG"`.
  - Structs:
    - `BinaryPacket{MsgType byte; ID string; Payload []byte}`
    - `BinaryJSONBufferPacket{MsgType byte; ID string; Meta map[string]any; RawData []byte}`
    - `ControlJSONEnvelope{ID string; Control map[string]any}`
    - `Capabilities{ProtocolVersion int; BinaryControl, BinaryFile, FramedTerminal, StdinEOF, BinaryExec, ProxyDataChannels bool; MaxProxyChunk int}`
  - Functions:
    - `ClampPacketID(id string) string`
    - `EncodeBinaryPacket(msgType byte, id string, payload []byte) ([]byte, error)`
    - `DecodeBinaryPacket(buf []byte) (BinaryPacket, bool)`
    - `EncodeBinaryJSONBufferPacket(msgType byte, id string, meta map[string]any, rawData []byte) ([]byte, error)`
    - `DecodeBinaryJSONBufferPacket(buf []byte) (BinaryJSONBufferPacket, bool)`
    - `IsValidControlPayload(obj map[string]any) bool` (exact allowlist from `src/shared/protocol/binaryProtocol.ts:155-215`)
    - `EncodeControlJSONPacket(control map[string]any, id string) ([]byte, error)`
    - `DecodeControlJSONPacket(buf []byte) (map[string]any, bool)`
    - `DecodeControlJSONPacketEnvelope(buf []byte) (ControlJSONEnvelope, bool)`
    - `NegotiateCapabilities(q url.Values) Capabilities`
  - WS transport wrapper (`internal/protocol/ws.go`):
    - `type Conn struct` wrapping `*websocket.Conn` with a write mutex, `BinaryControl bool`, `BinaryFile bool`, `FramedTerminal bool`, `ProtocolVersion int`.
    - `Dial(ctx context.Context, rawURL string, headers http.Header, deflate bool) (*Conn, *http.Response, error)`
    - `Accept(w http.ResponseWriter, r *http.Request, deflate bool) (*Conn, error)`
    - `(*Conn) SendControl(ctx context.Context, payload map[string]any, id string) error`
    - `(*Conn) SendBinary(ctx context.Context, payload []byte) error`
    - `(*Conn) SendText(ctx context.Context, text string) error`
    - `(*Conn) ReadMessage(ctx context.Context) (isBinary bool, data []byte, err error)`
    - `(*Conn) Close(code websocket.StatusCode, reason string) error`

- [ ] **Step 1: Author `testdata/protocol_vectors.json`**

Include hex-encoded vectors covering:
1. `binary_packet`: `STREAM_OUTPUT` (`0x02`), id `"task-xyz-123"`, payload `"hello\n"`.
2. `binary_packet_raw`: `STREAM_INPUT` (`0x01`), id `"exec-1"`, payload `[0x00, 0xff, 0x1b, 0x5b, 0x32, 0x4a, 0x00]`.
3. `file_chunk_res`: `FILE_CHUNK_RES` (`0x0a`), id `"req-42"`, meta `{"offset":0,"ok":true}` (alphabetical key order so both Go `encoding/json` and JS `JSON.stringify` emit identical bytes), rawData `[0xde, 0xad, 0xbe, 0xef]`.
4. `control_json`: `CONTROL_JSON` (`0x08`), id `"host-1"`, control `{"type":"ping"}`.

- [ ] **Step 2: Write failing Go tests in `internal/protocol/protocol_test.go`**

Test:
- All vectors from `../../testdata/protocol_vectors.json` match byte-for-byte on encode and decode.
- `EncodeBinaryPacket` returns error when `len(id) > 255`; `ClampPacketID` truncates to 255 bytes.
- `DecodeBinaryPacket` returns `false` for empty slice, 1-byte slice, and truncated id.
- `DecodeBinaryJSONBufferPacket` returns `false` when `len(payload) < 4`, `metaLen > len(payload)-4` (including `0xffffffff`), invalid JSON, or JSON array.
- `IsValidControlPayload` accepts `"ping"`, `"proxy_net_probe_res"`, `"cron_sync_res"` and rejects missing `type`, non-string `type`, unknown `type`.
- `NegotiateCapabilities` clamps `protocolVersion` to `[1, 2]`, derives `stdinEof` & `binaryExec` when `protocolVersion >= 2`, clamps `maxProxyChunk` to `[32768, 65536]` defaulting to `32768`.
- `Dial` / `Accept` round-trip over `httptest.NewServer` for both `deflate: true` (sends control JSON and >2KB binary frame) and `deflate: false` (agent-data-ws mode), plus `SendControl` emits `JSON:{...}` when `BinaryControl == false` and `CONTROL_JSON` packet when `BinaryControl == true`.

- [ ] **Step 3: Run Go test to verify it fails**

Run: `go get github.com/coder/websocket && go test ./internal/protocol -v`
Expected: FAIL (missing implementation).

- [ ] **Step 4: Implement `internal/protocol/protocol.go` and `internal/protocol/ws.go`**

- Copy the exact `VALID_CONTROL_TYPES` entries from `src/shared/protocol/binaryProtocol.ts:155-215`.
- Use `binary.BigEndian.Uint32` and bounds check `uint64(metaLen) > uint64(len(pkt.Payload)-4)` so integer overflow is impossible.
- In `ws.go`, when `deflate` is `true`, set `CompressionMode: websocket.CompressionNoContextTakeover` (and `CompressionThreshold: 1024`); when `false`, set `CompressionMode: websocket.CompressionDisabled`. Note: `coder/websocket` defaults `ReadLimit` to 32768 — raise it (e.g. `16 * 1024 * 1024`) to match Node `ws` large terminal/file frames.

- [ ] **Step 5: Add shared vector assertions to `tests/binaryProtocol.test.ts`**

Append a `describe('shared protocol vectors', ...)` block that reads `testdata/protocol_vectors.json` and verifies `encodeBinaryPacket`, `decodeBinaryPacket`, `encodeBinaryJsonBufferPacket`, `decodeBinaryJsonBufferPacket`, `encodeControlJsonPacket`, and `decodeControlJsonPacket` match every vector byte-for-byte.

- [ ] **Step 6: Verify both Go and Jest pass**

Run: `go test ./internal/protocol -v && go vet ./internal/protocol && npm test -- tests/binaryProtocol.test.ts`
Expected: PASS on both Go and Jest.

- [ ] **Step 7: Commit**

```bash
git add go.mod go.sum testdata/protocol_vectors.json internal/protocol/ tests/binaryProtocol.test.ts
git commit -m "feat(go): add v1/v2 binary protocol codec and shared TS/Go vectors"
```

---

### Task 3: Config Store & HubConfig (`internal/config`)

**Files:**
- Create: `internal/config/store.go`
- Create: `internal/config/hub.go`
- Create: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `const DefaultServerURL = "http://localhost:8000"`
  - `const DefaultAdminSecretKey = "gt-hub"`
  - `const DefaultTimezone = "Asia/Shanghai"`
  - `type ContextConfig struct { Server string; Key string }` (`json:"server"`, `json:"key"`)
  - `type EffectiveConfig struct { Server, Key, Context string }`
  - `type AgentNameResult struct { Name, Source string }` (`Source` ∈ `"environment" | "configured" | "default"`)
  - `type Store struct { dir string }` with `NewStore(dir string) *Store` and `DefaultStore() *Store` (honors `GT_CONFIG_DIR`, else `~/.gt`)
  - Methods on `*Store`: `ConfigDir() string`, `ConfigFile() string`, `Load() (map[string]any, error)`, `Save(data map[string]any) error`, `GetContexts() (map[string]ContextConfig, error)`, `GetCurrentContext() (string, error)`, `UseContext(name string) error`, `SetContext(name string, server, key *string) error`, `DeleteContext(name string) (resetDefault bool, err error)`, `GetMachineID() (string, error)`, `GetAgentName() (string, error)`, `SetAgentName(name string) error`, `ResolveAgentName(env map[string]string) AgentNameResult`, `GetEffectiveConfig(cliServer, cliKey, cliContext string, env map[string]string) (EffectiveConfig, error)`
  - `type HubConfig struct { Host string; Port int; AdminSecretKey, LogLevel, TimeZone string; EnableUI, ForwardProxyEnabled, ForwardProxyLanNoAuth bool }`
  - `func LoadHubConfig(getenv func(string) string) HubConfig`

- [ ] **Step 1: Write failing tests in `internal/config/config_test.go`**

Test:
- Loading from empty temp dir synthesizes 12-char hex `machineId`, `contexts.default = {server: "http://localhost:8000", key: ""}`, `currentContext = "default"`, and writes file with mode `0600` inside dir `0700` on non-Windows.
- Loading legacy JSON containing `{"server":"https://hub.example","key":"old","customField":123}` preserves `customField`, initializes `contexts.default` from legacy top-level fields.
- `SetContext` / `UseContext` / `DeleteContext` (including deleting `"default"` resets rather than errors; deleting nonexistent returns error; deleting active switches back to `"default"`).
- `GetEffectiveConfig` precedence: CLI flag > `GT_SERVER` / `ADMIN_SECRET_KEY` / `GT_KEY` > target context > legacy top-level > defaults.
- `SetAgentName` / `ResolveAgentName`: sanitizes `"My Host!"` → `"my-host"`, rejects `"!!!"`, prefers `GT_AGENT_NAME` (`"environment"`) > stored (`"configured"`) > hostname (`"default"`).
- `LoadHubConfig`: defaults (`0.0.0.0`, `8000`, `"gt-hub"`, `"info"`, `"Asia/Shanghai"`, UI & forwardProxy `true`), `ADMIN_SECRET_KEY` beats `GT_KEY`, empty string/whitespace `GT_KEY` falls back to `"gt-hub"`, `TIME_ZONE` beats `TZ` beats fallback, invalid timezone falls back to `"Asia/Shanghai"`, `ENABLE_UI=false` disables UI.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/config/store.go` and `internal/config/hub.go`**

Mirror `src/client/config/configStore.ts` and `config/default.ts` behavior exactly. Preserve unknown JSON keys by working on `map[string]any` in `Load`/`Save`. Validate timezones using `time.LoadLocation` (reject empty and `"local"`).

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/config -v && go vet ./internal/config`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/config/
git commit -m "feat(go): add ConfigStore and HubConfig matching TS schemas"
```

---

### Task 4: Security Primitives (`internal/security`)

**Files:**
- Create: `internal/security/auth.go`
- Create: `internal/security/pathguard.go`
- Create: `internal/security/security_test.go`

**Interfaces:**
- Produces:
  - `func SafeCompareSecret(provided, expected string) bool`
  - `func ExtractAdminKeyFromRequest(r *http.Request) string`
  - `func CreateProxySessionToken(secretKey string, ttl time.Duration) string`
  - `func VerifyProxySessionToken(token, secretKey string, now time.Time) bool`
  - `type PermissionMode string` (`PermissionDefault = "default"`, `PermissionBypass = "bypass"`)
  - `type PathCheckResult struct { Allowed bool; Reason string }`
  - `func IsSubpath(parent, child string) bool`
  - `func ResolveRealPath(target string) string`
  - `func CheckPathPermission(targetPath string, mode PermissionMode, workspace string) PathCheckResult`

- [ ] **Step 1: Write failing tests in `internal/security/security_test.go`**

Test:
- `SafeCompareSecret`: empty `expected` returns `true`; matching/non-matching secrets of equal and differing lengths return `true`/`false`.
- `ExtractAdminKeyFromRequest`: precedence `x-admin-key` > `Authorization: bearer <tok>` (case-insensitive) > query `admin_key` > `x-admin-key` > `key`, trims whitespace.
- `CreateProxySessionToken` / `VerifyProxySessionToken`: valid token passes, expired token fails, tampered sig or nonce fails, wrong secret fails.
- `CheckPathPermission`:
  - `PermissionBypass` allows `~/.ssh/id_rsa`.
  - `PermissionDefault` denies `~/.ssh/id_rsa`, `~/.gnupg/secring.gpg`, `~/.gt/config.json`, `~/.gt/agent.json`, `$GT_CONFIG_DIR/config.json`, `/etc/shadow` (on non-Windows).
  - Symlink inside allowed workspace pointing to `~/.ssh/id_rsa` or outside `workspace` is denied.
  - Non-existent leaf file under a symlinked parent pointing outside `workspace` is denied.
  - Regular path inside `workspace` is allowed.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/security -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/security/auth.go` and `internal/security/pathguard.go`**

- `SafeCompareSecret`: hash both strings with `sha256.Sum256`, compare with `subtle.ConstantTimeCompare`.
- `CreateProxySessionToken`: 8 random bytes hex nonce, format `<expiresAtMs>.<nonce>.<hmacSha256Hex>` matching `src/terminal/routes/proxyRoutes.ts:9-29`.
- `CheckPathPermission`: mirror `src/agent/security/pathGuard.ts` including Windows `\\system32\\config\\sam` & `\\system32\\config\\system` checks under `runtime.GOOS == "windows"`, Unix `/etc/shadow`, `/etc/gshadow`, `/etc/sudoers`, `/etc/sudoers.d`, `/etc/pam.d` under `runtime.GOOS != "windows"`. Use `filepath.EvalSymlinks` walking up parents when leaf does not exist.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/security -v && go vet ./internal/security`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/security/
git commit -m "feat(go): add timing-safe auth, proxy HMAC token, and PathGuard"
```

---

### Task 5: MCP JSON-RPC 2.0 Engine & REST Adapter (`internal/mcp`)

**Files:**
- Create: `internal/mcp/types.go`
- Create: `internal/mcp/tools.go`
- Create: `internal/mcp/guard.go`
- Create: `internal/mcp/engine.go`
- Create: `internal/mcp/rest_adapter.go`
- Create: `internal/mcp/mcp_test.go`

**Interfaces:**
- Produces:
  - `const DefaultMaxOutputChars = 32768`
  - `type SecurityPolicy struct { ReadOnly bool; AllowedNodes []string; MaxOutputChars int }`
  - `type HostEntry struct { ID, Name, Hostname, IP, Platform, Status string; Online, Connected *bool; Extra map[string]any }` (custom JSON marshal/unmarshal preserving extra fields or `map[string]any`)
  - `type BackendAdapter interface` covering all 17 methods matching `src/shared/mcp/types.ts:19-54`
  - `type ToolDefinition struct` and `func ListTools(policy *SecurityPolicy) []map[string]any`, `func GetToolByName(name string) (*ToolDefinition, bool)`
  - `func FilterAllowedNodes(hosts []map[string]any, policy *SecurityPolicy) []map[string]any`
  - `func ResolveTargetNode(input string, hosts []map[string]any, policy *SecurityPolicy) (hostID string, host map[string]any, err error)`
  - `func CheckToolPermission(name string, policy *SecurityPolicy) (*ToolDefinition, error)`
  - `func TruncateText(text string, maxChars, baseOffset int) (out string, truncated bool, total int, nextOffset int)`
  - `type Engine struct` with `NewEngine(adapter BackendAdapter, policy *SecurityPolicy) *Engine`, `(*Engine) HandleRawLine(ctx context.Context, line string) (string, bool)`, `(*Engine) HandleMessage(ctx context.Context, payload any) any`
  - `type RestAdapter struct` with `NewRestAdapter(serverURL, adminKey string, client *http.Client) *RestAdapter` implementing `BackendAdapter` against `/api/terminal/*` REST endpoints with `x-admin-key`.

- [ ] **Step 1: Write failing tests in `internal/mcp/mcp_test.go`**

Using an in-memory fake `BackendAdapter`, test:
- `HandleRawLine`: blank line returns `("", false)`; invalid JSON returns `-32700`; notification (no `id` or `notifications/initialized`) returns `("", false)`; empty batch `[]` returns `-32600`; `initialize` returns `serverInfo.name == "gt-mcp"` and `version.Get().Version`; `ping` returns `{}`; `tools/list` returns all 17 tools (and only `readOnly: true` subset when `ReadOnly: true`).
- `tools/call`:
  - `gt_list_nodes` defaults to online-only and respects `AllowedNodes`.
  - Unknown tool returns `isError: true`.
  - Read-only mode rejects `gt_exec` with `"is disabled in read-only mode"`.
  - Node resolution handles exact ID, case-insensitive name, unique prefix, ambiguous prefix error, and allowlist denial.
  - `gt_exec` with `detach: true` passes `waitMs: 0`.
  - `gt_read_file` rejects `isBinary: true`, slices `offset`/`limit`, and truncates with UTF-8 rune safety producing `...[TRUNCATED: showing N of M chars. Use offset=K to read more]`.
  - `RestAdapter` sends `x-admin-key` header and hits expected `/api/terminal/...` paths against `httptest.NewServer`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/mcp -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/mcp/` files**

Port the exact 17 tool definitions and schemas from `src/shared/mcp/tools.ts`, guard rules from `src/shared/mcp/guard.ts`, and dispatch logic from `src/shared/mcp/server.ts`. In `TruncateText`, operate on `[]rune` so multi-byte UTF-8 characters are never split mid-rune.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/mcp -v && go vet ./internal/mcp`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/mcp/
git commit -m "feat(go): add MCP JSON-RPC 2.0 engine, guard, and REST adapter"
```

---

### Task 6: Embed-Ready `internal/web` Placeholder

**Files:**
- Create: `internal/web/web.go`
- Create: `internal/web/web_test.go`

**Interfaces:**
- Produces:
  - `func NewHandler(fsys fs.FS, enabled bool) http.Handler`
  - `func DefaultHandler(enabled bool) http.Handler` (in Stage 0 passes `nil`; Stage 3 switches to `//go:embed all:dist`)
  - Skips reserved prefixes (`/api`, `/health`, `/install.sh`, `/install.ps1`, `/gt`, `/gt/`).
  - Returns `404` with `"UI not built yet. Run npm run build."` when `enabled == true` and `fsys == nil` or lacks `index.html`.
  - When `enabled == false`, returns `404` without attempting file lookup.

- [ ] **Step 1: Write failing tests in `internal/web/web_test.go`**

Using `fstest.MapFS` and `nil`:
- `NewHandler(nil, true)` returns `404` with `"UI not built yet. Run npm run build."` on `/`.
- `NewHandler(memFS, true)` serves static file `/assets/app.js` with `Cache-Control: public, max-age=31536000, immutable` and falls back to `index.html` with `Cache-Control: no-cache` on `/nodes/abc`.
- Reserved path `/api/health` is passed to `http.NotFound` / not rewritten to `index.html`.
- `NewHandler(memFS, false)` does not serve `index.html`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/web -v`
Expected: FAIL.

- [ ] **Step 3: Implement `internal/web/web.go`**

Implement `NewHandler` and `DefaultHandler` cleanly so Stage 3 only needs to add `//go:embed all:dist` in a build-tagged or generated file.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/web -v && go vet ./internal/web`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web/
git commit -m "feat(go): add embed-ready web handler placeholder"
```

---

### Task 7: `cmd/gt` Entry Point (`version` & `mcp`) + Stage 0 Cross-Platform Gate

**Files:**
- Create: `cmd/gt/main.go`
- Create: `cmd/gt/main_test.go`
- Modify: `go.mod` / `go.sum` (`go get github.com/spf13/cobra`)

**Interfaces:**
- Produces:
  - `func newRootCmd(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command`
  - Root flags matching `src/client/index.ts:110-117`: `-v/--version`, `-c/--context`, `-s/--server`, `-k/--key`, `--json`, `--format`.
  - Subcommands wired in Stage 0:
    - `gt version [--client] [--json] [-s] [-k] [-c]` (Stage 0 supports offline client output; `--client` or unreachable server falls back cleanly — Stage 1 adds remote Hub `/api/terminal/version` fetch).
    - `gt mcp [--read-only] [--nodes <csv>] [--max-output <chars>] [-s] [-k] [-c]` (reads JSON-RPC lines from `stdin`, writes non-empty responses to `stdout`, uses `mcp.NewEngine(mcp.NewRestAdapter(...), policy)`).
  - Unconditionally imports `_ "time/tzdata"`.

- [ ] **Step 1: Write failing tests in `cmd/gt/main_test.go`**

Test:
- Running with no args prints usage containing `"gt (Gemini Terminal)"` and exits 0.
- Running `-v` outputs `version.FormatShort(version.Get())`.
- `version --client --json` outputs valid JSON containing `"client"` object with `version`, `gitCommit`, `buildTime`, `platform`.
- Running `mcp --read-only` piped `initialize` + `notifications/initialized` + `tools/list` on `stdin` writes exactly 2 JSON-RPC response lines to `stdout` where every listed tool has `annotations.readOnly == true`.
- Running `mcp` with a >100KB single-line JSON-RPC request does not fail with scanner token-too-long error.

- [ ] **Step 2: Run test to verify it fails**

Run: `go get github.com/spf13/cobra && go test ./cmd/gt -v`
Expected: FAIL.

- [ ] **Step 3: Implement `cmd/gt/main.go`**

Wire Cobra root command, `version`, `mcp`, global persistent flags, and `bufio.Scanner` (raised buffer size, e.g. `10 * 1024 * 1024` bytes, so large `gt_write_file` MCP requests don't hit the default 64KB scanner cap!).

- [ ] **Step 4: Run Stage 0 full verification gate**

Run:
```bash
go test ./... && go vet ./...
for pair in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os="${pair%/*}"
  arch="${pair#*/}"
  ext=""
  [ "$os" = "windows" ] && ext=".exe"
  echo "Building $pair..."
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w -X github.com/Tonyogo/gt-hub/internal/version.Version=1.3.2-dev" -o "/tmp/gt-stage0-${os}-${arch}${ext}" ./cmd/gt || exit 1
done
rm -f /tmp/gt-stage0-*
npm test
```
Expected: All Go tests pass, `go vet` clean, all 6 `CGO_ENABLED=0` binaries compile cleanly, and existing Jest `npm test` suite passes.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum cmd/gt/
git commit -m "feat(go): add gt root CLI with version, mcp, and tzdata"
```

---

## Follow-Up Plans (Out of Scope for This Document)

After Stage 0 passes its gate and is reviewed, invoke `writing-plans` separately for:
1. **Stage 1 Plan (`internal/client`)**: `auth`/`login`/`logout`, `config`, `nodes`/`ps`, `exec` (interactive TTY + `--stream`/`--poll`), `cp` (Range chunking), `task`, `cron`, `forward`, `proxy`, `speedtest`, `--format` template helper, remote `/api/terminal/version`, and E2E tests against live Node Hub.
2. **Stage 2 Plan (`internal/agent`)**: `pty_unix`/`pty_windows`, `proc_unix`/`proc_windows`, daemon lifecycle, WS reconnect/heartbeat + `agent-data-ws`, `fileRpc`, `cmdExec`, `taskManager`, `cronScheduler`, `proxyHandler`, `panePtyManager`, and E2E tests against live Node Hub.
3. **Stage 3 Plan (`internal/terminal` + `internal/server` + `internal/web` embed)**: `gt hub` / `gt server`, all HTTP/WS routes + `/api/admin/*` aliases, `httpForwardProxy`, auth/ticket/rateLimiter, scripts, downloads/releaseService, gzip/ETag/SPA embedding, graceful shutdown, and full Go + Node interop verification.
4. **Stage 4 Plan (Release & Cutover)**: `.goreleaser.yaml`, `scripts/build-go.sh`, CI matrix (Linux + Windows `go test`), `install-gt.sh` / `install-gt.ps1` updates, `CLAUDE.md` update, and TS retirement.
