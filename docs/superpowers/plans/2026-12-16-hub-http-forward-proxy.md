# Hub-Direct HTTP/HTTPS Forward Proxy Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a standard HTTP/HTTPS forward proxy directly on `gt-hub`'s main HTTP server port so clients can proxy through any online Agent node via `http://<node>@hub:8000` (LAN) or `http://<node>:<GT_KEY>@hub:8000` (WAN) without running local `gt proxy`.

**Architecture:** Refactor `TerminalProxyBridge` so TCP streams dispatch through a `TcpStreamConsumer` interface (serving both existing `proxy-ws` CLI clients and Hub in-process sockets) and `handleHttpProxyRequest` writes errors via raw `http.ServerResponse` without Express. Add `src/terminal/services/httpForwardProxy.ts` to intercept `CONNECT` events and absolute-form HTTP URIs before Express, authenticate via `Proxy-Authorization: Basic` with `socket.remoteAddress`-only LAN detection, and bridge directly onto the `agent-data-ws` pool. Add a one-click direct proxy copy button to `TerminalProxyView`.

**Tech Stack:** TypeScript, Node.js `http`/`net`, Express 4, `ws`, React 18, Jest (`--detectOpenHandles --forceExit`).

**Spec:** `docs/superpowers/specs/2026-12-16-hub-http-forward-proxy-design.md`

## Global Constraints

- Reuse `gt-hub`'s existing main HTTP server port (`PORT`, default `8000`); do not add a separate listening port.
- Zero protocol changes to Rust `gt-client` or Node Agent (`proxy_tcp_connect`, `PROXY_TCP_DATA`, `proxy_tcp_close`, `proxy_http_start`, `PROXY_HTTP_RES_BODY` remain unchanged).
- LAN detection MUST inspect only `req.socket?.remoteAddress` (stripping `::ffff:` and IPv6 `%zone`); NEVER trust `X-Forwarded-For` or `Forwarded`.
- Always require a non-empty Basic auth username to select the target Agent node; missing header or empty username returns `407 Proxy Authentication Required` with `Proxy-Authenticate: Basic realm="gt-hub"` and does NOT increment `loginRateLimiter`.
- Non-LAN password failures MUST use `safeCompareSecret` and `loginRateLimiter` (`429 Too Many Requests` with `Retry-After` when limited).
- Config env flags default to enabled: `GT_FORWARD_PROXY_ENABLED !== 'false'` and `GT_FORWARD_PROXY_LAN_NO_AUTH !== 'false'`.
- Run Jest via `npm test -- tests/<file>.test.ts` (never raw `jest` without `--detectOpenHandles --forceExit`).

## Review Focus

1. **Spoofed `X-Forwarded-For: 127.0.0.1` from a public socket IP**: must still be treated as non-LAN and rejected with `407` when password is missing or wrong (pinned in Task 2).
2. **Repeated `407` unauthenticated probes from standard browsers/curl**: missing `Proxy-Authorization` or empty username must return `407` without incrementing `loginRateLimiter` (pinned in Task 2).
3. **High-bandwidth `CONNECT` upload saturating a slow Agent WS (including on initial `head` bytes)**: `clientSocket` must pause when `agentWs.bufferedAmount >= 512 * 1024` and resume once `< 128 * 1024` (pinned in Task 3).
4. **Client disconnects mid-`CONNECT` handshake before `proxy_tcp_connected`**: Hub must send `proxy_tcp_close` to the Agent and clear the connect timeout timer without leaking state (pinned in Task 3).
5. **Plain HTTP forward request with `Proxy-Authorization` and custom headers**: Hub must strip `Proxy-Authorization` / `Proxy-Connection`, preserve custom upstream headers, and must NOT inject Express `X-Content-Type-Options` / `CSP` headers (pinned in Task 3).

---

## File Structure

| File | Responsibility |
|---|---|
| `config/default.ts` | Add `forwardProxyEnabled` and `forwardProxyLanNoAuth` to `HubConfig` / `config`. |
| `src/terminal/services/terminalProxyBridge.ts` | Introduce `TcpStreamConsumer`, `LocalTcpStreamHandle`, `openLocalTcpStream(...)`; convert `handleHttpProxyRequest` to Express-free `http.IncomingMessage` / `http.ServerResponse` with `preserveCustomHeaders?: boolean`. |
| `src/terminal/services/httpForwardProxy.ts` (new) | Pure helpers (`isLanClientAddress`, `parseProxyAuthorization`, `parseConnectTarget`, `isForwardProxyRequest`, `authenticateForwardProxyRequest`) + `HttpForwardProxy` (`handleConnect`, `handleHttpRequest`, `closeAll`) + `setupHttpForwardProxy`. |
| `src/server/index.ts` | Dispatch absolute-URI requests before Express `app`, attach `setupHttpForwardProxy(server)`, log proxy config on boot, call `forwardProxy.closeAll()` in `gracefulShutdown`. |
| `frontend/src/utils/directProxyUrl.ts` (new) | Pure `buildDirectProxyUrl()` helper formatting LAN passwordless vs. WAN keyed/masked proxy URLs. |
| `frontend/src/components/terminal/TerminalProxyView.tsx` | Add `proxy-copy-direct-proxy-btn` quick-copy button using `buildDirectProxyUrl()`. |
| `frontend/src/i18n/locales/zh.ts`, `en.ts` | Add `proxy.copyDirectProxy` translations. |
| `tests/httpForwardProxy.test.ts` (new) | Unit + real-server integration tests for Tasks 1–3. |
| `tests/proxyUi.test.ts` | Unit tests for `buildDirectProxyUrl()` and integration assertions for `TerminalProxyView`. |

---

### Task 1: Refactor `TerminalProxyBridge` for In-Process TCP Streams & Express-Free HTTP Responses

**Files:**
- Modify: `src/terminal/services/terminalProxyBridge.ts:59-84,365-406,448-630,684-700,748-792,995-1156`
- Test: `tests/httpForwardProxy.test.ts` (create), `tests/proxyDataChannels.test.ts`, `tests/proxyHub.test.ts`

**Interfaces:**
- Consumes: existing `terminalHostManager`, `selectAgentChannelForProxy`, `sendControlFrame`, `sendChunked`, `encodeBinaryPacket`, `BIN_MSG_TYPE`.
- Produces (exported from `src/terminal/services/terminalProxyBridge.ts`):
  - `export interface TcpStreamConsumer { onConnected?: () => void; onData: (payload: Buffer, rawBuf?: Buffer) => void; onClose: (error?: string, code?: string) => void; }`
  - `export interface LocalTcpStreamHandle { streamId: string; write: (chunk: Buffer) => boolean; getBufferedAmount: () => number; close: () => void; }`
  - `export type OpenLocalTcpStreamResult = { ok: true; handle: LocalTcpStreamHandle } | { ok: false; status: number; error: string; code: string };`
  - `TerminalProxyBridge.prototype.openLocalTcpStream(hostId: string, targetHost: string, targetPort: number, consumer: TcpStreamConsumer): OpenLocalTcpStreamResult`
  - `HttpProxyRequestOptions` adds `preserveCustomHeaders?: boolean`
  - `TerminalProxyBridge.prototype.handleHttpProxyRequest(req: http.IncomingMessage, res: http.ServerResponse, options: HttpProxyRequestOptions): void`

- [ ] **Step 1: Write failing tests in `tests/httpForwardProxy.test.ts` for `openLocalTcpStream` and Express-free `handleHttpProxyRequest`**

Create `tests/httpForwardProxy.test.ts` testing:
1. `openLocalTcpStream` returns `{ ok: false, status: 404 }` for unknown host, `{ ok: false, status: 502 }` for offline host, `{ ok: false, status: 400 }` for invalid port (`0`, `70000`, `NaN`) or empty host.
2. `openLocalTcpStream` selects an open `agent-data-ws` channel (falling back to control `agentWs`), sends `proxy_tcp_connect`, fires `consumer.onConnected()` on `proxy_tcp_connected`, delivers `payload` on `PROXY_TCP_DATA`, chunks `handle.write(buf)` into `<= 32 KiB` frames, returns `false` from `handle.write` when `bufferedAmount >= 512 * 1024`, sends `proxy_tcp_close` once on `handle.close()` (idempotent), and fires `consumer.onClose` when the data channel or Agent disconnects.
3. `handleHttpProxyRequest` works with a plain `http.ServerResponse` (no Express `.status()`/`.json()` methods) for `404`/`502`/`504` error responses, and when `preserveCustomHeaders: true` forwards `x-custom-foo` and `x-gt-custom` while still stripping `proxy-authorization` and `proxy-connection`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/httpForwardProxy.test.ts`
Expected: FAIL because `openLocalTcpStream` does not exist on `TerminalProxyBridge`.

- [ ] **Step 3: Implement `TcpStreamConsumer`, `openLocalTcpStream`, and `writeJsonResponse` in `src/terminal/services/terminalProxyBridge.ts`**

1. Add `writeJsonResponse(res: http.ServerResponse, statusCode: number, payload: Record<string, unknown>): void` using `res.writeHead(statusCode, { 'Content-Type': 'application/json' })` and `res.end(JSON.stringify(payload))` (guarded by `!res.headersSent` / `!res.writableEnded`). Replace all `res.status(...).json(...)` calls in `TerminalProxyBridge` (`handleHttpProxyRequest`, `handleAgentDataChannelDisconnected`, `handleAgentControlMessage`, `handleAgentDisconnected`) with `writeJsonResponse`.
2. Change `handleHttpProxyRequest` and `ActiveHttpRequestState` to accept `http.IncomingMessage` and `http.ServerResponse`, and add `preserveCustomHeaders?: boolean` to `HttpProxyRequestOptions`. When `!options.preserveCustomHeaders`, keep stripping `x-admin-key` and `x-gt-*`; when `options.preserveCustomHeaders === true`, still strip `HOP_BY_HOP_HEADERS` (which already includes `proxy-authorization`, `proxy-connection`, `proxy-authenticate`) and `gt_proxy_session` cookie, but forward `x-admin-key` and `x-gt-*` untouched.
3. Export `TcpStreamConsumer`, `LocalTcpStreamHandle`, `OpenLocalTcpStreamResult`. Update `ActiveTcpStreamState` to store `consumer: TcpStreamConsumer` and `cliWs?: any`.
4. Wrap `ws` in `handleCliConnection` with a `TcpStreamConsumer` preserving exact zero-copy `rawBuf ?? encodeBinaryPacket(...)` relay and `proxy_tcp_connected` / `proxy_tcp_close` control frames.
5. Update `handleAgentBinaryFrame`, `handleAgentControlMessage`, `handleAgentDataChannelDisconnected`, and `handleAgentDisconnected` to invoke `state.consumer.onData`, `state.consumer.onConnected`, and `state.consumer.onClose` instead of touching `state.cliWs` directly; guard `this.cliToTcpStreams.get(state.cliWs)` with `if (state.cliWs)` in `cleanupTcpStream`.
6. Implement `openLocalTcpStream(hostId, targetHost, targetPort, consumer)` using stream ID `lpx-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`, sticky `selectAgentChannelForProxy(canonicalHostId)` fallback to `agentWs`, high watermark `512 * 1024`, and idempotent `close()`.

- [ ] **Step 4: Run tests and existing proxy bridge regressions**

Run: `npm test -- tests/httpForwardProxy.test.ts tests/proxyDataChannels.test.ts tests/proxyHub.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add src/terminal/services/terminalProxyBridge.ts tests/httpForwardProxy.test.ts
git commit -m "refactor(proxy): decouple TerminalProxyBridge TCP streams and support Express-free HTTP responses"
```

---

### Task 2: Config Flags & Forward Proxy Auth / LAN / Parser Pure Functions

**Files:**
- Modify: `config/default.ts:5-57`
- Create: `src/terminal/services/httpForwardProxy.ts`
- Test: `tests/httpForwardProxy.test.ts`

**Interfaces:**
- Consumes: `config` from `../../../config/default`, `safeCompareSecret` from `../../shared/utils/security`, `loginRateLimiter` from `../../server/modules/auth/rateLimiter`, `terminalHostManager` from `./terminalHostManager`.
- Produces (exported from `src/terminal/services/httpForwardProxy.ts`):
  - `export function isLanClientAddress(remoteAddress: string | undefined): boolean`
  - `export function parseProxyAuthorization(headerValue: string | string[] | undefined): { username: string; password: string } | null`
  - `export function parseConnectTarget(rawTarget: string | undefined): { host: string; port: number } | null`
  - `export function isForwardProxyRequest(req: http.IncomingMessage): boolean`
  - `export interface ForwardProxyAuthOptions { lanNoAuth?: boolean; secretKey?: string; hostManager?: Pick<typeof terminalHostManager, 'resolveCanonicalHostId' | 'getHost' | 'getSession'>; rateLimiter?: typeof loginRateLimiter; }`
  - `export type ForwardProxyAuthResult = { ok: true; canonicalHostId: string; isLan: boolean } | { ok: false; status: 404 | 407 | 429 | 502; error: string; retryAfterSec?: number; sendProxyAuthenticate?: boolean }`
  - `export function authenticateForwardProxyRequest(req: http.IncomingMessage, options?: ForwardProxyAuthOptions): ForwardProxyAuthResult`
- Produces (on `HubConfig` in `config/default.ts`):
  - `forwardProxyEnabled: boolean` (`process.env.GT_FORWARD_PROXY_ENABLED !== 'false'`)
  - `forwardProxyLanNoAuth: boolean` (`process.env.GT_FORWARD_PROXY_LAN_NO_AUTH !== 'false'`)

- [ ] **Step 1: Add failing unit tests in `tests/httpForwardProxy.test.ts`**

Add `describe` blocks verifying:
1. `isLanClientAddress`:
   - `true` for `127.0.0.1`, `127.255.255.254`, `10.0.0.1`, `172.16.0.1`, `172.31.255.254`, `192.168.0.1`, `169.254.1.1`, `100.64.0.1`, `100.127.255.254`, `::1`, `::ffff:127.0.0.1`, `::FFFF:192.168.1.5`, `fc00::1`, `fd12:3456::1`, `fe80::1%en0`.
   - `false` for `undefined`, `''`, `172.15.255.255`, `172.32.0.1`, `100.63.255.255`, `100.128.0.1`, `8.8.8.8`, `203.0.113.10`, `::ffff:203.0.113.10`, `2001:4860:4860::8888`, `not-an-ip`.
2. `parseProxyAuthorization`:
   - `Basic <base64("node-a:")>` → `{ username: 'node-a', password: '' }`.
   - `basic <base64("node-a:pass:with:colon")>` → `{ username: 'node-a', password: 'pass:with:colon' }`.
   - `Basic <base64("node-a")>` → `{ username: 'node-a', password: '' }`.
   - Missing header, `Bearer xxx`, invalid base64 / empty username `Basic <base64(":secret")>` → `null`.
3. `parseConnectTarget`:
   - `'example.com:443'` → `{ host: 'example.com', port: 443 }`, `'example.com'` → `{ host: 'example.com', port: 443 }`, `'[::1]:8443'` → `{ host: '::1', port: 8443 }`, `'[2001:db8::1]'` → `{ host: '2001:db8::1', port: 443 }`.
   - `''`, `':443'`, `'example.com:0'`, `'example.com:70000'`, `'example.com:abc'`, `'bad host:443'` → `null`.
4. `isForwardProxyRequest`:
   - `true` for `GET http://example.com/a` and `POST https://example.com/b`; `false` for `GET /api/health`, `GET /`, `CONNECT example.com:443`.
5. `authenticateForwardProxyRequest` (pins Review Focus #1 & #2):
   - LAN `127.0.0.1` with `Basic base64("node-a:")` → `{ ok: true, canonicalHostId: 'host-1', isLan: true }`.
   - URL-encoded username `Basic base64("my%20node:")` resolves `'my node'`.
   - Missing `Proxy-Authorization` or empty username (`":secret"`) from public `203.0.113.10` → `{ ok: false, status: 407, sendProxyAuthenticate: true }` AND `rateLimiter.isRateLimited('203.0.113.10').limited` remains `false` even after 20 repeated calls.
   - Public `203.0.113.10` with spoofed `headers['x-forwarded-for'] = '127.0.0.1'` and empty password → `{ ok: false, status: 407, sendProxyAuthenticate: true }` (Review Focus #1).
   - Public `203.0.113.10` with wrong password triggers `rateLimiter.recordFailure` and transitions to `{ ok: false, status: 429, retryAfterSec }` after limit; valid password clears failures and returns `{ ok: true, isLan: false }`.
   - `lanNoAuth: false` rejects `127.0.0.1` without password (`407`).
   - Unknown node → `404`; offline node → `502`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/httpForwardProxy.test.ts`
Expected: FAIL with cannot find module `../src/terminal/services/httpForwardProxy`.

- [ ] **Step 3: Add config fields to `config/default.ts` and implement pure helpers in `src/terminal/services/httpForwardProxy.ts`**

1. In `config/default.ts`, add `forwardProxyEnabled: boolean` and `forwardProxyLanNoAuth: boolean` to `HubConfig` and initialize them from `process.env.GT_FORWARD_PROXY_ENABLED !== 'false'` and `process.env.GT_FORWARD_PROXY_LAN_NO_AUTH !== 'false'`.
2. Create `src/terminal/services/httpForwardProxy.ts` implementing the exported pure functions matching the Interfaces block and spec Section 3 verbatim. Ensure IPv4 parsing strictly validates 4 decimal octets (`0..255`) and IPv6 checks normalize lowercase, strip `%zone`, and match `::1`, `fc00::/7` (first hex group `fc00..fdff`), and `fe80::/10` (first hex group `fe80..febf`).

- [ ] **Step 4: Run targeted test to verify it passes**

Run: `npm test -- tests/httpForwardProxy.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add config/default.ts src/terminal/services/httpForwardProxy.ts tests/httpForwardProxy.test.ts
git commit -m "feat(proxy): add Hub forward proxy config flags, LAN detection, and Basic auth routing"
```

---

### Task 3: Implement `HttpForwardProxy` Runtime (`CONNECT` + Plain HTTP) and Wire into `src/server/index.ts`

**Files:**
- Modify: `src/terminal/services/httpForwardProxy.ts`
- Modify: `src/server/index.ts:1-96`
- Test: `tests/httpForwardProxy.test.ts`

**Interfaces:**
- Consumes: `terminalProxyBridge.openLocalTcpStream`, `terminalProxyBridge.handleHttpProxyRequest` (Task 1); `authenticateForwardProxyRequest`, `parseConnectTarget`, `isForwardProxyRequest` (Task 2); `config.forwardProxyEnabled`, `config.forwardProxyLanNoAuth` (Task 2).
- Produces (exported from `src/terminal/services/httpForwardProxy.ts`):
  - `export interface HttpForwardProxyOptions { enabled?: boolean; lanNoAuth?: boolean; secretKey?: string; connectTimeoutMs?: number; proxyBridge?: typeof terminalProxyBridge; hostManager?: ForwardProxyAuthOptions['hostManager']; rateLimiter?: typeof loginRateLimiter; }`
  - `export class HttpForwardProxy { handleConnect(req: http.IncomingMessage, clientSocket: net.Socket, head: Buffer): void; handleHttpRequest(req: http.IncomingMessage, res: http.ServerResponse): void; closeAll(): void; getActiveConnectCount(): number; }`
  - `export function createHubHttpRequestHandler(appHandler: http.RequestListener, forwardProxy: HttpForwardProxy): http.RequestListener`
  - `export function setupHttpForwardProxy(server: http.Server, forwardProxyOrOptions?: HttpForwardProxy | HttpForwardProxyOptions): HttpForwardProxy`

- [ ] **Step 1: Add failing end-to-end integration tests in `tests/httpForwardProxy.test.ts`**

Spin up a real local `http.Server` (using `createHubHttpRequestHandler` + `setupHttpForwardProxy`), a real `TerminalProxyBridge`, a mock Agent (control WS + `agent-data-ws` pool), and a real local echo TCP/HTTP target server on `127.0.0.1:0`. Test:
1. **LAN `CONNECT` happy path + `head` bytes + `agent-data-ws` routing**: raw TCP client sends `CONNECT 127.0.0.1:<targetPort> HTTP/1.1` with `Proxy-Authorization: Basic base64("node-a:")` plus trailing `head` bytes; verifies `HTTP/1.1 200 Connection Established`, `head` and subsequent bidirectional chunks relay over `agent-data-ws` (not control WS), and clean close removes stream from bridge and `getActiveConnectCount() === 0`.
2. **CONNECT error & lifecycle cases (pins Review Focus #3 & #4)**:
   - Backpressure (Review Focus #3): simulate `agentDataWs.bufferedAmount = 600 * 1024`; sending data (and also testing initial `head` triggering backpressure) pauses `clientSocket`, and dropping `bufferedAmount` to `0` resumes `clientSocket` and finishes delivery.
   - Early client disconnect (Review Focus #4): destroy `clientSocket` before Agent sends `proxy_tcp_connected`; verifies Hub sends `proxy_tcp_close` to Agent and clears active stream.
   - Connect timeout (`connectTimeoutMs: 60`): Agent never replies `proxy_tcp_connected` → client receives `HTTP/1.1 504 Gateway Timeout` and Hub sends `proxy_tcp_close`.
   - Agent connect rejection (`code: 'ECONNREFUSED'` → `502`, `code: 'EACCES'` → `403`, `code: 'ETIMEDOUT'` → `504`).
   - Data channel disconnect mid-tunnel closes client socket cleanly.
   - Invalid target (`CONNECT bad:99999`) → `400`, missing auth → `407` with `Proxy-Authenticate: Basic realm="gt-hub"`, disabled (`enabled: false`) → `405`.
3. **Plain HTTP forward proxy end-to-end (pins Review Focus #5)**:
   - LAN `GET http://127.0.0.1:<targetPort>/hello?a=1` with `Proxy-Authorization: Basic base64("node-a:")` and custom headers `X-Custom-Token: abc`, `X-GT-Custom: keep-me`: verifies target receives `GET /hello?a=1`, `X-Custom-Token: abc`, `X-GT-Custom: keep-me`, NO `Proxy-Authorization` or `Proxy-Connection`, and client response contains upstream body without Hub Express headers (`x-content-type-options`, `content-security-policy`).
   - Streaming `POST http://127.0.0.1:<targetPort>/echo` relays request body and response body accurately.
   - Disabled (`enabled: false`) absolute URI request returns `400` JSON without falling through to Express.
   - Regular `GET /health` still dispatches to Express `app` untouched.
4. **Graceful shutdown**: `forwardProxy.closeAll()` destroys active `CONNECT` sockets and drops `getActiveConnectCount()` to `0`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/httpForwardProxy.test.ts`
Expected: FAIL because `HttpForwardProxy`, `createHubHttpRequestHandler`, and `setupHttpForwardProxy` are not defined.

- [ ] **Step 3: Implement `HttpForwardProxy` in `src/terminal/services/httpForwardProxy.ts` and wire into `src/server/index.ts`**

1. In `src/terminal/services/httpForwardProxy.ts`:
   - Implement `HttpForwardProxy` per Spec Sections 2.1, 4.2, 4.3:
     - Raw socket error writer `writeRawHttpResponse(socket, status, reason, extraHeaders?)` that guards `!socket.destroyed && socket.writable`.
     - `handleConnect`: checks `enabled` (`405`), parses target (`400`), authenticates (`407`/`429`/`404`/`502`), configures `setNoDelay(true)` + `setKeepAlive(true, 10000)`, tracks socket in `activeConnectSockets`, pauses socket until `onConnected`, enforces `connectTimeoutMs` (default `15000`, `.unref()`), handles `head` backpressure + `data` backpressure (`512 KiB` pause / `128 KiB` resume on `10ms` `.unref()` poll), and cleans up timers/streams on all close/error paths.
     - `handleHttpRequest`: checks `enabled` (`400` JSON), validates `new URL(req.url)` (`http:`/`https:`, else `400`), authenticates (`407` with `Proxy-Authenticate: Basic realm="gt-hub"`, `429` with `Retry-After`, `404`, `502`), and delegates to `proxyBridge.handleHttpProxyRequest(req, res, { hostId: auth.canonicalHostId, targetUrl: parsed.toString(), preserveCustomHeaders: true })`.
     - `closeAll()`: destroys all sockets in `activeConnectSockets` and clears the set.
   - Implement `createHubHttpRequestHandler(appHandler, forwardProxy)`: checks `isForwardProxyRequest(req)` -> `forwardProxy.handleHttpRequest(req, res)`, otherwise `appHandler(req, res)`.
   - Implement `setupHttpForwardProxy(server, options)`: instantiates `HttpForwardProxy`, attaches `server.on('connect', ...)`, and returns the instance.
2. In `src/server/index.ts`:
   - Instantiate `forwardProxy = new HttpForwardProxy({ enabled: config.forwardProxyEnabled, lanNoAuth: config.forwardProxyLanNoAuth })`.
   - Create `server = http.createServer(createHubHttpRequestHandler(app, forwardProxy))` and call `setupHttpForwardProxy(server, forwardProxy)`.
   - In `gracefulShutdown`, call `forwardProxy.closeAll()` right alongside `wss.closeAllClients(...)`.
   - On `server.listen`, log forward proxy status (`HTTP/HTTPS forward proxy ... (LAN no-auth: ...)`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `npm test -- tests/httpForwardProxy.test.ts tests/proxyDataChannels.test.ts tests/proxyHub.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add src/terminal/services/httpForwardProxy.ts src/server/index.ts tests/httpForwardProxy.test.ts
git commit -m "feat(proxy): implement Hub-direct HTTP/HTTPS forward proxy on main server port"
```

---

### Task 4: Web UI Direct Proxy Quick-Copy Button & Utility

**Files:**
- Create: `frontend/src/utils/directProxyUrl.ts`
- Modify: `frontend/src/components/terminal/TerminalProxyView.tsx:297-312,710-740`
- Modify: `frontend/src/i18n/locales/zh.ts:460-470`
- Modify: `frontend/src/i18n/locales/en.ts:458-468`
- Test: `tests/proxyUi.test.ts`

**Interfaces:**
- Produces (exported from `frontend/src/utils/directProxyUrl.ts`):
  - `export function isLanHostname(hostname: string): boolean`
  - `export function buildDirectProxyUrl(options: { hostId: string; host: string; hostname: string; adminKey?: string }): { url: string; displayUrl: string; isLan: boolean }`

- [ ] **Step 1: Add failing tests to `tests/proxyUi.test.ts`**

Add tests in `tests/proxyUi.test.ts`:
1. Import `buildDirectProxyUrl` from `../frontend/src/utils/directProxyUrl`:
   - LAN hosts (`localhost`, `127.0.0.1`, `192.168.1.10`, `10.0.0.5`, `172.16.0.2`, `100.64.0.1`, `[::1]`): returns `isLan: true` and passwordless `url === 'http://my-node@192.168.1.10:8000'` even when `adminKey` is provided.
   - Public host (`hub.example.com`, `203.0.113.5`) with `adminKey: 'p@ss:1'`: returns `isLan: false`, `url === 'http://my-node:p%40ss%3A1@hub.example.com:8000'`, and masked `displayUrl === 'http://my-node:***@hub.example.com:8000'`.
   - Public host without `adminKey`: returns `url === 'http://my-node@hub.example.com:8000'`, `displayUrl === url`.
   - Special characters in `hostId` (`my node/1`) are `encodeURIComponent`-encoded.
2. Source integration assertions: `TerminalProxyView.tsx` imports `buildDirectProxyUrl` and renders `data-testid="proxy-copy-direct-proxy-btn"`; both `zh.ts` and `en.ts` define `copyDirectProxy`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: FAIL because `frontend/src/utils/directProxyUrl.ts` does not exist yet.

- [ ] **Step 3: Implement `directProxyUrl.ts`, i18n labels, and `TerminalProxyView.tsx` button**

1. Create `frontend/src/utils/directProxyUrl.ts` implementing `isLanHostname` and `buildDirectProxyUrl` per Spec Section 6.
2. Add `copyDirectProxy: '复制直连代理'` to `frontend/src/i18n/locales/zh.ts` and `copyDirectProxy: 'Copy Direct Proxy'` to `frontend/src/i18n/locales/en.ts`.
3. In `frontend/src/components/terminal/TerminalProxyView.tsx`:
   - Import `buildDirectProxyUrl` from `../../utils/directProxyUrl`.
   - Add `handleCopyDirectProxy` calling `buildDirectProxyUrl({ hostId: activeHostId, host: window.location.host, hostname: window.location.hostname, adminKey: adminKey || getStoredAdminKey() || undefined })`, writing `url` to clipboard, setting `copiedCli('direct-proxy')`, and showing toast `${t('proxy.copied', '已复制')}: ${displayUrl}`.
   - Render `<button type="button" data-testid="proxy-copy-direct-proxy-btn" ...>` next to `proxy-copy-proxy-btn` using `t('proxy.copyDirectProxy', '复制直连代理')`.

- [ ] **Step 4: Run UI tests to verify they pass**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/utils/directProxyUrl.ts frontend/src/components/terminal/TerminalProxyView.tsx frontend/src/i18n/locales/zh.ts frontend/src/i18n/locales/en.ts tests/proxyUi.test.ts
git commit -m "feat(ui): add one-click direct Hub proxy URL copy button in TerminalProxyView"
```

---

### Task 5: End-to-End Verification, Typecheck & Build

**Files:**
- Test: `tests/httpForwardProxy.test.ts`, `tests/proxyDataChannels.test.ts`, `tests/proxyHub.test.ts`, `tests/proxyCli.test.ts`, `tests/proxyPhase2.test.ts`, `tests/proxyUi.test.ts`

- [ ] **Step 1: Run full proxy test suite**

Run: `npm test -- tests/httpForwardProxy.test.ts tests/proxyDataChannels.test.ts tests/proxyHub.test.ts tests/proxyCli.test.ts tests/proxyPhase2.test.ts tests/proxyUi.test.ts`
Expected: All suites PASS with 0 open-handle warnings.

- [ ] **Step 2: Run TypeScript typecheck and full build**

Run: `npm run typecheck && npm run build`
Expected: Exit code `0` (backend, frontend, and CLI bundle all build cleanly).

- [ ] **Step 3: Inspect `git status` and `git log --oneline -n 6`**

Verify working tree is clean and commits are atomic and descriptive.
