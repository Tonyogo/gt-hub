# Hub-Direct HTTP/HTTPS Forward Proxy Design

**Date:** 2026-12-16
**Status:** Approved for Spec Review

## 1. Overview & Motivation

Currently, using a remote `gt` Agent as an HTTP/HTTPS forward proxy requires running the `gt proxy <node> -p 1080` CLI on the client machine:

```text
Client (Browser/curl) -> local gt CLI -> WS (/api/terminal/proxy-ws) -> gt-hub -> WS (agent-data-ws pool) -> Agent -> Target
```

This adds an extra process, an extra client-to-Hub WebSocket encapsulation hop, and forces every client device (browsers, servers, phones, containers) to install and run the `gt` CLI.

Meanwhile, `gt-hub` already maintains the multiplexed `agent-data-ws` data-channel pool and supports both HTTP request forwarding (`proxy_http_start` / `PROXY_HTTP_RES_BODY`) and raw TCP stream tunneling (`proxy_tcp_connect` / `PROXY_TCP_DATA`).

This design embeds a standard **HTTP/HTTPS forward proxy** directly into `gt-hub` on its existing HTTP server port (`PORT`, default `8000`), removing the local CLI and `proxy-ws` hop completely:

```text
Client (Browser/curl/http_proxy) -> gt-hub (:PORT) -> WS (agent-data-ws pool) -> Agent -> Target
```

### Goals
- Support standard HTTP forward proxy requests (absolute-form URI: `GET http://...`, `POST http://...`, etc.) and HTTPS `CONNECT` tunneling directly on the Hub's main port.
- Route requests to any online Agent node via standard `Proxy-Authorization: Basic` username (`nodeName` or `hostId`).
- Allow **passwordless access from LAN / loopback clients** (`http://<node>@hub:8000`) while enforcing **`adminSecretKey` authentication + rate limiting** for non-LAN clients (`http://<node>:<GT_KEY>@hub:8000`).
- Reuse `TerminalProxyBridge` and its `agent-data-ws` pool in-process with **zero protocol changes** required in Rust `gt-client` or Node Agent.
- Expose a one-click copy button in `TerminalProxyView` for the direct proxy URL.

### Non-Goals
- SOCKS5 proxy support or dedicated separate proxy listening ports (can be added later without changing the `TerminalProxyBridge` abstraction introduced here).
- Per-node scoped proxy tokens or UI-managed default exit node fallback (clients always specify the target node via Basic auth username).
- L7 reverse-proxy (`Nginx`/`Cloudflare`) `CONNECT` tunneling (standard HTTP reverse proxies reject `CONNECT`; clients using HTTPS `CONNECT` connect directly to the Hub port or via an L4 TCP proxy).

---

## 2. Architecture & Request Dispatch

A new focused module `src/terminal/services/httpForwardProxy.ts` owns HTTP/HTTPS forward proxy parsing, authentication, LAN detection, `CONNECT` tunneling, and lifecycle tracking.

### 2.1 Coexistence on Hub's Main `http.Server` (`src/server/index.ts`)

`src/server/index.ts` creates the HTTP server with a lightweight request dispatcher before passing normal requests to Express `app`:

```text
Incoming TCP connection on PORT (e.g. 8000)
   │
   ├─ Method = CONNECT ───────────────► server.on('connect') ──► HttpForwardProxy.handleConnect()
   │                                                                    │
   │                                                                    ▼
   │                                                       TerminalProxyBridge.openLocalTcpStream()
   │
   ├─ Method != CONNECT & absolute URI ► request dispatcher ───► HttpForwardProxy.handleHttpRequest()
   │   (req.url starts with http:// or https://)                        │
   │                                                                    ▼
   │                                                       TerminalProxyBridge.handleHttpProxyRequest()
   │
   ├─ Upgrade: websocket ─────────────► server.on('upgrade') ──► setupTerminalWebSocket() (unchanged)
   │
   └─ Normal origin-form URI (/...) ──► Express app (unchanged)
```

- **Why intercept before Express?**
  - `CONNECT` never enters Express in Node.js (`http.Server` emits `'connect'` separately).
  - Intercepting absolute-form URIs (`/^https?:\/\//i.test(req.url)`) before `app(req, res)` prevents Express middlewares (`X-Content-Type-Options`, `Referrer-Policy`, `CSP`, `compression`, `express.json`) from mutating proxied upstream headers or consuming request bodies.
- **Disabled behavior (`GT_FORWARD_PROXY_ENABLED=false`)**:
  - `CONNECT` responds with `HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n` and destroys the socket.
  - Absolute-form URI requests respond with `400 Bad Request` JSON (`{ error: 'HTTP forward proxy is disabled' }`) instead of falling through to SPA fallback.

---

## 3. Authentication, LAN Detection & Node Routing

Both `handleConnect` and `handleHttpRequest` call a shared synchronous authenticator `authenticateForwardProxyRequest(req, options)`.

### 3.1 `Proxy-Authorization` Parsing

- Reads `req.headers['proxy-authorization']`.
- Requires scheme `Basic` (case-insensitive) followed by base64-encoded `<username>:<password>` (or `<username>` without colon).
- Splits on the **first** `:` so passwords containing `:` remain intact.
- Username normalization: trim whitespace; if raw lookup fails in `terminalHostManager`, also try `decodeURIComponent(username)` (wrapped in `try/catch`) so URL-encoded node names work seamlessly.
- Missing header, invalid Basic format, or empty username returns:
  - Status `407 Proxy Authentication Required`
  - Header `Proxy-Authenticate: Basic realm="gt-hub"`
  - **Does not increment `loginRateLimiter`**, because standard HTTP proxy clients (browsers, `curl --proxy-anyauth`, etc.) routinely probe once without credentials and resend `Proxy-Authorization` after receiving `407`.

### 3.2 LAN Detection (`isLanClientAddress`)

- Reads **only** `req.socket?.remoteAddress` — **never** `X-Forwarded-For` or `Forwarded` headers — so external clients cannot spoof a private IP to bypass authentication.
- Strips IPv4-mapped IPv6 prefix `::ffff:` (case-insensitive) and IPv6 zone suffix (`%eth0`) before evaluation.
- Addresses classified as LAN (`true`):
  - **IPv4**:
    - `127.0.0.0/8` (loopback)
    - `10.0.0.0/8` (RFC 1918)
    - `172.16.0.0/12` (RFC 1918: `172.16.0.0` – `172.31.255.255`)
    - `192.168.0.0/16` (RFC 1918)
    - `169.254.0.0/16` (link-local)
    - `100.64.0.0/10` (RFC 6598 CGNAT / Tailscale: `100.64.0.0` – `100.127.255.255`)
  - **IPv6**:
    - `::1` (loopback)
    - `fc00::/7` (`fc00::` – `fdff::`, Unique Local Address)
    - `fe80::/10` (`fe80::` – `febf::`, Link-Local)
- Empty, malformed, or any other address returns `false` (treated as public/WAN).

### 3.3 Password Enforcement & Rate Limiting

- **When `lanNoAuthEnabled === true && isLanClientAddress(remoteAddress)`**:
  - Password validation is skipped. `http://<node>@hub:8000` (empty password) succeeds immediately.
- **Otherwise (non-LAN source, or `GT_FORWARD_PROXY_LAN_NO_AUTH=false`)**:
  - Rate-limit key is the normalized `remoteAddress` (never `X-Forwarded-For`).
  - If `loginRateLimiter.isRateLimited(clientIp).limited` is true, return `429 Too Many Requests` with `Retry-After`.
  - If `config.adminSecretKey` is non-empty, validate `password` via `safeCompareSecret(password, config.adminSecretKey)`.
  - On mismatch: call `loginRateLimiter.recordFailure(clientIp)` and return `407 Proxy Authentication Required` with `Proxy-Authenticate: Basic realm="gt-hub"`.
  - On match: call `loginRateLimiter.clear(clientIp)`.

### 3.4 Target Agent Resolution

- Resolves `username` via `terminalHostManager.resolveCanonicalHostId(username)` (trying raw value first, then `decodeURIComponent` fallback).
- Lookup failure (unknown host) → `404 Not Found`.
- Host exists but offline (`host.status !== 'online'` or control WS not `OPEN`) → `502 Bad Gateway`.

---

## 4. Data Plane & `TerminalProxyBridge` Refactoring

### 4.1 Decoupling `ActiveTcpStreamState` via `TcpStreamConsumer`

In `src/terminal/services/terminalProxyBridge.ts`, replace direct `cliWs` coupling in TCP stream event delivery with a minimal consumer interface:

```ts
export interface TcpStreamConsumer {
  onConnected?: () => void;
  onData: (payload: Buffer, rawBuf?: Buffer) => void;
  onClose: (error?: string, code?: string) => void;
}

export interface LocalTcpStreamHandle {
  streamId: string;
  write: (chunk: Buffer) => boolean;
  getBufferedAmount: () => number;
  close: () => void;
}

export type OpenLocalTcpStreamResult =
  | { ok: true; handle: LocalTcpStreamHandle }
  | { ok: false; status: number; error: string; code: string };
```

- `ActiveTcpStreamState` holds `consumer: TcpStreamConsumer` and optional `cliWs?: any` (populated only for `/api/terminal/proxy-ws` CLI connections so `cliToTcpStreams` cleanup and ownership checks stay intact).
- **Existing `handleCliConnection` (`proxy-ws`)**: wraps `ws` in a `TcpStreamConsumer` that sends `proxy_tcp_connected`, zero-copy relays `rawBuf ?? encodeBinaryPacket(...)` on `onData`, and sends `proxy_tcp_close` on `onClose`. Zero behavioral change for `gt proxy` / `gt forward`.
- **New `openLocalTcpStream(hostId, targetHost, targetPort, consumer)`**:
  - Validates `targetHost` (non-empty string) and `targetPort` (integer `1..65535`); returns `{ ok: false, status: 400, code: 'EINVAL', ... }` on invalid input.
  - Resolves canonical host and verifies agent online status (`404` if not found, `502` if offline).
  - Selects the least-loaded `agent-data-ws` via `selectAgentChannelForProxy(canonicalHostId)` (falling back to control `agentWs`).
  - Generates a unique stream ID (`lpx-<timestamp>-<random>`), registers it in `activeTcpStreams`, `hostToTcpStreams`, and `dataChannel.tcpStreams`, and sends `proxy_tcp_connect` on the sticky `targetAgentWs`.
  - `handle.write(chunk)` chunks payloads into `<= 32 KiB` `PROXY_TCP_DATA` binary frames via `sendChunked(...)`, and returns `false` if `targetAgentWs.bufferedAmount >= 512 * 1024` (backpressure signal).
  - `handle.close()` is idempotent: removes the stream from all maps and sends `proxy_tcp_close` to `targetAgentWs` if open.
- **Unified cleanup**: `handleAgentBinaryFrame`, `handleAgentControlMessage`, `handleAgentDataChannelDisconnected`, and `handleAgentDisconnected` all dispatch through `state.consumer`, guaranteeing clean teardown of Hub-direct streams on Agent or data-channel disconnects.

### 4.2 HTTPS `CONNECT` Tunnel (`HttpForwardProxy.handleConnect`)

1. **Target parsing (`parseConnectTarget(req.url)`)**:
   - Handles `hostname:port`, IPv4 `1.2.3.4:443`, bracketed IPv6 `[::1]:443`, and host-only (defaults to port `443`).
   - Validates non-empty host and integer port in `1..65535`; rejects malformed targets with `HTTP/1.1 400 Bad Request`.
2. **Socket configuration**:
   - Enables `clientSocket.setNoDelay(true)` and `clientSocket.setKeepAlive(true, 10000)`.
   - Tracks socket in `activeConnectSockets: Set<net.Socket>` (removed on `'close'`), allowing `closeAll()` during `gracefulShutdown()`.
3. **Handshake phase (`connectTimeoutMs`, default `15000` ms)**:
   - Calls `clientSocket.pause()` while awaiting `onConnected` so data is not lost or buffered unboundedly before the tunnel opens.
   - If the client closes or errors before `onConnected`, clears timers and calls `handle.close()` to release the upstream Agent socket.
   - If the timer fires before `onConnected`, calls `handle.close()`, writes `HTTP/1.1 504 Gateway Timeout\r\nConnection: close\r\n\r\n`, and destroys `clientSocket`.
   - If `onClose(error, code)` fires before `200 Connection Established` is written: maps `ETIMEDOUT -> 504`, `EACCES -> 403`, others `-> 502`, writes the raw HTTP error response, and destroys `clientSocket`.
4. **Established relay & backpressure**:
   - On `onConnected`: clears the connect timer, marks `established = true`, writes `HTTP/1.1 200 Connection Established\r\n\r\n`, and flushes any initial `head` buffer via `handle.write(head)`. If `head` triggers backpressure (`!handle.write(head)`), keeps `clientSocket` paused until the drain poll drops below `128 KiB`; otherwise resumes `clientSocket`.
   - **Client -> Agent**: on `clientSocket.on('data', chunk)`, calls `const ok = handle.write(chunk)`. If `!ok`, pauses `clientSocket` and starts a `10ms` `.unref()` polling timer checking `handle.getBufferedAmount() < 128 * 1024`, resuming `clientSocket` once drained.
   - **Agent -> Client**: on `onData(payload)`, writes `payload` to `clientSocket` if writable and not destroyed.
   - **Close / Error**: on `onClose(error)` after `established === true`, clears timers and calls `clientSocket.end()` (or `clientSocket.destroy()` if error/not writable). On `clientSocket` `'close'`/`'error'`, clears timers and calls `handle.close()`.

### 4.3 Plain HTTP Forward Proxy (`HttpForwardProxy.handleHttpRequest`)

- Parses `req.url` with `new URL(req.url)` and verifies `protocol === 'http:' || protocol === 'https:'` (otherwise returns `400 Bad Request`).
- Delegates directly to `terminalProxyBridge.handleHttpProxyRequest(req, res, { hostId, targetUrl: parsedUrl.toString(), preserveCustomHeaders: true })`.
- **Express-free `http.ServerResponse` compatibility in `TerminalProxyBridge`**:
  - Update `handleHttpProxyRequest` signature from `(req: Request, res: Response, ...)` to `(req: http.IncomingMessage, res: http.ServerResponse, ...)`.
  - Replace all `res.status(code).json(payload)` calls inside `TerminalProxyBridge` with a small helper `writeJsonResponse(res, statusCode, payload)` using standard `res.writeHead` + `res.end(JSON.stringify(payload))`.
  - Add optional `preserveCustomHeaders?: boolean` to `HttpProxyRequestOptions`:
    - When `false` (default, `/api/proxy/*` reverse proxy): preserves existing behavior (strips `HOP_BY_HOP_HEADERS`, `x-admin-key`, `x-gt-*`, and `gt_proxy_session` cookie).
    - When `true` (forward proxy): strips `HOP_BY_HOP_HEADERS` (including `proxy-authorization`, `proxy-connection`, `proxy-authenticate`) and `gt_proxy_session` cookie, while forwarding arbitrary application headers untouched.

---

## 5. Configuration & Graceful Shutdown

### 5.1 Environment Variables (`config/default.ts`)

Add two boolean properties to `HubConfig` and `config`:
- `forwardProxyEnabled: process.env.GT_FORWARD_PROXY_ENABLED !== 'false'` (default: `true`)
- `forwardProxyLanNoAuth: process.env.GT_FORWARD_PROXY_LAN_NO_AUTH !== 'false'` (default: `true`)

`src/server/index.ts` logs the active forward proxy status on startup:
```text
HTTP/HTTPS forward proxy enabled on main port (LAN no-auth: enabled|disabled)
```

### 5.2 Graceful Shutdown (`src/server/index.ts`)

`gracefulShutdown()` calls `forwardProxy.closeAll()` alongside `wss.closeAllClients(...)` so active `CONNECT` tunnels are closed cleanly before `server.close()`.

---

## 6. Frontend UI (`TerminalProxyView.tsx` & i18n)

- Export a pure helper `buildDirectProxyUrl(options: { hostId: string; host: string; hostname: string; adminKey?: string })`:
  - Returns `{ url: string; displayUrl: string; isLan: boolean }`.
  - Determines `isLan` from `hostname` (`localhost`, `127.*`, `10.*`, `172.16-31.*`, `192.168.*`, `169.254.*`, `100.64-127.*`, `::1`, `[::1]`).
  - When `isLan` is true (or `adminKey` is empty): `url = http://${encodeURIComponent(hostId)}@${host}`, `displayUrl = url`.
  - When `isLan` is false and `adminKey` is present: `url = http://${encodeURIComponent(hostId)}:${encodeURIComponent(adminKey)}@${host}`, `displayUrl = http://${encodeURIComponent(hostId)}:***@${host}` (clipboard receives full usable URL; toast displays masked `displayUrl`).
- In `TerminalProxyView.tsx`, add a quick-copy button next to `复制 gt proxy`:
  - `data-testid="proxy-copy-direct-proxy-btn"`
  - Labels in `frontend/src/i18n/locales/zh.ts` (`proxy.copyDirectProxy: '复制直连代理'`) and `en.ts` (`proxy.copyDirectProxy: 'Copy Direct Proxy'`).

---

## 7. Testing Strategy

1. **New backend suite `tests/httpForwardProxy.test.ts`**:
   - **Unit tests**:
     - `isLanClientAddress()` across IPv4 loopback, RFC1918 boundaries (`172.15.x` vs `172.16.x` vs `172.31.x` vs `172.32.x`), `100.64.0.0/10` boundaries, link-local, IPv6 `::1`/`fc00::/7`/`fe80::/10`, `::ffff:` mapped addresses, zone IDs, and public IPs.
     - `parseProxyAuthorization()` (missing, non-Basic, empty user, empty password, password containing `:`, URL-encoded username).
     - `parseConnectTarget()` (domain:port, IPv4:port, IPv6 `[::1]:443`, default port 443, invalid port / empty host).
   - **End-to-end integration tests** (real `http.Server` + `setupHttpForwardProxy` + `TerminalProxyBridge` + mock Agent control WS & `agent-data-ws` + real local TCP/HTTP target server):
     - LAN client (`127.0.0.1`) with `http://<node>@hub` (no password) succeeds for both `CONNECT` and plain HTTP `GET`/`POST`.
     - Missing `Proxy-Authorization` or empty username returns `407` with `Proxy-Authenticate: Basic realm="gt-hub"` and does not trigger rate limiting.
     - Simulated public client (`remoteAddress = '203.0.113.10'`) with spoofed `X-Forwarded-For: 127.0.0.1` is still rejected with `407` when password is missing/wrong, rate-limited with `429` after repeated failures, and allowed with correct `adminSecretKey`.
     - `lanNoAuth: false` enforces password even from `127.0.0.1`.
     - `enabled: false` returns `405` for `CONNECT` and `400` for absolute-URI HTTP requests.
     - `CONNECT` relays `head` bytes and bidirectional streaming payloads through `agent-data-ws` pool; handles unknown node (`404`), offline node (`502`), Agent connect error (`502`), connect timeout (`504`), early client disconnect (`proxy_tcp_close` sent to Agent), data channel drop, and high-watermark backpressure (`pause`/`resume`).
     - Plain HTTP `GET`/`POST` streams through `handleHttpProxyRequest`, strips `Proxy-Authorization`, preserves custom headers, does not inject Hub Express security headers, and leaves `/health` and `/api/*` unaffected.
2. **Frontend & regression tests**:
   - Extend `tests/proxyUi.test.ts` to cover `buildDirectProxyUrl()` (LAN passwordless, WAN keyed + masked toast display, special-char encoding) and the `proxy-copy-direct-proxy-btn` button.
   - Run existing proxy regression suites: `tests/proxyDataChannels.test.ts`, `tests/proxyHub.test.ts`, `tests/proxyCli.test.ts`, `tests/proxyPhase2.test.ts`, `tests/proxyUi.test.ts`.
