# Obsidian Azure UI Polish & Portal Layering Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Resolve all 11 audited theme, surface, contrast, stacking, font, responsive, and i18n issues across `gt-hub`'s frontend while preserving full App Hub iframe synchronization and zero regressions to terminal I/O.

**Architecture:** Introduce two stateless Portal UI primitives (`ConfirmDialog` at `z-[60]` and `ToastPortal` at `z-[70]`), enhance `ModalShell` with true `fullscreen` mode and a module-level Escape modal stack, harden `index.html` + `ThemeContext` iframe/postMessage boundaries, wire bundled `JetBrains Mono Variable` into Xterm and Monaco, and align all semantic colors, typography, radii, mobile search inputs, and i18n keys across views.

**Tech Stack:** React 18, TypeScript, Vite, Tailwind CSS v3, Xterm.js, Monaco Editor (`@monaco-editor/react`), Lucide React, `@fontsource-variable/inter`, `@fontsource-variable/jetbrains-mono`, Jest (`--detectOpenHandles --forceExit`).

**Spec:** `docs/superpowers/specs/2026-11-29-obsidian-azure-ui-polish-design.md`

## Global Constraints

- Offline fonts only: reuse `@fontsource-variable/inter` and `@fontsource-variable/jetbrains-mono`; zero Google Fonts CDN links.
- Zero regressions to terminal WebSocket protocol, scrolling, IME composition, split panes, or App Hub `theme-change` / `app-hub:theme-request` / `app-hub:theme-applied` / SSO handshakes.
- New UI primitives (`ConfirmDialog`, `ToastPortal`) MUST be stateless controlled Portal components with zero React Context Provider dependencies so every view remains mountable in isolation.
- Zero `indigo-*`, `slate-*`, Tailwind v3 CSS-variable opacity modifiers (`bg-[var(...)]/xx`), `ui-btn-primary` + `text-white` collisions, `py-0.2`, `scrollbar-none`, `window.confirm(`, `text-[8px]`/`text-[9px]`, or hardcoded candy buttons (`bg-purple-600`, `bg-amber-600`, `bg-emerald-600`, `bg-rose-600`, `bg-zinc-950/90`) anywhere in `frontend/src/`.
- Targeted Jest execution during iteration: always run `npm test -- tests/<file>.test.ts` (never raw `jest` without `--detectOpenHandles --forceExit`).

## Review Focus

1. **Nested `Escape` closes both parent and child modals**: Pressing `Escape` while `ConfirmDialog` (`z-[60]`) is stacked over `TaskLogModal` or `TerminalScriptDrawer` (`z-50`) must close only the topmost `ConfirmDialog` — pinned by `isTopMostModal` stack tests in Task 2 (`tests/modalShell.test.ts`).
2. **Stale standalone `gt_hub_theme_mode` flashes inside App Hub iframe**: Loading inside an iframe without `?theme=` when same-origin `localStorage` holds an old `gt_hub_theme_mode` must skip `gt_hub_theme_mode` and prefer live parent document / `app_hub_theme_mode` — pinned by inline Anti-FOUC evaluation test in Task 1 (`tests/autoHostThemeSync.test.ts`).
3. **Browser extension `postMessage({ mode: 'light' })` hijacks standalone theme**: Unrelated messages with `mode`/`value`/`isDark` from extensions or third-party scripts in standalone mode must be ignored by `isAcceptedThemeMessageEvent` — pinned by message-filtering unit tests in Task 1 (`tests/autoHostThemeSync.test.ts`).
4. **Cross-origin `SecurityError` in Anti-FOUC parent probe**: Accessing `window.parent.document` inside a cross-origin iframe throws `SecurityError`; the `<script>` must catch it and still apply URL/storage/media theme + `backgroundColor` + `theme-color` — pinned by cross-origin script evaluation test in Task 1 (`tests/autoHostThemeSync.test.ts`).
5. **`ConfirmDialog` dismissed mid-request during async kill/delete/clear**: While `isLoading={true}`, `ConfirmDialog` must pass `disableClose={true}` to `ModalShell` and disable both action buttons — pinned by `ConfirmDialog` guard assertions in Task 2 (`tests/modalShell.test.ts`).

---

## File Map

| File | Action | Responsibility |
| --- | --- | --- |
| `frontend/public/favicon.svg` | Create | Obsidian Azure `gt` brand icon eliminating `/favicon.svg` 404 |
| `frontend/index.html` | Modify | Add `<meta name="theme-color">`, fix iframe-aware Anti-FOUC theme resolution |
| `frontend/src/index.css` | Modify | Chinese `--font-sans` fallbacks, Light `--code-bg: #f8f9fb`, `.ui-modal-shell` shadow, dual-aurora dark `.ui-ambient-stage`, 13px `.ui-btn-primary`/`.ui-btn-secondary`, `.ui-btn-danger`, `.ui-canvas-dot-grid`, `.no-scrollbar` |
| `frontend/src/theme/ThemeContext.tsx` | Modify | Move render-phase DOM mutation into `useLayoutEffect`, export & wire `isAcceptedThemeMessageEvent` |
| `frontend/src/components/ui/ModalShell.tsx` | Modify | Add `fullscreen?: boolean` prop, module-level `openModalStack` + `isTopMostModal` Escape guard |
| `frontend/src/components/ui/ConfirmDialog.tsx` | Create | Controlled nested-`ModalShell` confirmation dialog replacing all 7 `window.confirm()` calls |
| `frontend/src/components/ui/ToastPortal.tsx` | Create | `document.body` Portal toast renderer at `z-[70]` escaping `UnifiedTerminalView`'s `z-50` context |
| `frontend/src/i18n/locales/en.ts` & `zh.ts` | Modify | Add missing `common.*`, `webTerminal.splitterTooltip`, `tasks.createModal.*`, `cron.modal.*` keys |
| `frontend/src/components/WebTerminalView.tsx` | Modify | `bg-[var(--bg-terminal)]` outer wrapper, `JetBrains Mono Variable` + `document.fonts?.ready` refit, `ConfirmDialog` reset, semantic tokens, `rounded-md` & `text-[11px]` |
| `frontend/src/components/UnifiedTerminalView.tsx` | Modify | `ConfirmDialog` reset, semantic header button tokens, i18n keys, `py-0.5` & `text-[11px]` |
| `frontend/src/components/terminal/TerminalHostSelector.tsx` | Modify | `z-[55]` popover, `ConfirmDialog` clear-offline, AA-contrast copied state on copy buttons, `text-[11px]` |
| `frontend/src/components/terminal/TerminalAccessoryBar.tsx` | Modify | Semantic Tinted `ALT`/`SHIFT`/`^C`/`^D`/`^Z`/`OK`/`^B`/`Done`, `no-scrollbar` |
| `frontend/src/components/terminal/components/TerminalSelectionToolbar.tsx` | Modify | `text-[11px]` char counter |
| `frontend/src/components/TerminalLogsView.tsx` | Modify | Remove macOS dots & `text-[8px]` dropdown glyph, `py-0.5` & `text-[11px]` |
| `frontend/src/components/terminal/TerminalImagePreviewModal.tsx` | Modify | `fullscreen={isMaximized}`, `.ui-canvas-dot-grid`, `rounded-lg text-[11px]` hint pill, expanded maximized `<img>` bounds |
| `frontend/src/components/terminal/TerminalPdfPreviewModal.tsx` | Modify | `fullscreen={isMaximized}`, `text-[11px]` size badge |
| `frontend/src/components/terminal/TerminalScriptDrawer.tsx` | Modify | `ConfirmDialog` delete, semantic success save button, `py-0.5` & `text-[11px]` |
| `frontend/src/components/terminal/components/CreateTaskModal.tsx` | Modify | Wire new i18n keys for starting/validation/failure messages |
| `frontend/src/components/terminal/components/CronJobModal.tsx` | Modify | Wire new i18n keys, `no-scrollbar`, `text-[11px]` preset badge |
| `frontend/src/components/terminal/components/CronLogModal.tsx` | Modify | Skipped icon container `rounded-full` → `rounded-xl` |
| `frontend/src/components/terminal/components/TaskLogModal.tsx` | Modify | `ConfirmDialog` kill task (`z-[60]` above `TaskLogModal`) |
| `frontend/src/components/terminal/TerminalFileManagerView.tsx` | Modify | Monaco `JetBrains Mono Variable`, semantic file icons, `ConfirmDialog` delete, `ToastPortal`, responsive mobile search bar, `text-[11px]` |
| `frontend/src/components/terminal/TerminalTaskView.tsx` | Modify | `ConfirmDialog` kill, `ToastPortal`, responsive mobile search bar, `no-scrollbar`, `py-0.5` & `text-[11px]` |
| `frontend/src/components/terminal/TerminalCronView.tsx` | Modify | `ToastPortal`, `.ui-btn-danger`, responsive mobile search bar, `py-0.5` & `text-[11px]` |
| `frontend/src/components/terminal/TerminalProxyView.tsx` | Modify | `ToastPortal`, `.ui-btn-danger`, `py-0.5` & `text-[11px]` |
| `tests/autoHostThemeSync.test.ts` | Modify | Tests for `isAcceptedThemeMessageEvent`, `useLayoutEffect`, and iframe Anti-FOUC precedence + cross-origin safety |
| `tests/modalShell.test.ts` | Modify | Tests for `fullscreen`, `isTopMostModal`, `ConfirmDialog`, and `ToastPortal` |
| `tests/terminalAccessoryBar.test.ts` & `tests/terminalMobileLayout.test.ts` | Modify | Align assertions with semantic warning/success tokens and `text-[11px]` |
| `tests/enterpriseThemeSystem.test.ts` | Modify | Enforce all new foundation tokens, assets, fonts, and full-repo anti-pattern scans |

---

### Task 1: Foundation CSS Primitives, Anti-FOUC Bootstrap, Favicon & ThemeContext Guards

**Files:**
- Create: `frontend/public/favicon.svg`
- Modify: `frontend/index.html:4-48`
- Modify: `frontend/src/index.css:6-75, 255-515`
- Modify: `frontend/src/theme/ThemeContext.tsx:1, 650-715, 805-850`
- Test: `tests/autoHostThemeSync.test.ts`

**Interfaces:**
- Consumes: Existing `isEmbeddedIframe` and `parseThemeFromMessage` in `frontend/src/theme/ThemeContext.tsx`.
- Produces:
  - Exported `isAcceptedThemeMessageEvent(event: Pick<MessageEvent, 'data' | 'origin' | 'source'>, win?: any): boolean` in `frontend/src/theme/ThemeContext.tsx`.
  - CSS primitives `.ui-btn-danger`, `.ui-canvas-dot-grid`, `.no-scrollbar`, updated `--code-bg: #f8f9fb`, `--font-sans` Chinese stack, `.ui-modal-shell` shadow, and dual-aurora `.ui-ambient-stage` in `frontend/src/index.css`.
  - `<meta name="theme-color" content="#07080a" />` in `frontend/index.html` and `frontend/public/favicon.svg`.

- [ ] **Step 1: Write failing tests in `tests/autoHostThemeSync.test.ts`**

Add tests covering:
1. `isAcceptedThemeMessageEvent`:
   - In embedded iframe (`self !== top`): returns `true` only when `event.source === win.parent`; returns `false` when `event.source` is null or another window.
   - In standalone mode (`self === top`): returns `false` for third-party extension noise `{ mode: 'light' }`, `{ value: 'dark' }`, `{ isDark: false }` even from same origin, and returns `false` for cross-origin `{ type: 'theme-change', theme: 'light' }`; returns `true` only for same-origin explicit theme protocol (`{ type: 'theme-change', theme: 'light' }`, `{ type: 'set-theme', theme: 'dark' }`, `{ type: 'zashboard-theme', value: 'dark' }`, `{ type: 'app-hub:auth-init', theme: 'light' }`, JSON stringified equivalent, or `'theme:light'`).
2. `ThemeContext.tsx` uses `useLayoutEffect` (not render-phase bare `applyThemeToRootDocument(resolvedTheme);` directly in component body).
3. `frontend/index.html` includes `<meta name="theme-color" content="#07080a" />` and executes its inline Anti-FOUC script safely via `new Function(...)` in two mocked scenarios:
   - **Iframe with stale `gt_hub_theme_mode='dark'` + same-origin light parent**: resolves to `'light'`, sets `data-theme="light"`, `backgroundColor='#f5f6f8'`, and updates `meta[name="theme-color"]` to `'#f5f6f8'`.
   - **Cross-origin iframe where `window.parent.document` throws `SecurityError` + `?theme=light`**: does not throw and applies `'light'`, `#f5f6f8`, and `theme-color`.
4. `frontend/public/favicon.svg` exists and contains `<svg` and `gt`.

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/autoHostThemeSync.test.ts`
Expected: FAIL (`isAcceptedThemeMessageEvent` not exported, `theme-color` meta missing, `favicon.svg` missing, iframe script reads stale `gt_hub_theme_mode`).

- [ ] **Step 3: Create `frontend/public/favicon.svg`**

Create a `32×32` Obsidian Azure SVG icon: rounded square `#0b0d11` (`rx="8"`), `1px` border `#3b82f6` at `0.35` opacity, subtle inner glow `#3b82f6` at `0.12` opacity, and centered monospace bold `gt` text in `#60a5fa`.

- [ ] **Step 4: Update `frontend/index.html`**

Add `<meta name="theme-color" content="#07080a" />` right after `<meta name="color-scheme" content="light dark" />`. Update the synchronous Anti-FOUC `<script>` so:
- It detects `inIframe` via `try { inIframe = window.self !== window.top; } catch (e) { inIframe = true; }`.
- When `inIframe` is true, resolution order is:
  1. `urlTheme` (`?theme` / `?colorScheme` / `?colorMode` in `search` or `hash` query)
  2. Same-origin `window.parent.document` explicit class/attribute probe on `documentElement` and `body` inside `try/catch` (`.dark` / `.light` / `data-theme` / `data-color-mode` / `data-color-scheme`)
  3. `localStorage.getItem('app_hub_theme_mode')` (explicitly NOT `gt_hub_theme_mode`)
  4. `matchMedia('(prefers-color-scheme: dark)').matches`
- When `inIframe` is false, resolution order remains: `urlTheme` → `gt_hub_theme_mode || app_hub_theme_mode` → `matchMedia`.
- Syncs `root.classList.toggle('dark', isDark)`, `data-theme`, `colorScheme`, `backgroundColor` (`#07080a` / `#f5f6f8`), and `document.querySelector('meta[name="theme-color"]')?.setAttribute('content', bg)`.

- [ ] **Step 5: Update `frontend/src/theme/ThemeContext.tsx`**

1. Import `useLayoutEffect` from `react`.
2. Export `isAcceptedThemeMessageEvent(event: Pick<MessageEvent, 'data' | 'origin' | 'source'>, win?: any): boolean`:
   - If `isEmbeddedIframe(w)`: return `Boolean(w.parent && event.source === w.parent)`.
   - Otherwise (standalone): require `Boolean(w?.location?.origin && event.origin === w.location.origin)`, then inspect `event.data` (parsing JSON string if wrapped in `{...}`) and accept only string matching `/^theme:/i` or object whose `type` is in `new Set(['theme-change', 'set-theme', 'zashboard-theme', 'app-hub:auth-init'])`.
3. In `ThemeProvider`:
   - Remove the direct render-body call `applyThemeToRootDocument(resolvedTheme);` and synchronize via `useLayoutEffect(() => { applyThemeToRootDocument(resolvedTheme); }, [resolvedTheme]);` (replacing the duplicate `useEffect`).
   - In `handleMessage`, gate with `if (!isAcceptedThemeMessageEvent(event, window)) return;`.

- [ ] **Step 6: Update `frontend/src/index.css`**

Apply exact spec calibration:
- `--font-sans: 'Inter Variable', 'Inter', -apple-system, BlinkMacSystemFont, 'Segoe UI', 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', sans-serif;`
- Light `:root`: `--code-bg: #f8f9fb;` (keep Dark `--code-bg: #0b0d11;` and Light/Dark `--bg-terminal` `#ffffff` / `#07080a`).
- `.ui-btn-primary`: `font-size: 0.8125rem; line-height: 1.125rem;`
- `.ui-btn-secondary`: `background-color: var(--bg-surface);` (hover `var(--bg-surface-hover)`), `font-size: 0.8125rem; line-height: 1.125rem;`
- Add `.ui-btn-danger` (`background-color: #dc2626; color: #ffffff; border-radius: 8px; font-weight: 500; font-size: 0.8125rem; line-height: 1.125rem;`, hover `#b91c1c`, active `scale(0.98)`, disabled `opacity: 0.5; pointer-events: none;`).
- `.ui-ambient-stage::before` in dark mode: dual radial gradients (`ellipse 55% 240px at 32% 0%, rgba(56, 189, 248, 0.13), transparent 72%` and `ellipse 55% 240px at 68% 0%, rgba(59, 130, 246, 0.09), transparent 75%`).
- `.ui-modal-shell`: add `box-shadow: var(--shadow-popover);`.
- Add `.ui-canvas-dot-grid` (Light `var(--bg-canvas)` + `rgba(17, 19, 24, 0.12)` 24px dot grid; Dark `rgba(255, 255, 255, 0.14)` dot grid).
- Add `.no-scrollbar` in `@layer utilities` (`scrollbar-width: none; -ms-overflow-style: none;` + `::-webkit-scrollbar { display: none; }`).

- [ ] **Step 7: Run tests to verify Task 1 passes**

Run: `npm test -- tests/autoHostThemeSync.test.ts tests/enterpriseThemeSystem.test.ts`
Expected: PASS

- [ ] **Step 8: Commit Task 1**

```bash
git add frontend/public/favicon.svg frontend/index.html frontend/src/index.css frontend/src/theme/ThemeContext.tsx tests/autoHostThemeSync.test.ts
git commit -m "fix(theme): harden Anti-FOUC/postMessage sync, calibrate CSS primitives, and add favicon"
```

---

### Task 2: ModalShell Fullscreen + Stack Guard, ConfirmDialog, ToastPortal & Missing i18n Keys

**Files:**
- Modify: `frontend/src/components/ui/ModalShell.tsx`
- Create: `frontend/src/components/ui/ConfirmDialog.tsx`
- Create: `frontend/src/components/ui/ToastPortal.tsx`
- Modify: `frontend/src/i18n/locales/en.ts`
- Modify: `frontend/src/i18n/locales/zh.ts`
- Test: `tests/modalShell.test.ts`

**Interfaces:**
- Consumes: `.ui-btn-danger`, `.ui-btn-primary`, `.ui-btn-secondary`, `.ui-elevated-glass`, `.ui-modal-shell` from Task 1.
- Produces:
  - `ModalShellProps.fullscreen?: boolean`, `getModalShellClasses({ variant?, zIndex?, maxWidthClassName?, heightClassName?, fullscreen? })`, and `isTopMostModal(stack: readonly symbol[], id: symbol): boolean` in `frontend/src/components/ui/ModalShell.tsx`.
  - `ConfirmDialog` & `ConfirmDialogProps` (`isOpen`, `onClose`, `onConfirm`, `title`, `description`, `confirmText?`, `cancelText?`, `tone?: 'danger' | 'warning' | 'primary'`, `isLoading?: boolean`) in `frontend/src/components/ui/ConfirmDialog.tsx`.
  - `ToastPortal`, `ToastPortalProps`, `ToastPortalItem` (`id`, `message`, `type: 'error' | 'success' | 'info'`, `position?: 'top-right' | 'bottom-right'`) in `frontend/src/components/ui/ToastPortal.tsx`.
  - New i18n keys in `en.ts` & `zh.ts`:
    - `common`: `confirm`, `cancel`, `moreActions`, `lightTheme`, `darkTheme`
    - `webTerminal`: `splitterTooltip`
    - `tasks.createModal`: `starting`, `invalidTimeout`, `startFailed`
    - `cron.modal`: `advancedOptions`, `loadingScripts`, `selectScriptPlaceholder`

- [ ] **Step 1: Write failing tests in `tests/modalShell.test.ts`**

Add tests asserting:
1. `getModalShellClasses({ variant: 'modal', fullscreen: true })` outputs `p-0` (without `sm:p-4`) on backdrop, and `w-screen h-[100dvh] max-h-[100dvh] max-w-none rounded-none border-0` (without `max-h-[88dvh]` or `sm:rounded-xl`) on panel.
2. `isTopMostModal([a, b], b) === true`, `isTopMostModal([a, b], a) === false`, `isTopMostModal([], a) === false`.
3. `ConfirmDialog.tsx` wraps `ModalShell` with `zIndex="nested"`, passes `disableClose={isLoading}`, uses `.ui-btn-danger` for `'danger'` tone and `.ui-btn-primary` for `'primary'` tone, and renders `Loader2` + `disabled={isLoading}` on both buttons.
4. `ToastPortal.tsx` uses `createPortal(..., document.body)`, renders at `z-[70]`, uses `ui-elevated-glass` and `shadow-[var(--shadow-popover)]`, guards `typeof document === 'undefined'`, and supports `'top-right'` and `'bottom-right'`.
5. `en.ts` and `zh.ts` contain all new keys (`common.confirm`, `common.cancel`, `common.moreActions`, `common.lightTheme`, `common.darkTheme`, `webTerminal.splitterTooltip`, `tasks.createModal.starting`, `tasks.createModal.invalidTimeout`, `tasks.createModal.startFailed`, `cron.modal.advancedOptions`, `cron.modal.loadingScripts`, `cron.modal.selectScriptPlaceholder`).

- [ ] **Step 2: Run targeted test to verify it fails**

Run: `npm test -- tests/modalShell.test.ts`
Expected: FAIL (`isTopMostModal` undefined, `ConfirmDialog.tsx` and `ToastPortal.tsx` missing, `fullscreen` unsupported).

- [ ] **Step 3: Enhance `frontend/src/components/ui/ModalShell.tsx`**

- Add `fullscreen?: boolean` to `ModalShellProps` and `getModalShellClasses`.
- When `variant === 'modal'` and `fullscreen === true`:
  - `backdropClassName`: `fixed inset-0 ${zClass} flex items-center justify-center p-0 bg-zinc-950/35 dark:bg-black/60 backdrop-blur-xl ui-modal-shell`
  - `panelClassName`: `ui-card ui-modal-shell overflow-hidden flex flex-col w-screen h-[100dvh] max-h-[100dvh] max-w-none rounded-none border-0`
- Hide the mobile drag indicator (`variant === 'modal' && !fullscreen`).
- Add module-level `const openModalStack: symbol[] = []` and export `isTopMostModal(stack: readonly symbol[], id: symbol): boolean`.
- In `ModalShell`, hold `const modalIdRef = useRef<symbol>(Symbol('ModalShell'))`. Inside the `isOpen` effect, push `modalIdRef.current` onto `openModalStack` (and remove on cleanup), and in `handleKeyDown` require `isTopMostModal(openModalStack, modalIdRef.current)` before invoking `onClose()`.

- [ ] **Step 4: Create `frontend/src/components/ui/ConfirmDialog.tsx`**

Implement stateless controlled `ConfirmDialog` using `<ModalShell isOpen={isOpen} onClose={onClose} disableClose={isLoading} zIndex="nested" maxWidthClassName="max-w-sm" ...>`:
- Default `tone = 'danger'`.
- Icon: `AlertTriangle` (`text-[var(--status-danger-text)]` for `danger`, `text-[var(--status-warning-text)]` for `warning`) or `Info` (`text-[var(--accent-text)]` for `primary`).
- Confirm button class: `danger` → `ui-btn-danger`, `primary` → `ui-btn-primary`, `warning` → `rounded-lg bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border border-[var(--status-warning-border)] hover:opacity-90 text-[13px] font-medium`.
- Default button labels fall back to `t('common.confirm', '确认')` / `t('common.cancel', '取消')` via `useTranslation()`.
- Both buttons are `disabled={isLoading}`; confirm button renders `<Loader2 className="w-3.5 h-3.5 animate-spin text-current" />` when `isLoading`.

- [ ] **Step 5: Create `frontend/src/components/ui/ToastPortal.tsx`**

Implement stateless controlled `ToastPortal`:
- Return `null` if `toasts.length === 0 || typeof document === 'undefined'`.
- Render via `createPortal(..., document.body)` with fixed wrapper `fixed ${position === 'top-right' ? 'top-4 right-4' : 'bottom-4 right-4 sm:bottom-6 sm:right-6'} z-[70] flex flex-col gap-2 max-w-[calc(100vw-2rem)] sm:max-w-md pointer-events-none`.
- Each item uses `ui-elevated-glass pointer-events-auto flex items-center justify-between gap-2.5 px-3.5 py-2.5 rounded-xl border shadow-[var(--shadow-popover)] text-xs`, semantic border/text/icon (`AlertCircle` for `error`, `CheckCircle2` for `success`, `Info` for `info`), and a close `<button type="button" aria-label="Close" onClick={() => onDismiss(toast.id)}>`.

- [ ] **Step 6: Add missing i18n keys to `frontend/src/i18n/locales/en.ts` and `zh.ts`**

Add matching nested keys (ensuring `zh: Translations` type-checks cleanly against `en`):
- `common`: `confirm`, `cancel`, `moreActions`, `lightTheme`, `darkTheme`
- `webTerminal`: `splitterTooltip`
- `tasks.createModal`: `starting`, `invalidTimeout`, `startFailed`
- `cron.modal`: `advancedOptions`, `loadingScripts`, `selectScriptPlaceholder`

- [ ] **Step 7: Run tests and typecheck to verify Task 2 passes**

Run: `npm test -- tests/modalShell.test.ts && npm run typecheck`
Expected: PASS

- [ ] **Step 8: Commit Task 2**

```bash
git add frontend/src/components/ui/ModalShell.tsx frontend/src/components/ui/ConfirmDialog.tsx frontend/src/components/ui/ToastPortal.tsx frontend/src/i18n/locales/en.ts frontend/src/i18n/locales/zh.ts tests/modalShell.test.ts
git commit -m "feat(ui): add ModalShell fullscreen/stack guard, ConfirmDialog, ToastPortal, and i18n keys"
```

---

### Task 3: Terminal Surface, Offline Mono Font, Unified Shell, HostSelector, AccessoryBar & LogsView Polish

**Files:**
- Modify: `frontend/src/components/WebTerminalView.tsx:955-1005, 2800-3100`
- Modify: `frontend/src/components/UnifiedTerminalView.tsx:550-565, 720-1275, 1340-1351`
- Modify: `frontend/src/components/terminal/TerminalHostSelector.tsx:180-205, 375-415, 515-530, 680-745`
- Modify: `frontend/src/components/terminal/TerminalAccessoryBar.tsx:85-238, 400-415`
- Modify: `frontend/src/components/terminal/components/TerminalSelectionToolbar.tsx:70-82`
- Modify: `frontend/src/components/TerminalLogsView.tsx:185-285, 310-325, 395-408`
- Test: `tests/terminalMobileLayout.test.ts`, `tests/terminalAccessoryBar.test.ts`, `tests/terminalHostSelector.test.ts`, `tests/frontendSplitPaneWorkspace.test.ts`, `tests/terminalUnifiedLayout.test.ts`

**Interfaces:**
- Consumes: `ConfirmDialog` (Task 2), `.no-scrollbar` (Task 1), new i18n keys (Task 2).
- Produces: Zero light-mode terminal gutter mismatch, `JetBrains Mono Variable` in Xterm, zero `window.confirm()` / `py-0.2` / `scrollbar-none` / `text-[8px]` / `text-[9px]` / candy classes across terminal shell components.

- [ ] **Step 1: Update assertions in `tests/terminalAccessoryBar.test.ts` and `tests/terminalMobileLayout.test.ts`**

- In `tests/terminalAccessoryBar.test.ts`: replace old `expect(content).toContain('bg-amber-600')` with `expect(content).toContain('bg-[var(--status-warning-bg)]')`, and `expect(content).toContain('bg-emerald-500/15')` with `expect(content).toContain('bg-[var(--status-success-bg)]')`.
- In `tests/terminalMobileLayout.test.ts`: update `<span className="hidden sm:inline text-[10px]">` expectation to `<span className="hidden sm:inline text-[11px]">`.

- [ ] **Step 2: Run targeted tests to verify they fail before implementation**

Run: `npm test -- tests/terminalAccessoryBar.test.ts tests/terminalMobileLayout.test.ts`
Expected: FAIL on the updated token and font-size expectations.

- [ ] **Step 3: Polish `frontend/src/components/WebTerminalView.tsx`**

- Line 962: change `fontFamily` to `"'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace"`.
- In the Xterm init `useEffect`, after opening the terminal, wait on `document.fonts?.ready` (guarded by `isDisposed` / `isMountedRef`) and trigger `safeFit(false)` once fonts settle.
- Line 2803: replace `window.confirm(t('webTerminal.resetConfirm'))` with state `isResetConfirmOpen` and render `<ConfirmDialog isOpen={isResetConfirmOpen} onClose={() => setIsResetConfirmOpen(false)} onConfirm={() => { setIsResetConfirmOpen(false); executeReset(); }} title={t('webTerminal.resetSession')} description={t('webTerminal.resetConfirm')} confirmText={t('webTerminal.resetSession')} />`.
- Line 2938 & 2959: change status badge `rounded-full text-[10px]` → `rounded-md text-[11px]` and inner `<span className="hidden sm:inline text-[11px]">`.
- Line 2989: change select-mode active class to `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)] shadow-sm`.
- Line 3081: change xterm canvas wrapper from `bg-[var(--bg-canvas)]` to `bg-[var(--bg-terminal)]`.

- [ ] **Step 4: Polish `frontend/src/components/UnifiedTerminalView.tsx`**

- Line 553: replace `window.confirm(t('webTerminal.resetConfirm'))` with `isResetConfirmOpen` state driving `<ConfirmDialog>` at root end.
- Line 731: change select-mode active class to `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)] shadow-sm`.
- Line 818: change reset button hover to `hover:bg-[var(--status-danger-bg)] hover:text-[var(--status-danger-text)] hover:border-[var(--status-danger-border)]`.
- Line 897 & 1025-1026: wire `t('common.moreActions', '更多操作')`, `t('common.lightTheme', '亮色主题')`, `t('common.darkTheme', '暗色主题')`, and unify mobile `<Sun>` / `<Moon>` icon color to `text-[var(--text-secondary)]`.
- Line 1165, 1171, 1209-1210, 1252, 1259: replace `py-0.2` → `py-0.5`, `text-[9px]` / `text-[10px]` → `text-[11px]`, and wire splitter `title={t('webTerminal.splitterTooltip', '双击恢复 50% 居中，拖拽调整比例')}`.

- [ ] **Step 5: Polish `frontend/src/components/terminal/TerminalHostSelector.tsx`**

- Line 180-200: replace `window.confirm(...)` in `handleClearOfflineHosts` with `setIsOpen(false); setIsClearOfflineConfirmOpen(true);` and execute the DELETE request inside `confirmClearOfflineHosts`, rendered with `<ConfirmDialog isOpen={isClearOfflineConfirmOpen} isLoading={isClearingOffline} ... />`.
- Line 384: change popover `z-[9999]` → `z-[55]`.
- Line 401 & 522: bump `text-[10px]` → `text-[11px]`.
- Lines 689-694 & 716-720: switch copied button state class from `ui-btn-primary` + `text-[var(--status-success-text)]` to conditional `${copiedInstall ? 'rounded-lg bg-[var(--status-success-bg)] text-[var(--status-success-text)] border border-[var(--status-success-border)]' : 'ui-btn-primary'}` (and same for `copied`), keeping `<Check className="w-3.5 h-3.5" />` in `currentColor`.

- [ ] **Step 6: Polish `TerminalAccessoryBar.tsx`, `TerminalSelectionToolbar.tsx`, and `TerminalLogsView.tsx`**

- `TerminalAccessoryBar.tsx`:
  - Line 85: `scrollbar-none` → `no-scrollbar`.
  - Line 135 (`ALT` active): `bg-purple-50 text-purple-700 border-purple-200 dark:bg-purple-500/15 dark:text-purple-300 dark:border-purple-400/35`.
  - Line 150 (`SHIFT` active): `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)]`.
  - Line 167 (`^C`): `bg-[var(--status-danger-bg)] hover:opacity-90 text-[var(--status-danger-text)] border-[var(--status-danger-border)]`.
  - Lines 179, 230, 407 (`OK`, `^B`, `Done`): `bg-[var(--status-success-bg)] hover:opacity-90 text-[var(--status-success-text)] border-[var(--status-success-border)]`.
  - Lines 194, 206 (`^D`, `^Z`): `bg-[var(--status-warning-bg)] hover:opacity-90 text-[var(--status-warning-text)] border-[var(--status-warning-border)]`.
- `TerminalSelectionToolbar.tsx`: line 76 `text-[10px]` → `text-[11px]`.
- `TerminalLogsView.tsx`:
  - Remove lines 216-225 macOS traffic-light dots (`#EF4444`/`#F59E0B`/`#10B981`), keep a clean `TerminalIcon` badge in its place.
  - Line 188, 194, 260, 277, 402: replace `py-0.2` → `py-0.5`, `text-[9px]` / `text-[10px]` → `text-[11px]`.
  - Line 319: replace `<div ... text-[8px]>▼</div>` with `<ChevronDown className="w-3 h-3 pointer-events-none absolute right-1.5 top-1/2 -translate-y-1/2 text-[var(--text-muted)]" />`.

- [ ] **Step 7: Run all Task 3 test suites**

Run: `npm test -- tests/terminalAccessoryBar.test.ts tests/terminalMobileLayout.test.ts tests/terminalHostSelector.test.ts tests/frontendSplitPaneWorkspace.test.ts tests/terminalUnifiedLayout.test.ts tests/terminalMobileFullscreenHeader.test.ts`
Expected: PASS

- [ ] **Step 8: Commit Task 3**

```bash
git add frontend/src/components/WebTerminalView.tsx frontend/src/components/UnifiedTerminalView.tsx frontend/src/components/terminal/TerminalHostSelector.tsx frontend/src/components/terminal/TerminalAccessoryBar.tsx frontend/src/components/terminal/components/TerminalSelectionToolbar.tsx frontend/src/components/TerminalLogsView.tsx tests/terminalAccessoryBar.test.ts tests/terminalMobileLayout.test.ts
git commit -m "fix(ui): polish terminal surface, offline mono font, HostSelector contrast, and ConfirmDialog wiring"
```

---

### Task 4: Modals, Drawers & Media Preview Polish

**Files:**
- Modify: `frontend/src/components/terminal/TerminalImagePreviewModal.tsx:262-435`
- Modify: `frontend/src/components/terminal/TerminalPdfPreviewModal.tsx:48-70`
- Modify: `frontend/src/components/terminal/TerminalScriptDrawer.tsx:180-265, 330-350, 410-420`
- Modify: `frontend/src/components/terminal/components/CreateTaskModal.tsx:45-106`
- Modify: `frontend/src/components/terminal/components/CronJobModal.tsx:280-305, 365-380, 405-420`
- Modify: `frontend/src/components/terminal/components/CronLogModal.tsx:265-272`
- Modify: `frontend/src/components/terminal/components/TaskLogModal.tsx:324-370, 585-595`
- Test: `tests/modalShell.test.ts`, `tests/fileManagerMarkdownAndPdf.test.ts`, `tests/frontendTaskSubTab.test.ts`

**Interfaces:**
- Consumes: `ModalShell` (`fullscreen`), `ConfirmDialog` (Task 2), `.ui-canvas-dot-grid` & `.no-scrollbar` (Task 1), new i18n keys (Task 2).
- Produces: True fullscreen media previews, theme-reactive image canvas, nested `ConfirmDialog` over `TerminalScriptDrawer` & `TaskLogModal`, and zero `window.confirm()` / candy buttons / dead classes across all modals and drawers.

- [ ] **Step 1: Update `TerminalImagePreviewModal.tsx` and `TerminalPdfPreviewModal.tsx`**

- `TerminalImagePreviewModal.tsx`:
  - Pass `fullscreen={isMaximized}` to `ModalShell` (keep `maxWidthClassName="max-w-5xl"` and `heightClassName="h-[88dvh]"`).
  - Replace hardcoded `bg-zinc-950/90` canvas and inline white dot-grid div with `.ui-canvas-dot-grid` on the viewport canvas.
  - Expand `<img>` initial fit class when maximized: `${isMaximized ? 'max-w-[94vw] max-h-[86vh]' : 'max-w-[82vw] max-h-[72vh]'}`.
  - Change bottom floating hint pill from `rounded-full text-[10px]` to `rounded-lg text-[11px]`; bump remaining `text-[10px]` labels in toolbar to `text-[11px]`.
- `TerminalPdfPreviewModal.tsx`:
  - Pass `fullscreen={isMaximized}` to `ModalShell` (keep `maxWidthClassName="max-w-5xl"` and `heightClassName="h-[88dvh]"`).
  - Bump size badge `text-[10px]` → `text-[11px]`.

- [ ] **Step 2: Update `TerminalScriptDrawer.tsx` and `TaskLogModal.tsx` with nested `ConfirmDialog`**

- `TerminalScriptDrawer.tsx`:
  - Replace `window.confirm(...)` in `handleDelete` with `isDeleteConfirmOpen` + `isDeleting` state and `<ConfirmDialog isOpen={isDeleteConfirmOpen} isLoading={isDeleting} ... />` (mounts at `z-[60]` above the drawer).
  - Line 230: replace hardcoded `bg-emerald-600 hover:bg-emerald-500 text-white` save button with semantic success style `flex items-center space-x-1.5 px-3 py-1.5 rounded-lg bg-[var(--status-success-bg)] hover:opacity-90 text-[var(--status-success-text)] border border-[var(--status-success-border)] text-xs font-medium transition-all`.
  - Lines 336, 341: replace `py-0.2` → `py-0.5`, `text-[10px]` → `text-[11px]`.
- `TaskLogModal.tsx`:
  - Replace `window.confirm(...)` in `handleKill` with `isKillConfirmOpen` state triggering `<ConfirmDialog isOpen={isKillConfirmOpen} isLoading={isKilling} onConfirm={executeKill} ... />` (mounts at `z-[60]` above `TaskLogModal`).

- [ ] **Step 3: Update `CreateTaskModal.tsx`, `CronJobModal.tsx`, and `CronLogModal.tsx`**

- `CreateTaskModal.tsx`: replace hardcoded Chinese strings (`超时时间必须为正整数`, `启动任务失败`, `正在启动...`) with `t('tasks.createModal.invalidTimeout', ...)`, `t('tasks.createModal.startFailed', ...)`, `t('tasks.createModal.starting', ...)`.
- `CronJobModal.tsx`:
  - Line 284: `scrollbar-none` → `no-scrollbar`.
  - Line 300: `text-[10px]` → `text-[11px]`.
  - Lines 368, 376, 414: wire `t('cron.modal.loadingScripts', '加载脚本列表中...')`, `t('cron.modal.selectScriptPlaceholder', '-- 请选择脚本 --')`, `t('cron.modal.advancedOptions', '高级选项 (并发策略、超时、工作目录)')`.
- `CronLogModal.tsx`: line 268 change skipped icon container `rounded-full` → `rounded-xl`.

- [ ] **Step 4: Run targeted modal & feature tests**

Run: `npm test -- tests/modalShell.test.ts tests/fileManagerMarkdownAndPdf.test.ts tests/frontendTaskSubTab.test.ts tests/frontendTerminalCronView.test.ts`
Expected: PASS

- [ ] **Step 5: Commit Task 4**

```bash
git add frontend/src/components/terminal/TerminalImagePreviewModal.tsx frontend/src/components/terminal/TerminalPdfPreviewModal.tsx frontend/src/components/terminal/TerminalScriptDrawer.tsx frontend/src/components/terminal/components/CreateTaskModal.tsx frontend/src/components/terminal/components/CronJobModal.tsx frontend/src/components/terminal/components/CronLogModal.tsx frontend/src/components/terminal/components/TaskLogModal.tsx
git commit -m "fix(ui): fix media maximize/canvas, nested ConfirmDialogs, and modal i18n/tokens"
```

---

### Task 5: Core Business Views (FileManager, Tasks, Cron, Proxy) Portal Toasts, ConfirmDialog & Responsive Polish

**Files:**
- Modify: `frontend/src/components/terminal/TerminalFileManagerView.tsx:720-750, 875-940, 980-995, 1190-1255, 1365-1450`
- Modify: `frontend/src/components/terminal/TerminalTaskView.tsx:330-370, 480-680, 810-898`
- Modify: `frontend/src/components/terminal/TerminalCronView.tsx:355-400, 520-690, 730-965`
- Modify: `frontend/src/components/terminal/TerminalProxyView.tsx:655-680, 775-785, 830-1060, 1110-1125, 1220-1250`
- Test: `tests/fileManagerMarkdownAndPdf.test.ts`, `tests/frontendMobileCronAndTaskViews.test.ts`, `tests/frontendTaskSubTab.test.ts`, `tests/frontendTerminalCronView.test.ts`, `tests/proxyUi.test.ts`

**Interfaces:**
- Consumes: `ToastPortal` (Task 2), `ConfirmDialog` (Task 2), `.ui-btn-danger` & `.no-scrollbar` (Task 1).
- Produces: All 4 business views render Toasts above `ModalShell` at `z-[70]`, Monaco uses `JetBrains Mono Variable`, mobile search inputs support `16px` without cramping, and zero `window.confirm()` / `py-0.2` / `scrollbar-none` / `bg-rose-600` / `text-[10px]` remain.

- [ ] **Step 1: Update `TerminalFileManagerView.tsx`**

- Lines 724-748, 920, 987: replace bare `text-rose-400`/`text-emerald-400`/`text-sky-400`/`text-orange-400` file icons with semantic tokens (`--status-danger-text`, `--status-success-text`, `--status-info-text`, `--accent-text`, `--status-warning-text`) and folder icon `text-amber-600 dark:text-amber-400 fill-amber-500/15`.
- Lines 877-887: make mobile toolbar search container `flex-1 min-w-[140px] sm:flex-none` and input `w-full sm:w-40 sm:focus:w-52` (with right action container `flex flex-wrap sm:flex-nowrap items-center gap-1.5 w-full sm:w-auto`).
- Lines 1191-1226: replace the manual delete `<ModalShell>` (with `bg-rose-600`) with `<ConfirmDialog isOpen={Boolean(deleteTarget)} isLoading={deleting} ... />`.
- Lines 1245, 1249: bump `text-[10px]` → `text-[11px]`.
- Lines 1376-1385: add `fontFamily: "'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace"` and `fontLigatures: false` to Monaco `options`.
- Lines 1416-1445: replace inline fixed toast block with `<ToastPortal toasts={toasts} onDismiss={dismissToast} position="bottom-right" />`.

- [ ] **Step 2: Update `TerminalTaskView.tsx`**

- Lines 331-365: make toolbar action container `flex flex-wrap sm:flex-nowrap items-center gap-2 w-full sm:w-auto`, search wrapper `relative flex-1 min-w-[140px] sm:flex-none`, search input `ui-input pl-8 pr-3 py-1.5 w-full sm:w-56 transition-all`.
- Line 485: `scrollbar-none` → `no-scrollbar`.
- Lines 508, 577-635: replace `py-0.2` → `py-0.5`, `text-[10px]` → `text-[11px]`.
- Lines 661 & 816: replace both `window.confirm(...)` calls with `killConfirmTaskId` state (`useState<string | null>(null)`) + `isKillingTask` state, driving a single `<ConfirmDialog>` at the bottom of the component.
- Lines 869-895: replace inline `absolute bottom-4 right-4 z-50` toast block with `<ToastPortal toasts={toasts} onDismiss={removeToast} position="bottom-right" />`.

- [ ] **Step 3: Update `TerminalCronView.tsx`**

- Lines 359-398: make toolbar action container `flex flex-wrap sm:flex-nowrap items-center gap-2 w-full sm:w-auto`, search wrapper `relative flex-1 min-w-[140px] sm:flex-none`, search input `ui-input pl-8 pr-3 py-1.5 w-full sm:w-48 transition-all`.
- Lines 522-590, 737: replace `py-0.2` → `py-0.5`, `text-[10px]` → `text-[11px]`.
- Lines 659 & 877: replace hardcoded `bg-rose-600 hover:bg-rose-500 text-white` confirm-delete buttons with `ui-btn-danger` (keeping `min-h-[36px] px-3 py-1.5` on mobile and `px-2.5 py-1 text-xs` on desktop).
- Lines 935-961: replace inline fixed toast block with `<ToastPortal toasts={toasts} onDismiss={removeToast} position="top-right" />`.

- [ ] **Step 4: Update `TerminalProxyView.tsx`**

- Lines 658-665: replace inline toast block with `<ToastPortal toasts={toastMessage ? [{ id: 'proxy-toast', message: toastMessage.text, type: toastMessage.type }] : []} onDismiss={() => setToastMessage(null)} position="top-right" />`.
- Line 867: replace hardcoded `bg-rose-600 hover:bg-rose-500 text-white` stop-speedtest button with `ui-btn-danger flex items-center space-x-1.5 px-3.5 py-1.5 cursor-pointer`.
- Lines 675, 779, 835, 898, 921, 948, 971, 1052, 1116, 1224, 1238: replace `py-0.2` → `py-0.5` and bump `text-[10px]` → `text-[11px]`.

- [ ] **Step 5: Run all Task 5 test suites**

Run: `npm test -- tests/fileManagerMarkdownAndPdf.test.ts tests/frontendMobileCronAndTaskViews.test.ts tests/frontendTaskSubTab.test.ts tests/frontendTerminalCronView.test.ts tests/proxyUi.test.ts`
Expected: PASS

- [ ] **Step 6: Commit Task 5**

```bash
git add frontend/src/components/terminal/TerminalFileManagerView.tsx frontend/src/components/terminal/TerminalTaskView.tsx frontend/src/components/terminal/TerminalCronView.tsx frontend/src/components/terminal/TerminalProxyView.tsx
git commit -m "fix(ui): wire ToastPortal/ConfirmDialog, Monaco mono font, semantic icons, and mobile search"
```

---

### Task 6: Global Architecture Guard Tests & Full Build Verification

**Files:**
- Modify: `tests/enterpriseThemeSystem.test.ts`

**Interfaces:**
- Consumes: All modified files from Tasks 1–5.
- Produces: Comprehensive static regression guard preventing any re-introduction of dead Tailwind classes, `window.confirm()`, tiny fonts, candy buttons, missing favicon/meta, or font/surface drift.

- [ ] **Step 1: Expand `tests/enterpriseThemeSystem.test.ts`**

Add assertions enforcing:
1. `index.css` contains `'PingFang SC'`, `'Microsoft YaHei'`, `--code-bg: #f8f9fb;`, `.ui-btn-danger`, `.no-scrollbar`, `.ui-canvas-dot-grid`, `.ui-modal-shell` with `box-shadow: var(--shadow-popover);`, and dual-gradient dark `.ui-ambient-stage`.
2. `frontend/index.html` contains `<meta name="theme-color"` and `inIframe`; `frontend/public/favicon.svg` exists.
3. `WebTerminalView.tsx` uses `bg-[var(--bg-terminal)]` and `'JetBrains Mono Variable'`; `TerminalFileManagerView.tsx` Monaco options configure `JetBrains Mono Variable`.
4. Full `frontend/src` anti-pattern scan asserts zero occurrences of:
   - `\bpy-0\.2\b`
   - `\bscrollbar-none\b`
   - `window\.confirm\(`
   - `\btext-\[(?:8|9)px\]`
   - `\bbg-(?:purple|amber|emerald|rose)-600\b`
   - `\bbg-zinc-950/90\b`
5. All 4 toast-bearing views (`TerminalFileManagerView.tsx`, `TerminalCronView.tsx`, `TerminalTaskView.tsx`, `TerminalProxyView.tsx`) import and use `ToastPortal`; all confirm-bearing components (`UnifiedTerminalView.tsx`, `WebTerminalView.tsx`, `TerminalHostSelector.tsx`, `TerminalScriptDrawer.tsx`, `TerminalTaskView.tsx`, `TaskLogModal.tsx`, `TerminalFileManagerView.tsx`) use `ConfirmDialog`.

- [ ] **Step 2: Run full frontend/theme test suite, typecheck, and production frontend build**

Run:
```bash
npm run typecheck
npm run build:frontend
npm test -- tests/enterpriseThemeSystem.test.ts tests/autoHostThemeSync.test.ts tests/modalShell.test.ts tests/terminalAccessoryBar.test.ts tests/terminalMobileLayout.test.ts tests/terminalHostSelector.test.ts tests/terminalUnifiedLayout.test.ts tests/terminalMobileFullscreenHeader.test.ts tests/frontendSplitPaneWorkspace.test.ts tests/frontendLoginView.test.ts tests/frontendAuthContext.test.ts tests/frontendMobileCronAndTaskViews.test.ts tests/frontendTaskSubTab.test.ts tests/frontendTerminalCronView.test.ts tests/fileManagerMarkdownAndPdf.test.ts tests/proxyUi.test.ts
```
Verify built artifacts:
- `dist/frontend/favicon.svg` exists;
- `dist/frontend/assets/index-*.css` contains `.no-scrollbar`, `.ui-btn-danger`, `.ui-canvas-dot-grid`, and zero `py-0\.2`.

- [ ] **Step 3: Commit Task 6**

```bash
git add tests/enterpriseThemeSystem.test.ts
git commit -m "test(ui): enforce Obsidian Azure polish, Portal Toast/ConfirmDialog, and anti-pattern guards"
```
