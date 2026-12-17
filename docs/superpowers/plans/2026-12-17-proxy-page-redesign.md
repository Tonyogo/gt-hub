# Network Proxy Page Redesign Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Redesign the Network Proxy tab (`TerminalProxyView`) by removing the frontend HTTP Request Debugger UI and splitting the page into a full-width Hub-Direct Proxy Hero Card over an asymmetric 7:5 dual-column workbench (searchable Listening Ports & Forwarding on the left, Tunnel Diagnostics on the right).

**Architecture:** Extend `frontend/src/utils/directProxyUrl.ts` with pure builders for `cURL` commands and raw client fields, extract three focused subcomponents (`DirectProxyHeroCard`, `ListeningPortsPanel`, `TunnelDiagnosticsPanel`) under `frontend/src/components/terminal/proxy/`, and simplify `TerminalProxyView.tsx` into a thin orchestrator preserving its exact public props and imperative `refresh` ref handle.

**Tech Stack:** React 18, TypeScript, Tailwind CSS (Obsidian Azure CSS custom properties), Lucide React icons, Vite, Jest (`--detectOpenHandles --forceExit`).

**Spec:** `docs/superpowers/specs/2026-12-17-proxy-page-redesign-design.md`

## Global Constraints

- Preserve `TerminalProxyHandle`, `TerminalProxyViewProps`, `ListeningPortInfo`, `TargetProbeResult`, and `TerminalProxyView` exports in `frontend/src/components/terminal/TerminalProxyView.tsx` (`UnifiedTerminalView.tsx` MUST remain unchanged).
- Remove only the frontend HTTP Request Debugger UI; do NOT modify backend `/api/proxy/:hostId/request` or delete `frontend/src/utils/curlParser.ts`.
- Use Obsidian Azure semantic CSS variables and primitives (`ui-card`, `ui-card-sub`, `ui-input`, `ui-btn-primary`, `ui-btn-secondary`, `ui-badge-success`, `ui-badge-danger`, `tabular-nums`, `ToastPortal`); zero `indigo-*` or `slate-*` classes.
- Never display plaintext WAN `adminKey` in visible UI strings or Toast messages (always mask as `***` while copying the real credential to clipboard).
- Add `.superpowers/` to `.gitignore`.
- Run Jest via `npm test -- tests/<file>.test.ts` (never raw `jest` without `--detectOpenHandles --forceExit`).

## Review Focus

1. **IPv6 host parsing in `buildDirectProxyClientFields`**: `[::1]:8000` must extract `server: '::1'`, `port: '8000'`, and `[::1]` with `protocol: 'https:'` must extract `server: '::1'`, `port: '443'` without splitting on IPv6 colons (pinned in Task 1).
2. **Client-form username encoding vs. URL username encoding**: `buildDirectProxyClientFields` must return raw unencoded `username` (e.g. `'my node/1'`), whereas `buildDirectProxyUrl` / `buildDirectProxyCurlCommand` must `encodeURIComponent` it (pinned in Task 1).
3. **Host switching mid-speedtest / mid-probe**: changing `activeHostId` must abort any active `AbortController`, reset speedtest/probe metrics, clear port filter text, and ignore stale async responses (pinned in Task 3).
4. **Clipboard API rejection on non-HTTPS LAN origins**: `copyToClipboard` must catch synchronous throws and rejected promises from `navigator.clipboard.writeText` and show an error toast rather than an unhandled rejection (pinned in Task 4).
5. **Removed debugger UI & theme regression guard**: neither `TerminalProxyView.tsx` nor any file in `frontend/src/components/terminal/proxy/` may contain `proxy-request-url-input`, `proxy-send-request-btn`, `proxy-import-curl-btn`, `indigo-*`, or `slate-*`, while `tests/enterpriseThemeSystem.test.ts` must continue to pass (pinned in Task 4 & Task 5).

---

## File Structure

| File | Responsibility |
|---|---|
| `.gitignore` | Add `.superpowers/` so brainstorming scratch files stay untracked. |
| `frontend/src/utils/directProxyUrl.ts` | Add `DirectProxyUrlOptions`, `DirectProxyClientFields`, `buildDirectProxyCurlCommand`, `buildDirectProxyClientFields`, and `buildPortForwardCommand`. |
| `frontend/src/i18n/locales/zh.ts`, `en.ts` | Add i18n keys for the redesigned hero card, client fields, port filter, and mobile tabs. |
| `frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx` (new) | Full-width top Hero card with `URL` / `Shell export` / `cURL` / `Client Fields` tabs, LAN/WAN badge, primary copy button, and `gt proxy` fallback. |
| `frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx` (new) | Left 7-col searchable listening port list with per-port `gt forward` copy and refresh control. |
| `frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx` (new) | Right 5-col tunnel speedtest (`2×2` KPI cards) + outbound connectivity probe with host-switch abort/reset. |
| `frontend/src/components/terminal/TerminalProxyView.tsx` | Thin orchestrator wiring empty/offline state, `ToastPortal`, safe `copyToClipboard`, responsive Option A layout, and `useImperativeHandle` refresh. |
| `tests/proxyUi.test.ts` | Unit tests for `directProxyUrl.ts` + component/theme/i18n assertions for the redesigned view. |

---

### Task 1: Extend `directProxyUrl.ts` Utilities & `.gitignore`

**Files:**
- Modify: `.gitignore`
- Modify: `frontend/src/utils/directProxyUrl.ts`
- Test: `tests/proxyUi.test.ts`

**Interfaces:**
- Produces (exported from `frontend/src/utils/directProxyUrl.ts`):
  - `export interface DirectProxyUrlOptions { hostId: string; host: string; hostname: string; protocol?: string; adminKey?: string; }`
  - `export interface DirectProxyClientFields { server: string; port: string; username: string; password: string; maskedPassword: string; isLan: boolean; }`
  - `export function buildDirectProxyCurlCommand(options: DirectProxyUrlOptions): { command: string; displayCommand: string; isLan: boolean }`
  - `export function buildDirectProxyClientFields(options: DirectProxyUrlOptions): DirectProxyClientFields`
  - `export function buildPortForwardCommand(hostId: string, port: number, address?: string): string | null`

- [ ] **Step 1: Add failing unit tests in `tests/proxyUi.test.ts`**

Add tests covering:
1. `buildDirectProxyCurlCommand`:
   - LAN `192.168.1.10:8000` with `adminKey: 'secret'` -> `command === 'curl -x "http://my-node@192.168.1.10:8000" https://ifconfig.me'`, `displayCommand === command`, `isLan: true`.
   - WAN `hub.example.com:8000` with `adminKey: 'p@ss:1'` -> `command === 'curl -x "http://my-node:p%40ss%3A1@hub.example.com:8000" https://ifconfig.me'`, `displayCommand === 'curl -x "http://my-node:***@hub.example.com:8000" https://ifconfig.me'`, `isLan: false`.
2. `buildDirectProxyClientFields` (pins Review Focus #1 & #2):
   - LAN explicit port `192.168.1.10:8000` with `hostId: 'my node/1'`, `adminKey: 'secret'` -> `{ server: '192.168.1.10', port: '8000', username: 'my node/1', password: '', maskedPassword: '', isLan: true }`.
   - WAN implicit `https:` port `hub.example.com` with `adminKey: 'p@ss:1'` -> `{ server: 'hub.example.com', port: '443', username: 'my-node', password: 'p@ss:1', maskedPassword: '***', isLan: false }`.
   - WAN implicit `http:` port `hub.example.com` without `adminKey` -> `{ server: 'hub.example.com', port: '80', username: 'my-node', password: '', maskedPassword: '', isLan: false }`.
   - IPv6 `[::1]:8000` -> `{ server: '::1', port: '8000', isLan: true }`; IPv6 `[::1]` with `protocol: 'https:'` -> `{ server: '::1', port: '443', isLan: true }`.
3. `buildPortForwardCommand`:
   - `(hostId: 'n1', port: 3000, address: '127.0.0.1')` -> `'gt forward n1 3000:3000'`.
   - `(hostId: 'n1', port: 5432, address: '0.0.0.0')` -> `'gt forward n1 5432:5432'`.
   - `(hostId: 'n1', port: 8080, address: '10.0.0.5')` -> `'gt forward n1 8080:10.0.0.5:8080'`.
   - Invalid port (`0`, `70000`, `NaN`) -> `null`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: FAIL with TS2305 missing exports from `directProxyUrl`.

- [ ] **Step 3: Implement helpers in `frontend/src/utils/directProxyUrl.ts` and add `.superpowers/` to `.gitignore`**

1. Append `.superpowers/` to `.gitignore`.
2. In `frontend/src/utils/directProxyUrl.ts`, export `DirectProxyUrlOptions`, `DirectProxyClientFields`, `buildDirectProxyCurlCommand`, `buildDirectProxyClientFields`, and `buildPortForwardCommand` matching the Interfaces block and Spec Section 4.1. For port extraction from `host`, handle bracketed IPv6 (`/^\[([^\]]+)\](?::(\d+))?$/`) before splitting on `:` for IPv4/hostnames.

- [ ] **Step 4: Run targeted test to verify it passes**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add .gitignore frontend/src/utils/directProxyUrl.ts tests/proxyUi.test.ts
git commit -m "feat(ui): extend directProxyUrl builders for cURL, client fields, and port forward commands"
```

---

### Task 2: Add Redesign i18n Keys & Create `DirectProxyHeroCard` and `ListeningPortsPanel`

**Files:**
- Modify: `frontend/src/i18n/locales/zh.ts`
- Modify: `frontend/src/i18n/locales/en.ts`
- Create: `frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx`
- Create: `frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx`
- Test: `tests/proxyUi.test.ts`

**Interfaces:**
- Consumes: `DirectProxyUrlOptions`, `buildDirectProxyUrl`, `buildDirectProxyExportCommand`, `buildDirectProxyCurlCommand`, `buildDirectProxyClientFields`, `buildPortForwardCommand` (Task 1); `ListeningPortInfo` (from `../TerminalProxyView`).
- Produces:
  - `DirectProxyHeroCardProps`: `{ hostId: string; proxyOptions: DirectProxyUrlOptions; copiedKey: string | null; onCopy: (text: string, displayLabel: string, badgeKey: string) => void; }`
  - `export const DirectProxyHeroCard: React.FC<DirectProxyHeroCardProps>`
  - `ListeningPortsPanelProps`: `{ hostId: string; ports: ListeningPortInfo[]; isLoading: boolean; copiedKey: string | null; onRefresh: () => void; onCopy: (text: string, displayLabel: string, badgeKey: string) => void; }`
  - `export const ListeningPortsPanel: React.FC<ListeningPortsPanelProps>`

- [ ] **Step 1: Add failing integration assertions to `tests/proxyUi.test.ts`**

Add tests asserting:
1. `frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx` exists, exports `DirectProxyHeroCard`, renders `data-testid="proxy-direct-hero"`, `data-testid="direct-proxy-mode-url"`, `data-testid="direct-proxy-mode-export"`, `data-testid="direct-proxy-mode-curl"`, `data-testid="direct-proxy-mode-fields"`, `data-testid="direct-proxy-fields-grid"`, `data-testid="proxy-copy-direct-proxy-btn"`, `data-testid="proxy-copy-proxy-btn"`, and has no `indigo-*` or `slate-*` classes.
2. `frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx` exists, exports `ListeningPortsPanel`, renders `data-testid="proxy-ports-filter-input"`, `data-testid="proxy-ports-refresh-btn"`, `data-testid="proxy-copy-forward-btn"`, `proxy-port-row-`, uses `buildPortForwardCommand`, and has no `indigo-*` or `slate-*` classes.
3. Both `zh.ts` and `en.ts` define keys: `directProxyTitle`, `directProxyTabUrl`, `directProxyTabExport`, `directProxyTabCurl`, `directProxyTabFields`, `clientFieldServer`, `clientFieldPort`, `clientFieldUsername`, `clientFieldPassword`, `passwordNotRequired`, `cliProxyFallback`, `cliProxyFallbackHint`, `portsPanelTitle`, `filterPortsPlaceholder`, `noMatchingPorts`, `mobileTabPorts`, `mobileTabDiagnostics`, `copyFailed`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: FAIL because the new component files and i18n keys do not exist yet.

- [ ] **Step 3: Add i18n keys and implement `DirectProxyHeroCard.tsx` and `ListeningPortsPanel.tsx`**

1. Add the new `proxy.*` keys to `frontend/src/i18n/locales/zh.ts` and `frontend/src/i18n/locales/en.ts`.
2. Create `frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx` per Spec Section 3.1:
   - Manages local `mode` state (`'url' | 'export' | 'curl' | 'fields'`, default `'url'`).
   - Renders full-width `ui-card` with subtle accent border, LAN/WAN status pill, 4-tab mode selector, and mode-specific body (monospace copy bar for `url`/`export`/`curl`, 4-tile grid `direct-proxy-fields-grid` for `fields`).
   - Keeps both `data-testid="proxy-copy-direct-proxy-btn"` (primary copy action) and `data-testid="proxy-copy-proxy-btn"` (`gt proxy <hostId> -p 1080` fallback) visible across all modes.
3. Create `frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx` per Spec Section 3.2:
   - Manages local `filterQuery` state and resets `filterQuery` to `''` whenever `hostId` changes (`useEffect([hostId])`).
   - Renders header with count pill, refresh button (`proxy-ports-refresh-btn`), default `gt forward` copy button (`proxy-copy-forward-btn`), search input (`proxy-ports-filter-input`), and scrollable structured port rows (`data-testid={`proxy-port-row-${p.port}`}`) showing `:port`, process, address, command preview (`hidden sm:inline`), and copy button.

- [ ] **Step 4: Run targeted test to verify it passes**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/i18n/locales/zh.ts frontend/src/i18n/locales/en.ts frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx tests/proxyUi.test.ts
git commit -m "feat(ui): add DirectProxyHeroCard and ListeningPortsPanel components with i18n"
```

---

### Task 3: Create `TunnelDiagnosticsPanel` Component

**Files:**
- Create: `frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx`
- Test: `tests/proxyUi.test.ts`

**Interfaces:**
- Consumes: `apiFetch` from `../../../utils/apiClient`; `TargetProbeResult` from `../TerminalProxyView`.
- Produces:
  - `TunnelDiagnosticsPanelProps`: `{ hostId: string; getHeaders: () => Record<string, string>; copiedKey: string | null; onCopy: (text: string, displayLabel: string, badgeKey: string) => void; onToast: (text: string, type?: 'error' | 'success') => void; }`
  - `export const TunnelDiagnosticsPanel: React.FC<TunnelDiagnosticsPanelProps>`

- [ ] **Step 1: Add failing assertions in `tests/proxyUi.test.ts` (pins Review Focus #3)**

Add test verifying `frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx`:
- Exists and exports `TunnelDiagnosticsPanel`.
- Renders `data-testid="speedtest-size-select"`, `data-testid="speedtest-start-btn"`, `data-testid="speedtest-probe-btn"`, `data-testid="speedtest-custom-probe-input"`.
- Calls `/speedtest/ping`, `/speedtest/download`, `/speedtest/upload`, `/speedtest/probe`.
- Uses `AbortController` and resets state / aborts in `useEffect` on `hostId` change and unmount, plus guards async probe/speedtest state updates with `activeHostIdRef` (Review Focus #3).
- Uses `tabular-nums`, `ui-btn-primary`, and contains zero `indigo-*` or `slate-*` classes.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: FAIL because `TunnelDiagnosticsPanel.tsx` does not exist yet.

- [ ] **Step 3: Implement `frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx`**

Extract the speedtest and outbound connectivity probe logic from `TerminalProxyView.tsx` into `TunnelDiagnosticsPanel.tsx` per Spec Section 3.3:
- Keep exact 3-phase speedtest (`ping` 5 samples, streaming `download` with `reader.cancel()` on abort, sliced <= 512 KiB `upload` batches, auto-probe when `probeResults.length === 0`).
- Track `activeHostIdRef.current = hostId`; in `useEffect([hostId])` abort any active `speedtestAbortRef.current`, clear running state, and reset `latencyMetrics`, `downloadMetrics`, `uploadMetrics`, `dlProgress`, `ulProgress`, `dlCurrentMbps`, `ulCurrentMbps`, `probeResults`, and `customProbeUrl`.
- Guard `handleProbeTargets` responses against `activeHostIdRef.current !== requestHostId`.
- Render compact Speedtest card + `2×2` metric cards (`Total RTT`, `Jitter`, `Download`, `Upload`) + Outbound Connectivity Probe card using Obsidian Azure classes only.

- [ ] **Step 4: Run targeted test to verify it passes**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: All PASS.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx tests/proxyUi.test.ts
git commit -m "feat(ui): extract TunnelDiagnosticsPanel with host-switch abort and metric reset"
```

---

### Task 4: Recompose `TerminalProxyView.tsx` into Option A Workbench & Remove HTTP Debugger UI

**Files:**
- Modify: `frontend/src/components/terminal/TerminalProxyView.tsx`
- Test: `tests/proxyUi.test.ts`

**Interfaces:**
- Consumes: `DirectProxyHeroCard` (Task 2), `ListeningPortsPanel` (Task 2), `TunnelDiagnosticsPanel` (Task 3), `ToastPortal`, `TerminalEmptyState`, `apiFetch`, `getStoredAdminKey`.
- Produces (unchanged public API from `frontend/src/components/terminal/TerminalProxyView.tsx`):
  - `ListeningPortInfo`, `TargetProbeResult`, `TerminalProxyHandle`, `TerminalProxyViewProps`, `TerminalProxyView`.

- [ ] **Step 1: Update `tests/proxyUi.test.ts` to assert Option A layout, safe clipboard, and removal of HTTP Request Debugger UI (pins Review Focus #4 & #5)**

Update the old HTTP debugger assertions in `tests/proxyUi.test.ts` so they now verify:
1. `TerminalProxyView.tsx` composes `<DirectProxyHeroCard`, `<ListeningPortsPanel`, `<TunnelDiagnosticsPanel`, renders `ToastPortal` and `TerminalEmptyState`, keeps `lg:grid-cols-12`, and renders mobile switcher tabs `data-testid="mobile-tab-ports"` and `data-testid="mobile-tab-diagnostics"`.
2. Neither `TerminalProxyView.tsx` nor any component in `frontend/src/components/terminal/proxy/` contains removed debugger hooks (`proxy-request-url-input`, `proxy-send-request-btn`, `proxy-import-curl-btn`, `proxy-curl-input`, `proxy-curl-apply-btn`, `proxy-preview-iframe`, `mobile-tab-request`, `parseCurlCommand`).
3. `TerminalProxyView.tsx` implements async `try/catch` around `navigator.clipboard.writeText` with error toast fallback (`copyFailed`) (Review Focus #4).
4. All 4 files (`TerminalProxyView.tsx` + 3 subcomponents) contain zero `indigo-*`, `slate-*`, or `bg-[var(--bg-elevated)]/95` classes (Review Focus #5).

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/proxyUi.test.ts`
Expected: FAIL because `TerminalProxyView.tsx` still renders the old HTTP Request Debugger UI.

- [ ] **Step 3: Rewrite `frontend/src/components/terminal/TerminalProxyView.tsx` as a thin Option A orchestrator**

Keep exports (`ListeningPortInfo`, `TargetProbeResult`, `TerminalProxyHandle`, `TerminalProxyViewProps`, `TerminalProxyView`), port fetching (`fetchListeningPorts` with `activeHostIdRef` guard + `useImperativeHandle` refresh), `ToastPortal`, and `TerminalEmptyState`.
- Add `copyToClipboard(text: string, displayLabel: string, badgeKey: string)` wrapping `await navigator.clipboard.writeText(text)` in `try/catch` (showing error toast on failure, success toast with `displayLabel` and 2s `copiedKey` badge on success).
- Render Option A layout:
  1. Top full-width `<DirectProxyHeroCard ... />` inside padded container.
  2. Mobile-only (`lg:hidden`) segmented switcher (`mobile-tab-ports` | `mobile-tab-diagnostics`).
  3. Main 12-column grid (`flex-1 min-h-0 grid grid-cols-1 lg:grid-cols-12 gap-3`):
     - Left (`lg:col-span-7`): `<ListeningPortsPanel ... />`
     - Right (`lg:col-span-5`): `<TunnelDiagnosticsPanel ... />`

- [ ] **Step 4: Run targeted tests to verify they pass**

Run: `npm test -- tests/proxyUi.test.ts tests/enterpriseThemeSystem.test.ts`
Expected: Both suites PASS.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/components/terminal/TerminalProxyView.tsx tests/proxyUi.test.ts
git commit -m "refactor(ui): redesign TerminalProxyView with Option A layout and remove HTTP debugger UI"
```

---

### Task 5: Full Verification, Typecheck & Frontend Build

**Files:**
- Test: `tests/proxyUi.test.ts`, `tests/enterpriseThemeSystem.test.ts`, `tests/httpForwardProxy.test.ts`

- [ ] **Step 1: Run UI, theme, and proxy test suites**

Run: `npm test -- tests/proxyUi.test.ts tests/enterpriseThemeSystem.test.ts tests/httpForwardProxy.test.ts`
Expected: All suites PASS with 0 open handles.

- [ ] **Step 2: Run TypeScript typecheck and production build**

Run: `npm run typecheck && npm run build:frontend`
Expected: Exit code `0` (TypeScript and Vite production build succeed cleanly).

- [ ] **Step 3: Check git status and commit log**

Run: `git status --short && git log --oneline -n 6`
Expected: Clean working tree with atomic commits and `.superpowers/` ignored.
