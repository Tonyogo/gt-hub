import * as fs from 'fs';
import * as path from 'path';
import { shouldSkipDuplicateForceResize } from '../frontend/src/utils/mobileViewportHelper';

describe('Terminal Fullscreen Resize Repaint Stabilization', () => {
  const unifiedPath = path.resolve(__dirname, '../frontend/src/components/UnifiedTerminalView.tsx');
  const webTerminalPath = path.resolve(__dirname, '../frontend/src/components/WebTerminalView.tsx');

  let unifiedContent: string;
  let webTerminalContent: string;

  beforeAll(() => {
    unifiedContent = fs.readFileSync(unifiedPath, 'utf-8');
    webTerminalContent = fs.readFileSync(webTerminalPath, 'utf-8');
  });

  it('containers should not have transition-all on geometric properties to prevent resize storms', () => {
    // The root return container in UnifiedTerminalView should not use transition-all
    const unifiedRootContainerMatch = unifiedContent.match(/return\s*\(\s*<div[\s\S]*?className=\{`([\s\S]*?)`\}/);
    expect(unifiedRootContainerMatch).toBeTruthy();
    const unifiedRootClassName = unifiedRootContainerMatch![1];
    expect(unifiedRootClassName).not.toMatch(/\btransition-all\b/);
    expect(unifiedRootClassName).toContain('transition-none');

    // The root return container in WebTerminalView should not use transition-all
    const webTerminalRootContainerMatch = webTerminalContent.match(/return\s*\(\s*<div[\s\S]*?className=\{`([\s\S]*?)`\}/);
    expect(webTerminalRootContainerMatch).toBeTruthy();
    const webTerminalRootClassName = webTerminalRootContainerMatch![1];
    expect(webTerminalRootClassName).not.toMatch(/\btransition-all\b/);
    expect(webTerminalRootClassName).toContain('transition-none');
  });

  it('WebTerminalView should manage isRefitting state to lock scrolling during resize refit', () => {
    expect(webTerminalContent).toContain('isRefitting');
    expect(webTerminalContent).toContain('isRefittingRef');
    // term.write callback must check isRefittingRef before scrolling
    expect(webTerminalContent).toMatch(/!isRefittingRef\.current/);
  });

  it('WebTerminalView should apply subtle visual opacity transition during refit', () => {
    expect(webTerminalContent).toMatch(/isRefitting\s*\?\s*['"]opacity-40/);
  });

  it('WebTerminalView sends client ping heartbeat every 15s and ignores pong responses', () => {
    expect(webTerminalContent).toContain('pingIntervalRef');
    expect(webTerminalContent).toMatch(/pingIntervalRef\.current\s*=\s*setInterval\(\(\)\s*=>\s*\{[\s\S]*?\{ type: 'ping' \}/);
    expect(webTerminalContent).toContain("if (parsed.type === 'pong')");
    expect(webTerminalContent).toContain('clearPingInterval()');
  });

  it('WebTerminalView stabilizes sendResize and safeFit dependencies and UnifiedTerminalView memoizes handleHostChange', () => {
    // sendResize must not re-trigger on mobile viewport changes
    expect(webTerminalContent).toMatch(/const sendResize = useCallback\([\s\S]*?\},\s*\[\]\);/);
    // safeFit must only depend on sendResize and not re-trigger on viewport/standalone shifts
    expect(webTerminalContent).toMatch(/const safeFit = useCallback\([\s\S]*?\},\s*\[sendResize\]\);/);
    // handleHostChange in UnifiedTerminalView must be memoized
    expect(unifiedContent).toMatch(/const handleHostChange = useCallback\(\(newHostId: string\) =>/);
  });

  it('terminalWs sets TCP keepalive on underlying HTTP upgrade sockets', () => {
    const wsRoutePath = path.resolve(__dirname, '../src/terminal/routes/terminalWs.ts');
    const wsRouteContent = fs.readFileSync(wsRoutePath, 'utf-8');
    expect(wsRouteContent).toMatch(/setKeepAlive\(true,\s*10000\)/);
  });

  it('WebTerminalView does not force SIGWINCH nudge (safeFit(true)) on window focus, visibility restore, or subTab activation', () => {
    const visStart = webTerminalContent.indexOf('const handleVisibilityOrOnline = () => {');
    const visEnd = webTerminalContent.indexOf("document.addEventListener('visibilitychange'", visStart);
    const visAndFocusBlock = webTerminalContent.slice(visStart, visEnd);
    expect(visAndFocusBlock).not.toContain('safeFit(true)');
    expect(visAndFocusBlock).toContain('safeFit(false)');

    const isActiveStart = webTerminalContent.indexOf('// Background buffer flush when transitioning to active tab');
    const isActiveEnd = webTerminalContent.indexOf('}, [isActive, safeFit]);', isActiveStart);
    const isActiveBlock = webTerminalContent.slice(isActiveStart, isActiveEnd);
    expect(isActiveBlock).not.toContain('safeFit(true)');
    expect(isActiveBlock).toContain('safeFit(false)');
  });

  it('shouldSkipDuplicateForceResize suppresses redundant same-dimension forced resizes within the attach window', () => {
    // First forced sync after connect/reset (lastSentCols === 0) must never be skipped
    expect(
      shouldSkipDuplicateForceResize({
        cols: 120,
        rows: 40,
        force: true,
        lastSentCols: 0,
        lastSentRows: 0,
        lastForcedResizeAt: 0,
        now: 1000,
      })
    ).toBe(false);

    // Duplicate forced resize with identical dimensions within 800ms window (e.g. 60ms/500ms ladder probes) is skipped
    expect(
      shouldSkipDuplicateForceResize({
        cols: 120,
        rows: 40,
        force: true,
        lastSentCols: 120,
        lastSentRows: 40,
        lastForcedResizeAt: 1000,
        now: 1060,
      })
    ).toBe(true);
    expect(
      shouldSkipDuplicateForceResize({
        cols: 120,
        rows: 40,
        force: true,
        lastSentCols: 120,
        lastSentRows: 40,
        lastForcedResizeAt: 1000,
        now: 1500,
      })
    ).toBe(true);

    // Dimension change within window (e.g. font load / container settle) must NOT be skipped
    expect(
      shouldSkipDuplicateForceResize({
        cols: 124,
        rows: 40,
        force: true,
        lastSentCols: 120,
        lastSentRows: 40,
        lastForcedResizeAt: 1000,
        now: 1500,
      })
    ).toBe(false);

    // After dedup window expires, explicit forced resize is allowed again
    expect(
      shouldSkipDuplicateForceResize({
        cols: 120,
        rows: 40,
        force: true,
        lastSentCols: 120,
        lastSentRows: 40,
        lastForcedResizeAt: 1000,
        now: 1850,
      })
    ).toBe(false);
  });

  it('WebTerminalView deduplicates overlapping forced resizes in sendResize and clears ws.onopen fit timers on reconnect', () => {
    expect(webTerminalContent).toContain('shouldSkipDuplicateForceResize');
    expect(webTerminalContent).toContain('lastForcedResizeAtRef');
    expect(webTerminalContent).toContain('onOpenFitTimersRef');

    const clearStart = webTerminalContent.indexOf('const clearReconnectTimers = useCallback');
    const clearEnd = webTerminalContent.indexOf('const initWebSocket =', clearStart);
    const clearBlock = webTerminalContent.slice(clearStart, clearEnd);
    expect(clearBlock).toContain('onOpenFitTimersRef');
  });
});
