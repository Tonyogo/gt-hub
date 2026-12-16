# Network Proxy Page Redesign

**Date:** 2026-12-17
**Status:** Approved for Spec Review

## 1. Overview & Motivation

The current Network Proxy tab (`frontend/src/components/terminal/TerminalProxyView.tsx`, 1,435 lines) packs five distinct concerns into one monolithic component: direct proxy URL bar, discovered listening ports + CLI shortcuts, tunnel speedtest, outbound connectivity probes, and a full HTTP Request Debugger with cURL import. Because the low-frequency HTTP Request Debugger occupies 7 of 12 desktop columns, the highest-frequency workflows—connecting to the Hub-direct HTTP/HTTPS forward proxy and forwarding agent listening ports—are crowded into a dense top strip.

This redesign removes the frontend HTTP Request Debugger UI and re-architects the page around a clear primary/secondary hierarchy (**Option A**):

1. **Primary (Top Full-Width Hero)**: **Hub-Direct HTTP/HTTPS Proxy Card** — full-width entry point with 4 quick-switchable formats (`Proxy URL`, `Shell export`, `cURL`, `Client Fields`), LAN/WAN auth status badge, one-click copy with WAN secret masking, and a secondary `gt proxy` CLI fallback.
2. **Primary (Bottom Left, 7/12 cols)**: **Listening Ports & Port Forwarding Panel** — searchable structured list of ports discovered on the selected Agent with one-click `gt forward` copy per port.
3. **Secondary (Bottom Right, 5/12 cols)**: **Tunnel Diagnostics Panel** — compact tunnel latency/bandwidth speedtest (`2×2` KPI cards) stacked above Agent outbound connectivity probes.

### Goals
- Remove the frontend HTTP Request Debugger UI (while leaving backend `/api/proxy/:hostId/request` and `frontend/src/utils/curlParser.ts` intact for backward compatibility).
- Decompose `TerminalProxyView.tsx` into focused, independently understandable components under `frontend/src/components/terminal/proxy/`.
- Provide complete, copy-ready direct proxy snippets (`URL`, `Shell export`, `cURL`, and raw `Server / Port / Username / Password` fields for browser/OS/mobile proxy settings).
- Upgrade listening port discovery from a single truncated horizontal chip row into a filterable, readable port list.
- Preserve strict Obsidian Azure Light/Dark theme consistency and clean mobile responsiveness.

### Non-Goals
- Backend API changes (all existing `/api/proxy/:hostId/ports`, `/speedtest/*`, and `/request` endpoints stay unchanged).
- Changes to `UnifiedTerminalView.tsx`, `TerminalProxyHandle` (`{ refresh: () => void }`), or `TerminalProxyViewProps`.
- Adding SOCKS5 or live proxy connection telemetry.

---

## 2. Architecture & Component Decomposition

```text
frontend/src/
├── utils/
│   └── directProxyUrl.ts                     # Pure URL / export / cURL / client-field builders
└── components/terminal/
    ├── TerminalProxyView.tsx                 # Thin orchestrator (empty/offline state, layout, ToastPortal, copy helper, refresh handle)
    └── proxy/
        ├── DirectProxyHeroCard.tsx           # Top full-width Hub-direct HTTP/HTTPS proxy card
        ├── ListeningPortsPanel.tsx           # Left 7-col searchable listening port list + gt forward shortcuts
        └── TunnelDiagnosticsPanel.tsx        # Right 5-col tunnel speedtest + outbound connectivity probe
```

### 2.1 Public Contract (Unchanged)
`TerminalProxyView.tsx` continues to export:
- `ListeningPortInfo`
- `TargetProbeResult`
- `TerminalProxyHandle` (`{ refresh: () => void }`)
- `TerminalProxyViewProps` (`{ adminKey?, activeHostId?, isConnected?, onRequestAddNode?, isActive? }`)
- `TerminalProxyView` (`React.forwardRef`)

### 2.2 Layout & Responsive Behavior
- **Desktop (`lg+`)**:
  - Outer flex column (`flex-1 min-h-0 flex flex-col bg-[var(--bg-canvas)] text-[var(--text-primary)] lg:overflow-hidden`).
  - Top full-width `DirectProxyHeroCard` (`shrink-0`, padded inside the page container).
  - Below: `flex-1 min-h-0 grid grid-cols-1 lg:grid-cols-12 gap-3` with `ListeningPortsPanel` in `lg:col-span-7` and `TunnelDiagnosticsPanel` in `lg:col-span-5`. Both lower panels scroll independently inside their own cards/columns without pushing the hero card off-screen.
- **Mobile (`< lg`)**:
  - `DirectProxyHeroCard` stays visible at the top so proxy credentials can always be copied immediately.
  - A compact two-tab switcher toggles between **Listening Ports** (`data-testid="mobile-tab-ports"`) and **Speedtest & Probe** (`data-testid="mobile-tab-diagnostics"`).
- **Empty / Offline State**:
  - When `!activeHostId` or `!isConnected`, renders `TerminalEmptyState` exactly as before with `onRequestAddNode` CTA.

### 2.3 Visual System
- Strictly uses existing Obsidian Azure semantic CSS variables (`--bg-canvas`, `--bg-surface`, `--bg-surface-sub`, `--bg-control`, `--border-subtle`, `--text-primary`, `--text-secondary`, `--text-muted`, `--accent-*`, `--status-*`) and utility primitives (`ui-card`, `ui-card-sub`, `ui-input`, `ui-btn-primary`, `ui-btn-secondary`, `ui-badge-success`, `ui-badge-danger`, `tabular-nums`).
- Zero hardcoded `indigo-*` or `slate-*` utility classes. Works cleanly in both Light and Dark themes and when embedded inside `app-hub`.

---

## 3. Panel Specifications

### 3.1 `DirectProxyHeroCard` (`frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx`)

- **Container**: `data-testid="proxy-direct-hero"` using `ui-card` with subtle accent border (`border-[var(--accent-soft-border)]`).
- **Header row**:
  - Left: `Globe` icon + title (`Hub 直连 HTTP/HTTPS 代理` / `Hub Direct HTTP/HTTPS Proxy`) + mode badge:
    - LAN (`isLan === true`): green status badge (`内网免密` / `LAN No-Auth`)
    - WAN (`isLan === false`): accent badge (`密钥鉴权` / `Key Auth`)
  - Right: segmented format tabs (`url` | `export` | `curl` | `fields`):
    - `data-testid="direct-proxy-mode-url"` (`代理地址` / `Proxy URL`)
    - `data-testid="direct-proxy-mode-export"` (`Shell export`)
    - `data-testid="direct-proxy-mode-curl"` (`cURL`)
    - `data-testid="direct-proxy-mode-fields"` (`客户端参数` / `Client Fields`)
- **Body**:
  - For `url`, `export`, and `curl` modes: a clean full-width monospace bar (`bg-[var(--bg-surface-sub)] border border-[var(--border-subtle)]`) showing the masked display string (`displayUrl` / `displayCommand`), clickable to copy the real value, paired with:
    - Primary copy button (`data-testid="proxy-copy-direct-proxy-btn"`, copies active mode's real text; toast displays masked value).
    - Secondary fallback button (`data-testid="proxy-copy-proxy-btn"`, copies `gt proxy <activeHostId> -p 1080`, tooltip explains fallback when behind an L7 reverse proxy).
  - For `fields` mode: a responsive 4-tile grid (`grid-cols-2 lg:grid-cols-4 gap-2`, `data-testid="direct-proxy-fields-grid"`) displaying:
    1. **Server** (`fields.server`) — click to copy
    2. **Port** (`fields.port`) — click to copy
    3. **Username** (`fields.username`) — click to copy
    4. **Password** — when `isLan` is true, displays `无需密码` / `Not required` (non-copyable muted state); when WAN with key, displays `***` and copies real `fields.password` on click (toast confirms copy without exposing plaintext secret); when WAN without key, displays `--`.
    - Also includes the secondary `gt proxy` fallback button (`data-testid="proxy-copy-proxy-btn"`) and a primary "Copy URL" action (`data-testid="proxy-copy-direct-proxy-btn"`) in the footer/header so testids and quick copy stay consistent across all modes.

### 3.2 `ListeningPortsPanel` (`frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx`)

- **Header**:
  - Left: `Server` icon + title (`节点监听端口与转发` / `Listening Ports & Forwarding`) + count pill (`listeningPorts.length`).
  - Right: refresh button (`data-testid="proxy-ports-refresh-btn"`) + default `gt forward` template button (`data-testid="proxy-copy-forward-btn"`, copies `gt forward <activeHostId> 8000:8000`).
- **Filter bar**:
  - Search input (`data-testid="proxy-ports-filter-input"`, placeholder `筛选端口或进程...` / `Filter by port or process...`) filtering `listeningPorts` case-insensitively across `String(p.port)`, `p.process`, and `p.address`.
- **Port list** (`flex-1 min-h-0 overflow-y-auto space-y-1.5`):
  - Each row (`data-testid="proxy-port-row-<port>"`) shows:
    - Left: bold monospace `:<port>` (`text-[var(--accent-text)] tabular-nums`), process name pill if present, and bind address badge (`p.address`).
    - Right: preview snippet (`gt forward <hostId> <port>:<port>` or `<port>:<host>:<port>` for non-loopback/non-wildcard addresses, hidden on narrow screens) + one-click copy button with temporary green checkmark state.
  - Loading state while scanning with zero cached results; empty state when node has no listening ports; distinct "no matching ports" empty state when filter excludes all ports.

### 3.3 `TunnelDiagnosticsPanel` (`frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx`)

Retains the proven speedtest and outbound probe workflows from the existing view, packaged cleanly into the right 5-column stack:
- **Speedtest Card**:
  - Header: `Gauge` icon + title + `gt speedtest` CLI copy button.
  - Controls: payload size selector (`1 / 4 / 16 / 32 / 64 MB`, `data-testid="speedtest-size-select"`) + `Start / Stop` button (`data-testid="speedtest-start-btn"`).
  - `2×2` compact metric cards (`tabular-nums`):
    1. Total RTT (`Browser↔Hub` + `Hub↔Agent` breakdown)
    2. Jitter (`Min` / `Max`)
    3. Download bandwidth (Mbps, MB/s, live progress bar)
    4. Upload bandwidth (Mbps, MB/s, live progress bar)
- **Outbound Probe Card**:
  - Header: `Globe` icon + title + `Probe Default` button (`data-testid="speedtest-probe-btn"`).
  - Custom URL input (`data-testid="speedtest-custom-probe-input"`) + `Probe` button.
  - Result list showing pass/fail icon, target URL, status code/error badge, and latency (`ms`).

---

## 4. Utility Extensions & Edge-Case Handling

### 4.1 `frontend/src/utils/directProxyUrl.ts`

Keep existing `isLanHostname`, `buildDirectProxyUrl`, and `buildDirectProxyExportCommand`, and add:

```ts
export interface DirectProxyUrlOptions {
  hostId: string;
  host: string;
  hostname: string;
  protocol?: string;
  adminKey?: string;
}

export function buildDirectProxyCurlCommand(options: DirectProxyUrlOptions): {
  command: string;
  displayCommand: string;
  isLan: boolean;
}

export interface DirectProxyClientFields {
  server: string;
  port: string;
  username: string;
  password: string;
  maskedPassword: string;
  isLan: boolean;
}

export function buildDirectProxyClientFields(options: DirectProxyUrlOptions): DirectProxyClientFields
```

- `buildDirectProxyCurlCommand`:
  - `command`: `curl -x "${url}" https://ifconfig.me`
  - `displayCommand`: `curl -x "${displayUrl}" https://ifconfig.me`
- `buildDirectProxyClientFields`:
  - `server`: `hostname` with surrounding `[` `]` stripped if IPv6 (e.g., `[::1]` -> `::1`).
  - `port`: extracted from `host` (supports IPv4/domain `host:8000` and bracketed IPv6 `[::1]:8000`); if omitted, falls back to `'443'` when `protocol === 'https:'`, otherwise `'80'`.
  - `username`: raw `hostId` (not URL-encoded, because proxy client forms perform Basic encoding themselves).
  - `password`: `''` when `isLan` is true or `adminKey` is empty; otherwise raw `adminKey`.
  - `maskedPassword`: `''` when `password === ''`; otherwise `'***'`.

### 4.2 State Isolation, Error Handling & Hygiene
- **Host switching (`activeHostId` change)**:
  - `ListeningPortsPanel` resets filter text and discards stale port scan responses using `activeHostIdRef`.
  - `TunnelDiagnosticsPanel` aborts any active speedtest `AbortController`, resets `latencyMetrics`, `downloadMetrics`, `uploadMetrics`, `probeResults`, and progress bars so metrics never bleed across nodes.
- **Clipboard resilience**:
  - Shared `copyToClipboard(text: string, displayLabel: string, badgeKey: string)` helper wraps `navigator.clipboard.writeText(text)` in `try/catch` (handling async rejection) and shows an error toast if clipboard access fails.
- **Repository hygiene**:
  - Add `.superpowers/` to `.gitignore` so local brainstorming scratch artifacts are never tracked.

---

## 5. Testing Strategy

1. **Unit tests (`tests/proxyUi.test.ts`)**:
   - Keep existing `isLanHostname`, `buildDirectProxyUrl`, and `buildDirectProxyExportCommand` tests.
   - Add tests for `buildDirectProxyCurlCommand` (LAN passwordless vs. WAN keyed + masked).
   - Add tests for `buildDirectProxyClientFields` (LAN empty password, WAN raw password + masked `***`, explicit port, implicit `http:` -> `80` and `https:` -> `443`, IPv6 `[::1]:8000` and `[::1]`, raw unencoded username with spaces).
2. **Component & theme integration assertions (`tests/proxyUi.test.ts`)**:
   - Verify `UnifiedTerminalView.tsx` proxy sub-tab wiring remains intact.
   - Verify HTTP Request Debugger UI is removed from `TerminalProxyView.tsx` and its child components (no `proxy-request-url-input`, `proxy-send-request-btn`, `proxy-import-curl-btn`).
   - Verify all 3 new components (`DirectProxyHeroCard.tsx`, `ListeningPortsPanel.tsx`, `TunnelDiagnosticsPanel.tsx`) exist, render expected `data-testid` hooks, use Obsidian Azure primitives, and contain zero `indigo-*`/`slate-*` classes.
   - Verify `zh.ts` and `en.ts` define all new i18n keys.
3. **Build & type safety verification**:
   - `npm test -- tests/proxyUi.test.ts`
   - `npm run typecheck`
   - `npm run build:frontend`
