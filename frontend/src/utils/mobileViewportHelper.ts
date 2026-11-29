export interface KeyboardOffsetResult {
  isKeyboardShowing: boolean;
  translateY: number;
}

/**
 * Calculates whether the virtual keyboard is open and how much translateY
 * needs to be applied to push content upwards like a messaging app.
 * Requires `isInputFocused` to prevent false positives from mobile browser chrome.
 */
export function calculateKeyboardTranslateY({
  baseHeight,
  viewportHeight,
  offsetTop = 0,
  isInputFocused = true,
}: {
  baseHeight: number;
  viewportHeight: number;
  offsetTop?: number;
  isInputFocused?: boolean;
}): KeyboardOffsetResult {
  if (baseHeight <= 0 || viewportHeight <= 0) {
    return { isKeyboardShowing: false, translateY: 0 };
  }

  const rawDiff = baseHeight - viewportHeight;
  // Threshold: keyboard height is typically >= 150px or >= 18% of screen height
  const threshold = Math.min(150, baseHeight * 0.18);
  const isKeyboardShowing = isInputFocused && rawDiff > threshold;

  if (!isKeyboardShowing) {
    return { isKeyboardShowing: false, translateY: 0 };
  }

  const translateY = Math.max(0, rawDiff - (offsetTop || 0));
  return {
    isKeyboardShowing: true,
    translateY,
  };
}

/**
 * Determines whether the terminal should suppress pty resize and fitAddon.fit()
 * to prevent jarring terminal re-flows when the mobile virtual keyboard toggles.
 */
export function shouldBlockPtyResize({
  baseWidth,
  currentWidth,
  isKeyboardShowing,
  isMobile,
  standalone = true,
  isInputFocused = true,
}: {
  baseWidth: number;
  currentWidth: number;
  isKeyboardShowing: boolean;
  isMobile: boolean;
  standalone?: boolean;
  isInputFocused?: boolean;
}): boolean {
  if (!isMobile || !standalone || !isInputFocused) {
    return false;
  }

  // If width changes significantly (e.g. device rotation between portrait and landscape), allow resize
  if (Math.abs(currentWidth - baseWidth) > 20) {
    return false;
  }

  // While keyboard is showing on mobile, block PTY resize
  return isKeyboardShowing;
}

export interface CursorLineHitOptions {
  touchBufferRow: number;
  cursorBufferRow: number;
  tolerance?: number;
}

/**
 * Determines whether a mobile touch coordinate falls on or directly adjacent
 * to the terminal's active cursor line (within tolerance, default 1 row).
 * Guards against non-finite or negative row indexes.
 */
export function isTouchOnCursorLine({
  touchBufferRow,
  cursorBufferRow,
  tolerance = 1,
}: CursorLineHitOptions): boolean {
  if (
    !Number.isFinite(touchBufferRow) ||
    !Number.isFinite(cursorBufferRow) ||
    !Number.isFinite(tolerance) ||
    touchBufferRow < 0 ||
    cursorBufferRow < 0
  ) {
    return false;
  }

  const effectiveTolerance = Math.max(0, tolerance);
  return Math.abs(touchBufferRow - cursorBufferRow) <= effectiveTolerance;
}

/**
 * Encodes a 0-based terminal viewport cell coordinate (col, viewportRow) into a 1-based
 * SGR (1006) mouse left-click press + release sequence for TUI apps (e.g. Claude Code).
 */
export function encodeSgrMouseTap(col: number, viewportRow: number): string {
  if (!Number.isFinite(col) || !Number.isFinite(viewportRow) || col < 0 || viewportRow < 0) {
    return '';
  }
  const col1 = Math.trunc(col) + 1;
  const row1 = Math.trunc(viewportRow) + 1;
  return `\x1b[<0;${col1};${row1}M\x1b[<0;${col1};${row1}m`;
}

export interface ForceResizeDedupOptions {
  cols: number;
  rows: number;
  force: boolean;
  lastSentCols: number;
  lastSentRows: number;
  lastForcedResizeAt: number;
  now?: number;
  dedupWindowMs?: number;
}

/**
 * Suppresses redundant forced resize (SIGWINCH nudge) frames for identical dimensions
 * within a short attach/reconnect window (e.g., overlapping ws.onopen, activeHostId,
 * and document.fonts.ready ladder probes), while always allowing initial sync or
 * genuine dimension changes.
 */
export function shouldSkipDuplicateForceResize({
  cols,
  rows,
  force,
  lastSentCols,
  lastSentRows,
  lastForcedResizeAt,
  now = Date.now(),
  dedupWindowMs = 800,
}: ForceResizeDedupOptions): boolean {
  if (!force) {
    return false;
  }
  if (lastSentCols <= 0 || lastSentRows <= 0) {
    return false;
  }
  if (cols !== lastSentCols || rows !== lastSentRows) {
    return false;
  }
  if (lastForcedResizeAt <= 0) {
    return false;
  }
  const elapsed = now - lastForcedResizeAt;
  return elapsed >= 0 && elapsed < dedupWindowMs;
}

