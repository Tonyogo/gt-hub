import React, { useEffect, useRef, useState, useCallback, useMemo, useImperativeHandle } from 'react';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { CanvasAddon } from '@xterm/addon-canvas';
import '@xterm/xterm/css/xterm.css';
import {
  RefreshCw,
  Trash2,
  Maximize2,
  Minimize2,
  ZoomIn,
  ZoomOut,
  ArrowLeft,
  ArrowDown,
  TerminalSquare,
  FileText,
  Copy,
  Check,
  X,
  TextSelect,
  Plus,
  ScrollText,
  ClipboardPaste,
} from 'lucide-react';
import { useTranslation } from '../i18n/LanguageContext';
import { useTheme } from '../theme/ThemeContext';
import { TerminalAccessoryBar } from './terminal/TerminalAccessoryBar';
import { TerminalHostSelector } from './terminal/TerminalHostSelector';
import {
  isSyntheticTerminalReport,
  isUnsolicitedShellDeviceReport,
  updateRemoteAltScreenState,
  extractIncompleteEscapeTail,
} from '../utils/terminalFilter';
import {
  encodeModifierKey,
  adaptNavigationSequenceToMode,
} from '../utils/terminalKeyEncoder';
import {
  calculateKeyboardTranslateY,
  shouldBlockPtyResize,
  isTouchOnCursorLine,
  encodeSgrMouseTap,
  shouldSkipDuplicateForceResize,
} from '../utils/mobileViewportHelper';
import {
  isUserAtBottom,
  shouldScrollToBottom,
  scrollToBottomSafe,
  stepTouchScrollLines,
  computeTouchVelocity,
  stepMomentumVelocity,
  applyViewportTouchScrollDelta,
  patchXtermNoopSelectionRefresh,
  patchXtermTransparentScrollbar,
  flushXtermScrollFrameSync,
  stepAlternateScreenScroll,
  AlternateScrollState,
} from '../utils/terminalScrollHelper';
import {
  calculateMagnifierPosition,
  extractMagnifierSlice,
} from '../utils/terminalMagnifierHelper';
import {
  attachMobileImeHandler,
  patchCompositionHelper,
  TerminalImeController,
} from '../utils/terminalImeHelper';
import { requestAuthTicket } from '../utils/apiClient';
import {
  isBinaryControlPacket,
  decodeBinaryControlFrame,
  encodeBinaryControlFrame,
  isBinaryTerminalPacket,
  decodeBinaryTerminalFrame,
  encodeBinaryTerminalFrame,
  parseTerminalTextControlFrame,
  toUint8Array,
} from '../utils/terminalProtocol';
import { useTerminalSelection } from './terminal/hooks/useTerminalSelection';
import { useTerminalIme } from './terminal/hooks/useTerminalIme';
import { TerminalMagnifierBubble } from './terminal/components/TerminalMagnifierBubble';
import { TerminalSelectionToolbar } from './terminal/components/TerminalSelectionToolbar';
import { TerminalEmptyState } from './terminal/components/TerminalEmptyState';
import { TerminalScriptDrawer } from './terminal/TerminalScriptDrawer';
import { ConfirmDialog } from './ui/ConfirmDialog';
import { TerminalWriteScheduler, BackgroundBufferQueue } from '../utils/terminalStreamHelper';


const DARK_TERMINAL_THEME = {
  background: '#07080a',
  foreground: '#f4f6f9',
  cursor: '#60a5fa',
  cursorAccent: '#07080a',
  selectionBackground: 'rgba(59, 130, 246, 0.32)',
  black: '#07080a',
  red: '#f43f5e',
  green: '#10b981',
  yellow: '#f59e0b',
  blue: '#3b82f6',
  magenta: '#d946ef',
  cyan: '#06b6d4',
  white: '#f4f6f9',
  brightBlack: '#646b7a',
  brightRed: '#fb7185',
  brightGreen: '#34d399',
  brightYellow: '#fbbf24',
  brightBlue: '#60a5fa',
  brightMagenta: '#e879f9',
  brightCyan: '#38bdf8',
  brightWhite: '#ffffff',
};

const LIGHT_TERMINAL_THEME = {
  background: '#ffffff',
  foreground: '#111318',
  cursor: '#2563eb',
  cursorAccent: '#ffffff',
  selectionBackground: 'rgba(37, 99, 235, 0.2)',
  black: '#111318',
  red: '#dc2626',
  green: '#059669',
  yellow: '#b45309',
  blue: '#2563eb',
  magenta: '#7c3aed',
  cyan: '#0891b2',
  white: '#4b5262',
  brightBlack: '#646b7a',
  brightRed: '#e11d48',
  brightGreen: '#10b981',
  brightYellow: '#d97706',
  brightBlue: '#3b82f6',
  brightMagenta: '#9333ea',
  brightCyan: '#06b6d4',
  brightWhite: '#111318',
};

function initSafeCanvasAddon(term: Terminal): { canvasAddon: CanvasAddon | null; dispose: () => void } {
  try {
    const canvasAddon = new CanvasAddon();
    term.loadAddon(canvasAddon);
    return {
      canvasAddon,
      dispose: () => {
        try {
          canvasAddon.dispose();
        } catch (e) {
          console.warn('[WebTerminal] Error disposing CanvasAddon:', e);
        }
      },
    };
  } catch (err) {
    console.warn('[WebTerminal] Failed to load CanvasAddon, falling back to DOM renderer:', err);
    return {
      canvasAddon: null,
      dispose: () => {},
    };
  }
}

export interface WebTerminalHandle {
  zoomIn: () => void;
  zoomOut: () => void;
  reconnect: () => void;
  resetSession: () => void;
  toggleSelectMode: () => void;
  pasteClipboard: () => void;
  openScriptDrawer: () => void;
  fit: (force?: boolean) => void;
  scrollToBottomSafe?: () => void;
  isAtBottom?: () => boolean;
  updateCursorShift?: () => void;
  isSelectMode: boolean;
  closePaneSession: () => void;
  focus: () => void;
  setFontSizeSynced?: (size: number) => void;
}

export interface WebTerminalViewProps {
  adminKey: string;
  standalone?: boolean;
  onExitStandalone?: () => void;
  onToggleStandalone?: (val: boolean) => void;
  subTab?: 'interactive' | 'logs';
  onSubTabChange?: (tab: 'interactive' | 'logs') => void;
  controlledHostId?: string;
  onControlledHostChange?: (newHostId: string) => void;
  hideInnerHostSelector?: boolean;
  hideHeader?: boolean;
  hideAccessoryBar?: boolean;
  isActive?: boolean;
  onConnectionChange?: (status: { isConnected: boolean; isConnecting: boolean }) => void;
  onSelectModeChange?: (isSelect: boolean) => void;
  onRequestAddNode?: () => void;
  paneId?: 'main' | 'split';
  isFocusedPane?: boolean;
  onFocusPane?: () => void;
  onPaneExit?: () => void;
}

const WebTerminalView = React.forwardRef<WebTerminalHandle, WebTerminalViewProps>(function WebTerminalView({
  adminKey,
  standalone = false,
  onExitStandalone,
  onToggleStandalone,
  subTab,
  onSubTabChange,
  controlledHostId,
  onControlledHostChange,
  hideInnerHostSelector = false,
  hideHeader = false,
  hideAccessoryBar = false,
  isActive = true,
  onConnectionChange,
  onSelectModeChange,
  onRequestAddNode,
  paneId = 'main',
  isFocusedPane = true,
  onFocusPane,
  onPaneExit,
}: WebTerminalViewProps, ref) {
  const { t } = useTranslation();
  const { resolvedTheme } = useTheme();
  const terminalContainerRef = useRef<HTMLDivElement>(null);
  const xtermRef = useRef<Terminal | null>(null);
  const fitAddonRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  const onPaneExitRef = useRef(onPaneExit);
  useEffect(() => {
    onPaneExitRef.current = onPaneExit;
  }, [onPaneExit]);
  const paneIdRef = useRef(paneId);
  paneIdRef.current = paneId;
  const onFocusPaneRef = useRef(onFocusPane);
  useEffect(() => {
    onFocusPaneRef.current = onFocusPane;
  }, [onFocusPane]);

  const isActiveRef = useRef<boolean>(isActive);
  isActiveRef.current = isActive;

  const backgroundQueueRef = useRef<BackgroundBufferQueue>(new BackgroundBufferQueue());
  const writeSchedulerRef = useRef<TerminalWriteScheduler | null>(null);
  const canvasAddonRef = useRef<CanvasAddon | null>(null);
  const streamTextDecoderRef = useRef<TextDecoder>(new TextDecoder('utf-8'));
  const isRemoteAltScreenRef = useRef<boolean>(false);
  const altScreenEscapeTailRef = useRef<string>('');
  const magnifierRafRef = useRef<number | null>(null);

  const [isConnected, setIsConnected] = useState<boolean>(false);
  const [isConnecting, setIsConnecting] = useState<boolean>(true);
  const [reconnectCountdown, setReconnectCountdown] = useState<number>(0);
  const [isCtrlActive, setIsCtrlActive] = useState<boolean>(false);
  const [isAltActive, setIsAltActive] = useState<boolean>(false);
  const [isShiftActive, setIsShiftActive] = useState<boolean>(false);
  const [isKeyboardOpen, setIsKeyboardOpen] = useState<boolean>(false);
  const [hasSelection, setHasSelection] = useState<boolean>(false);
  const [selectedCharCount, setSelectedCharCount] = useState<number>(0);
  const [isSelectMode, setIsSelectMode] = useState<boolean>(false);
  const [isScriptDrawerOpen, setIsScriptDrawerOpen] = useState<boolean>(false);
  const [isResetConfirmOpen, setIsResetConfirmOpen] = useState<boolean>(false);
  const [magnifier, setMagnifier] = useState<{
    visible: boolean;
    x: number;
    y: number;
    textBefore: string;
    focusChar: string;
    textAfter: string;
    isFlippedBelow: boolean;
  }>({
    visible: false,
    x: 0,
    y: 0,
    textBefore: '',
    focusChar: ' ',
    textAfter: '',
    isFlippedBelow: false,
  });
  const [activeHostId, setActiveHostId] = useState<string>(() => {
    return controlledHostId !== undefined ? controlledHostId : (localStorage.getItem('terminal_active_host') || '');
  });
  const activeHostIdRef = useRef<string>(activeHostId);
  activeHostIdRef.current = activeHostId;

  const [toastMessage, setToastMessage] = useState<string | null>(null);
  const toastTimeoutRef = useRef<NodeJS.Timeout | null>(null);

  const [isRefitting, setIsRefitting] = useState<boolean>(false);
  const isRefittingRef = useRef<boolean>(false);
  const refitTimerRef = useRef<NodeJS.Timeout | null>(null);
  const resizeDebounceTimerRef = useRef<NodeJS.Timeout | null>(null);

  const isSelectModeRef = useRef<boolean>(false);
  isSelectModeRef.current = isSelectMode;

  const showToast = useCallback((msg: string) => {
    if (toastTimeoutRef.current) {
      clearTimeout(toastTimeoutRef.current);
    }
    setToastMessage(msg);
    toastTimeoutRef.current = setTimeout(() => {
      setToastMessage(null);
    }, 2000);
  }, []);

  const isCtrlActiveRef = useRef<boolean>(isCtrlActive);
  isCtrlActiveRef.current = isCtrlActive;

  const isAltActiveRef = useRef<boolean>(isAltActive);
  isAltActiveRef.current = isAltActive;

  const isShiftActiveRef = useRef<boolean>(isShiftActive);
  isShiftActiveRef.current = isShiftActive;

  const reconnectAttemptRef = useRef<number>(0);
  const countdownIntervalRef = useRef<NodeJS.Timeout | null>(null);
  const isMountedRef = useRef<boolean>(true);
  const isProcessExitedRef = useRef<boolean>(false);
  const isReplayingRef = useRef<boolean>(true);
  const replayTimerRef = useRef<NodeJS.Timeout | null>(null);
  const isInitialStandaloneMountRef = useRef<boolean>(true);
  const hasFirstDataFittedRef = useRef<boolean>(false);
  const [isAtBottom, setIsAtBottom] = useState<boolean>(true);
  const isAtBottomRef = useRef<boolean>(true);
  const isTouchScrollingActiveRef = useRef<boolean>(false);

  const lastSentColsRef = useRef<number>(0);
  const lastSentRowsRef = useRef<number>(0);
  const lastForcedResizeAtRef = useRef<number>(0);
  const onOpenFitTimersRef = useRef<NodeJS.Timeout[]>([]);
  const viewportDebounceTimerRef = useRef<NodeJS.Timeout | null>(null);
  const pingIntervalRef = useRef<NodeJS.Timeout | null>(null);
  const connectSeqRef = useRef<number>(0);
  const lastPongTimeRef = useRef<number>(Date.now());
  const binaryControlConfirmedRef = useRef<boolean>(false);
  const framedTerminalConfirmedRef = useRef<boolean>(false);

  const sendControlFrame = useCallback((ws: WebSocket | null, payload: Record<string, any>) => {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    if (binaryControlConfirmedRef.current) {
      ws.send(encodeBinaryControlFrame(payload, activeHostIdRef.current || paneIdRef.current || ''));
      return;
    }
    ws.send(`JSON:${JSON.stringify(payload)}`);
  }, []);

  const sendTerminalInputFrame = useCallback((ws: WebSocket | null, data: string) => {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    if (framedTerminalConfirmedRef.current) {
      ws.send(encodeBinaryTerminalFrame(data, paneIdRef.current || 'main'));
      return;
    }
    ws.send(data);
  }, []);

  const [isMobile, setIsMobile] = useState<boolean>(() => {
    return typeof window !== 'undefined'
      ? window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)
      : false;
  });
  const isMobileRef = useRef<boolean>(isMobile);
  useEffect(() => {
    isMobileRef.current = isMobile;
  }, [isMobile]);

  const standaloneRef = useRef<boolean>(standalone);
  useEffect(() => {
    standaloneRef.current = standalone;
  }, [standalone]);

  const clearPingInterval = useCallback(() => {
    if (pingIntervalRef.current) {
      clearInterval(pingIntervalRef.current);
      pingIntervalRef.current = null;
    }
  }, []);

  const [fontSize, setFontSize] = useState<number>(() => {
    const mobile = typeof window !== 'undefined'
      ? window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)
      : false;
    const storageKey = mobile ? 'terminal_font_size_mobile' : 'terminal_font_size';
    const saved = typeof localStorage !== 'undefined' ? localStorage.getItem(storageKey) : null;
    return saved ? parseInt(saved, 10) : (mobile ? 11 : 13);
  });

  // Mobile Visual Viewport tracking for virtual keyboard positioning
  const headerRef = useRef<HTMLDivElement>(null);
  const accessoryBarRef = useRef<HTMLDivElement>(null);
  const [viewportStyle, setViewportStyle] = useState<React.CSSProperties>({});

  const baseHeightRef = useRef<number>(typeof window !== 'undefined' ? window.innerHeight : 0);
  const baseWidthRef = useRef<number>(typeof window !== 'undefined' ? window.innerWidth : 0);
  const isKeyboardShowingRef = useRef<boolean>(false);

  useEffect(() => {
    if (typeof window !== 'undefined') {
      baseHeightRef.current = Math.max(baseHeightRef.current, window.innerHeight);
      baseWidthRef.current = window.innerWidth;
    }
  }, [standalone]);

  const handleHideKeyboard = () => {
    const textarea = terminalContainerRef.current?.querySelector('textarea');
    if (textarea) {
      textarea.blur();
    }
    (document.activeElement as HTMLElement)?.blur();
    setIsKeyboardOpen(false);
    isKeyboardShowingRef.current = false;
    cursorShiftYRef.current = 0;
    setCursorShiftY(0);

    // Multi-phase scroll reset for iOS Safari (immediate + 100ms + 320ms)
    if (typeof window !== 'undefined') {
      if (window.scrollY !== 0) {
        window.scrollTo(0, 0);
      }
      setTimeout(() => {
        if (typeof window !== 'undefined' && window.scrollY !== 0) {
          window.scrollTo(0, 0);
        }
      }, 100);
      setTimeout(() => {
        if (typeof window !== 'undefined' && window.scrollY !== 0) {
          window.scrollTo(0, 0);
        }
      }, 320);
    }

    // Always scroll xterm to bottom cursor line upon keyboard collapse unless user is actively scrolling
    if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
      scrollToBottomSafe(xtermRef.current);
      setTimeout(() => {
        if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
          scrollToBottomSafe(xtermRef.current);
        }
      }, 100);
      setTimeout(() => {
        if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
          scrollToBottomSafe(xtermRef.current);
        }
      }, 320);
    }

    const isWidthStable = Math.abs(window.innerWidth - baseWidthRef.current) <= 20;
    if (!isMobile || !standalone || !isWidthStable) {
      setTimeout(() => {
        if (isMountedRef.current) {
          safeFit(true);
        }
      }, 260);
    }
  };

  const fontSizeRef = useRef<number>(fontSize);
  fontSizeRef.current = fontSize;

  const [cursorShiftY, setCursorShiftY] = useState<number>(0);
  const cursorShiftYRef = useRef<number>(0);
  const updateCursorShiftRef = useRef<() => void>(() => {});

  const updateCursorShift = useCallback(() => {
    if (!isMountedRef.current || !xtermRef.current || !terminalContainerRef.current) return;
    const term = xtermRef.current;
    const container = terminalContainerRef.current;

    const isMobileDevice = isMobile || (typeof window !== 'undefined' && (window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)));
    const isKeyboardActive = isKeyboardShowingRef.current || isKeyboardOpen || (
      isMobileDevice && typeof window !== 'undefined' && window.visualViewport && (
        window.visualViewport.height < (baseHeightRef.current || window.innerHeight) * 0.85
      )
    );

    if (!isMobileDevice || !isKeyboardActive) {
      if (cursorShiftYRef.current !== 0) {
        cursorShiftYRef.current = 0;
        setCursorShiftY(0);
      }
      return;
    }

    const actualCellHeight = (term as any)._core?._renderService?.dimensions?.actualCellHeight;
    const screenEl = (term as any).element?.querySelector('.xterm-screen') as HTMLElement | null;
    const cellHeight = (typeof actualCellHeight === 'number' && actualCellHeight > 0)
      ? actualCellHeight
      : (screenEl && term.rows > 0 ? screenEl.clientHeight / term.rows : 0)
      || Math.max(12, fontSizeRef.current * 1.3);

    const totalScreenHeight = screenEl?.clientHeight || (term.rows * cellHeight);

    // Calculate visible terminal height directly from visual viewport geometry to avoid DOM measurement race conditions
    let visibleHeight = 0;
    if (typeof window !== 'undefined' && window.visualViewport) {
      const vv = window.visualViewport;
      const headerEl = (!hideHeader && headerRef.current)
        ? headerRef.current
        : (document.querySelector('.sticky.top-0') as HTMLElement | null);
      const headerHeight = headerEl ? (headerEl.offsetHeight || 44) : (!hideHeader ? 44 : 0);
      const accessoryBarHeight = (!hideAccessoryBar && activeHostId)
        ? (accessoryBarRef.current?.offsetHeight || 44)
        : 0;
      const padding = 16;
      visibleHeight = Math.max(100, Math.round(vv.height - headerHeight - accessoryBarHeight - padding));
    } else {
      visibleHeight = container.parentElement?.clientHeight || container.clientHeight || 300;
    }

    if (visibleHeight <= 0) {
      if (cursorShiftYRef.current !== 0) {
        cursorShiftYRef.current = 0;
        setCursorShiftY(0);
      }
      return;
    }

    // Cursor position within the active screen buffer (0-indexed)
    const cursorY = term.buffer?.active?.cursorY ?? (term.rows - 1);
    const cursorBottom = (cursorY + 1) * cellHeight;

    const maxShift = Math.max(0, Math.max(totalScreenHeight, term.rows * cellHeight) - visibleHeight);
    // Align cursor line with bottom of visible container, leaving 4px breathing room
    const targetShift = Math.max(0, cursorBottom - visibleHeight + 4);
    const shift = Math.min(maxShift, targetShift);
    const roundedShift = Math.round(shift);

    if (cursorShiftYRef.current !== roundedShift) {
      cursorShiftYRef.current = roundedShift;
      setCursorShiftY(roundedShift);
    }
  }, [isMobile, isKeyboardOpen, hideHeader, hideAccessoryBar, activeHostId]);

  useEffect(() => {
    updateCursorShiftRef.current = updateCursorShift;
  }, [updateCursorShift]);


  const sendResize = useCallback((cols: number, rows: number, force: boolean = false) => {
    if (cols <= 0 || rows <= 0) return;
    if (!force && cols === lastSentColsRef.current && rows === lastSentRowsRef.current) {
      return;
    }
    if (
      shouldSkipDuplicateForceResize({
        cols,
        rows,
        force,
        lastSentCols: lastSentColsRef.current,
        lastSentRows: lastSentRowsRef.current,
        lastForcedResizeAt: lastForcedResizeAtRef.current,
      })
    ) {
      return;
    }

    const isMobileDevice = isMobileRef.current || (typeof window !== 'undefined' && (window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)));
    if (isMobileDevice && !force && lastSentRowsRef.current > 0) {
      const isWidthUnchanged = Math.abs(cols - lastSentColsRef.current) <= 2;
      const isHeightShrunk = rows < lastSentRowsRef.current;
      const isKeyboardActive = isKeyboardShowingRef.current || (
        typeof window !== 'undefined' && window.visualViewport && window.visualViewport.height < (baseHeightRef.current || window.innerHeight) * 0.85
      );
      if (isWidthUnchanged && (isHeightShrunk || isKeyboardActive)) {
        console.debug(`[WebTerminal] Blocked mobile keyboard resize leak: ${cols}x${rows} (cached: ${lastSentColsRef.current}x${lastSentRowsRef.current})`);
        return;
      }
    }

    if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
      lastSentColsRef.current = cols;
      lastSentRowsRef.current = rows;
      lastForcedResizeAtRef.current = force ? Date.now() : 0;
      console.debug(`[WebTerminal] Sending resize to backend: ${cols}x${rows} (force=${force})`);
      sendControlFrame(wsRef.current, { type: 'resize', cols, rows, force });
    }
  }, [sendControlFrame]);

  const safeFit = useCallback((forceResize: boolean = false): boolean => {
    if (!isMountedRef.current || !fitAddonRef.current || !xtermRef.current || !terminalContainerRef.current) {
      return false;
    }
    const container = terminalContainerRef.current;
    if (container.clientWidth <= 0 || container.clientHeight <= 0) {
      return false;
    }

    const isMobileDevice = isMobile || (typeof window !== 'undefined' && (window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)));

    if (!forceResize && isMobile && standalone && isKeyboardShowingRef.current) {
      return false;
    }

    const isKeyboardActive = isKeyboardShowingRef.current || (
      isMobileDevice && typeof window !== 'undefined' && window.visualViewport && (
        window.visualViewport.height < (baseHeightRef.current || window.innerHeight) * 0.85
      )
    );

    if (!forceResize && isMobileDevice && isKeyboardActive) {
      return false;
    }

    if (!forceResize && isMobileDevice && lastSentRowsRef.current > 0) {
      const isWidthUnchanged = Math.abs(container.clientWidth - baseWidthRef.current) <= 25;
      const isHeightShrunk = typeof window !== 'undefined' && window.visualViewport && (
        window.visualViewport.height < (baseHeightRef.current || window.innerHeight) * 0.85
      );
      if (isWidthUnchanged && (isHeightShrunk || isKeyboardActive)) {
        return false;
      }
    }

    try {
      const term = xtermRef.current;
      const wasAtBottom = isUserAtBottom(term);
      const proposed = fitAddonRef.current.proposeDimensions();
      if (!proposed || proposed.cols <= 2 || proposed.rows <= 1) {
        return false;
      }
      if (!forceResize && isMobileDevice && lastSentRowsRef.current > 0) {
        const isColsStable = Math.abs(proposed.cols - lastSentColsRef.current) <= 2;
        if (isColsStable && (proposed.rows < lastSentRowsRef.current || isKeyboardActive)) {
          return false;
        }
      }
      if (
        !forceResize && proposed.cols === term.cols && proposed.rows === term.rows &&
        lastSentColsRef.current === proposed.cols &&
        lastSentRowsRef.current === proposed.rows
      ) {
        return true;
      }
      const prevCols = term.cols;
      const prevRows = term.rows;
      fitAddonRef.current.fit();
      const { cols, rows } = term;
      if (cols > 2 && rows > 1) {
        sendResize(cols, rows, forceResize);
        if (shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: term.buffer.active.type })) {
          scrollToBottomSafe(term);
        }
        if (forceResize || cols !== prevCols || rows !== prevRows) {
          term.refresh(0, Math.max(0, rows - 1));
        }
        return true;
      }
    } catch (err) {
      console.debug('[WebTerminal] safeFit bypassed:', err);
    }
    return false;
  }, [sendResize]);

  const safeFitRef = useRef(safeFit);
  safeFitRef.current = safeFit;

  const clearReconnectTimers = useCallback(() => {
    if (countdownIntervalRef.current) {
      clearInterval(countdownIntervalRef.current);
      countdownIntervalRef.current = null;
    }
    if (onOpenFitTimersRef.current.length > 0) {
      onOpenFitTimersRef.current.forEach((t) => clearTimeout(t));
      onOpenFitTimersRef.current = [];
    }
    clearPingInterval();
    setReconnectCountdown(0);
  }, [clearPingInterval]);

  const initWebSocket = useCallback(() => {
    const currentSeq = ++connectSeqRef.current;
    clearReconnectTimers();
    isProcessExitedRef.current = false;
    isReplayingRef.current = true;
    hasFirstDataFittedRef.current = false;
    lastSentColsRef.current = 0;
    lastSentRowsRef.current = 0;
    lastForcedResizeAtRef.current = 0;
    binaryControlConfirmedRef.current = false;
    framedTerminalConfirmedRef.current = false;

    if (wsRef.current) {
      const oldWs = wsRef.current;
      oldWs.onopen = null;
      oldWs.onmessage = null;
      oldWs.onerror = null;
      oldWs.onclose = null;
      try {
        oldWs.close();
      } catch {}
      wsRef.current = null;
    }

    if (!activeHostIdRef.current) {
      setIsConnecting(false);
      setIsConnected(false);
      return;
    }

    setIsConnecting(true);
    setIsConnected(false);

    (async () => {
      const ticket = adminKey ? await requestAuthTicket(adminKey) : null;
      if (!isMountedRef.current || currentSeq !== connectSeqRef.current) return;

      const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
      const host = window.location.host;
      const ticketParam = ticket ? `ticket=${encodeURIComponent(ticket)}` : (adminKey ? `x-admin-key=${encodeURIComponent(adminKey)}` : '');
      const paneParam = paneId && paneId !== 'main' ? `&paneId=${encodeURIComponent(paneId)}` : '';
      const wsUrl = `${protocol}//${host}/api/terminal/ws?${ticketParam ? ticketParam + '&' : ''}hostId=${encodeURIComponent(activeHostIdRef.current)}${paneParam}&binaryControl=1&framedTerminal=1`;

      const ws = new WebSocket(wsUrl);
      ws.binaryType = 'arraybuffer';
      wsRef.current = ws;

      ws.onopen = () => {
        lastPongTimeRef.current = Date.now();
        binaryControlConfirmedRef.current = false;
        framedTerminalConfirmedRef.current = false;
        console.debug('[WebTerminal] WebSocket connection established successfully');
        setIsConnecting(false);
        setIsConnected(true);
        reconnectAttemptRef.current = 0;
        clearReconnectTimers();
        clearPingInterval();

        // Probe Hub binaryControl & framedTerminal support immediately
        try {
          ws.send(`JSON:${JSON.stringify({ type: 'ping' })}`);
        } catch {}

        // Start ping heartbeat (every 15 seconds) to prevent reverse proxy/NAT idle drop
        pingIntervalRef.current = setInterval(() => {
          if (Date.now() - lastPongTimeRef.current > 35000) {
            console.warn('[WebTerminal] Heartbeat pong timeout (>35s), closing stale WebSocket');
            clearPingInterval();
            try {
              wsRef.current?.close(4000, 'Heartbeat pong timeout');
            } catch {}
            triggerReconnect();
            return;
          }
          if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
            try {
              sendControlFrame(wsRef.current, { type: 'ping' });
            } catch {}
          }
        }, 15000);

        // Reset xterm buffer so replayed history stream does not duplicate existing content
        if (xtermRef.current) {
          xtermRef.current.clear();
          xtermRef.current.reset();
        }
        isRemoteAltScreenRef.current = false;
        altScreenEscapeTailRef.current = '';
        backgroundQueueRef.current.clear();
        writeSchedulerRef.current?.clear();
        streamTextDecoderRef.current.decode();

        isReplayingRef.current = true;
        if (replayTimerRef.current) {
          clearTimeout(replayTimerRef.current);
        }
        replayTimerRef.current = setTimeout(() => {
          isReplayingRef.current = false;
          scrollToBottomSafe(xtermRef.current);
        }, 600);

        lastSentColsRef.current = 0;
        lastSentRowsRef.current = 0;
        lastForcedResizeAtRef.current = 0;
        const fitTimers: NodeJS.Timeout[] = [];
        if (!safeFit(true)) {
          fitTimers.push(setTimeout(() => safeFit(true), 80));
        }
        fitTimers.push(setTimeout(() => safeFit(false), 250));
        fitTimers.push(setTimeout(() => safeFit(false), 600));
        onOpenFitTimersRef.current = fitTimers;
      };

      ws.onmessage = (event) => {
        lastPongTimeRef.current = Date.now();
        const term = xtermRef.current;
        if (!hasFirstDataFittedRef.current || (term && (term.cols <= 2 || term.rows <= 1))) {
          hasFirstDataFittedRef.current = true;
          safeFit(lastSentColsRef.current === 0);
        }

        const handleParsedControl = (parsed: Record<string, any>): boolean => {
          if (parsed.type === 'agent_offline') {
            try {
              ws.close(1012, 'Agent disconnected');
            } catch {
              try { ws.close(); } catch {}
            }
            return true;
          }
          if (parsed.type === 'pane_exit') {
            isProcessExitedRef.current = true;
            setIsConnected(false);
            setIsConnecting(false);
            clearReconnectTimers();
            onPaneExitRef.current?.();
            return true;
          }
          if (parsed.type === 'pong') {
            if (parsed.framedTerminal === true) {
              framedTerminalConfirmedRef.current = true;
            }
            // Server keepalive heartbeat response
            return true;
          }
          console.debug('[WebTerminal] Received backend control message:', parsed);
          if (parsed.type === 'reset') {
            console.debug('[WebTerminal] Received reset signal from backend, clearing buffer and muting synthetic reports');
            isRemoteAltScreenRef.current = false;
            altScreenEscapeTailRef.current = '';
            backgroundQueueRef.current.clear();
            writeSchedulerRef.current?.clear();
            streamTextDecoderRef.current.decode();
            xtermRef.current?.clear();
            xtermRef.current?.reset();
            isReplayingRef.current = true;
            if (replayTimerRef.current) {
              clearTimeout(replayTimerRef.current);
            }
            replayTimerRef.current = setTimeout(() => {
              isReplayingRef.current = false;
              scrollToBottomSafe(xtermRef.current);
            }, 600);
            if (fitAddonRef.current && xtermRef.current) {
              fitAddonRef.current.fit();
              sendResize(xtermRef.current.cols, xtermRef.current.rows);
              scrollToBottomSafe(xtermRef.current);
            }
            return true;
          }
          if (parsed.type === 'status' && parsed.event === 'exit') {
            xtermRef.current?.writeln('\r\n\x1b[33m[Process Completed]\x1b[0m\r\n');
            isProcessExitedRef.current = true;
            setIsConnected(false);
            clearReconnectTimers();
            return true;
          }
          return false;
        };

        const data = event.data;
        if (typeof data === 'string') {
          if (!binaryControlConfirmedRef.current && data.startsWith('JSON:')) {
            const parsed = parseTerminalTextControlFrame(data);
            if (parsed && handleParsedControl(parsed)) {
              return;
            }
          }

          const combinedAltChunk = altScreenEscapeTailRef.current ? altScreenEscapeTailRef.current + data : data;
          isRemoteAltScreenRef.current = updateRemoteAltScreenState(isRemoteAltScreenRef.current, combinedAltChunk);
          altScreenEscapeTailRef.current = extractIncompleteEscapeTail(combinedAltChunk);

          if (!isActiveRef.current) {
            backgroundQueueRef.current.push(data);
            return;
          }

          if (writeSchedulerRef.current) {
            writeSchedulerRef.current.push(data);
          } else {
            const term = xtermRef.current;
            const wasAtBottom = isAtBottomRef.current;
            term?.write(data, () => {
              if (
                !isRefittingRef.current &&
                shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: term?.buffer.active.type }) &&
                (isReplayingRef.current || (term && term.buffer.active.viewportY < term.buffer.active.baseY))
              ) {
                scrollToBottomSafe(term);
              }
              if (isReplayingRef.current) {
                term?.refresh(0, Math.max(0, (term.rows || 1) - 1));
                isReplayingRef.current = false;
              }
            });
          }
        } else if (data instanceof ArrayBuffer || ArrayBuffer.isView(data)) {
          const binaryBytes = toUint8Array(data);
          if (!binaryBytes) return;
          if (isBinaryControlPacket(binaryBytes)) {
            const parsed = decodeBinaryControlFrame(binaryBytes);
            if (parsed) {
              binaryControlConfirmedRef.current = true;
              handleParsedControl(parsed);
            }
            return;
          }
          let payloadBytes = binaryBytes;
          if (isBinaryTerminalPacket(binaryBytes)) {
            const decoded = decodeBinaryTerminalFrame(binaryBytes);
            if (!decoded) return;
            binaryControlConfirmedRef.current = true;
            framedTerminalConfirmedRef.current = true;
            payloadBytes = decoded.payload;
            if (payloadBytes.length === 0) return;
          }
          const text = streamTextDecoderRef.current.decode(payloadBytes, { stream: true });
          const combinedAltChunk = altScreenEscapeTailRef.current ? altScreenEscapeTailRef.current + text : text;
          isRemoteAltScreenRef.current = updateRemoteAltScreenState(isRemoteAltScreenRef.current, combinedAltChunk);
          altScreenEscapeTailRef.current = extractIncompleteEscapeTail(combinedAltChunk);

          if (!isActiveRef.current) {
            backgroundQueueRef.current.push(payloadBytes);
            return;
          }

          if (writeSchedulerRef.current) {
            writeSchedulerRef.current.push(text);
          } else {
            const term = xtermRef.current;
            const wasAtBottom = isAtBottomRef.current;
            term?.write(payloadBytes, () => {
              if (
                !isRefittingRef.current &&
                shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: term?.buffer.active.type }) &&
                (isReplayingRef.current || (term && term.buffer.active.viewportY < term.buffer.active.baseY))
              ) {
                scrollToBottomSafe(term);
              }
              if (isReplayingRef.current) {
                term?.refresh(0, Math.max(0, (term.rows || 1) - 1));
                isReplayingRef.current = false;
              }
            });
          }
        }
      };

    const triggerReconnect = () => {
      setIsConnecting(false);
      setIsConnected(false);

      if (!isMountedRef.current || isProcessExitedRef.current) {
        return;
      }

      clearReconnectTimers();
      const delayMs = Math.min(15000, 1000 * Math.pow(2, reconnectAttemptRef.current));
      let remaining = Math.ceil(delayMs / 1000);
      setReconnectCountdown(remaining);
      reconnectAttemptRef.current += 1;

      countdownIntervalRef.current = setInterval(() => {
        remaining -= 1;
        setReconnectCountdown(remaining);
        if (remaining <= 0) {
          clearReconnectTimers();
          initWebSocket();
        }
      }, 1000);
    };

    ws.onclose = () => {
      clearPingInterval();
      triggerReconnect();
    };

    ws.onerror = (err) => {
      clearPingInterval();
      console.debug('[WebTerminal] WebSocket encountered error:', err);
    };
    })();
  }, [adminKey, clearReconnectTimers, sendResize, clearPingInterval]);

  // Lock body scroll and set overscroll-behavior when standalone is active
  useEffect(() => {
    if (standalone) {
      const originalOverflow = document.body.style.overflow;
      const originalOverscroll = document.body.style.overscrollBehavior;
      const originalTouchAction = document.body.style.touchAction;
      const originalPosition = document.body.style.position;
      const originalWidth = document.body.style.width;
      const originalHeight = document.body.style.height;

      document.body.style.overflow = 'hidden';
      document.body.style.overscrollBehavior = 'none';
      document.body.style.touchAction = 'pan-y';
      document.body.style.position = 'fixed';
      document.body.style.width = '100%';
      document.body.style.height = '100%';
      document.documentElement.style.overflow = 'hidden';
      document.documentElement.style.overscrollBehavior = 'none';

      return () => {
        document.body.style.overflow = originalOverflow;
        document.body.style.overscrollBehavior = originalOverscroll;
        document.body.style.touchAction = originalTouchAction;
        document.body.style.position = originalPosition;
        document.body.style.width = originalWidth;
        document.body.style.height = originalHeight;
        document.documentElement.style.overflow = '';
        document.documentElement.style.overscrollBehavior = '';
      };
    }
  }, [standalone]);

  // Initialize xterm instance
  useEffect(() => {
    if (!terminalContainerRef.current) return;
    isMountedRef.current = true;

    const MAX_SCROLLBACK_LINES = 2000;
    const defaultScrollback = 10000;
    const configuredScrollback = typeof localStorage !== 'undefined'
      ? parseInt(localStorage.getItem('terminal_scrollback_lines') || '', 10)
      : NaN;
    const scrollback = !isNaN(configuredScrollback) && configuredScrollback > 0
      ? Math.min(defaultScrollback, configuredScrollback)
      : defaultScrollback;

    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize,
      fontFamily: "'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace",
      convertEol: false,
      scrollback: scrollback,
      macOptionIsMeta: true,
      altClickMovesCursor: true,
      theme: resolvedTheme === 'dark' ? DARK_TERMINAL_THEME : LIGHT_TERMINAL_THEME,
      allowProposedApi: true,
      overviewRulerWidth: 0,
    });

    // Intercept CSI 3J (Erase Saved Lines) to prevent applications like Claude Code
    // from wiping the terminal scrollback history (trimStart).
    const csiDisposable = term.parser.registerCsiHandler({ final: 'J' }, (params) => {
      const code = typeof params[0] === 'number' ? params[0] : (Array.isArray(params[0]) ? params[0][0] : 0);
      if (code === 3) {
        return true;
      }
      return false;
    });

    // Intercept DECRQM for private mode 2026 (Synchronized Output capability probe).
    // Respond with DECRPM: \x1b[?2026;2$y (mode reset/supported) or 1$y (if sync active),
    // allowing Claude Code / agy to detect synchronized output support and negotiate flicker-free output.
    const decrqmDisposable = term.parser.registerCsiHandler(
      { prefix: '?', intermediates: '$', final: 'p' },
      (params) => {
        const mode = typeof params[0] === 'number' ? params[0] : (Array.isArray(params[0]) ? params[0][0] : 0);
        if (mode === 2026) {
          if (isReplayingRef.current) {
            return true;
          }
          const isSync = writeSchedulerRef.current?.isSyncActive?.() ?? false;
          const response = `\x1b[?2026;${isSync ? 1 : 2}$y`;
          sendTerminalInputFrame(wsRef.current, response);
          return true;
        }
        return false;
      }
    );

    // Intercept and consume DECSET 2026 and DECRST 2026 without xterm warning
    const syncSetDisposable = term.parser.registerCsiHandler({ prefix: '?', final: 'h' }, (params) => {
      const mode = typeof params[0] === 'number' ? params[0] : (Array.isArray(params[0]) ? params[0][0] : 0);
      if (mode === 2026) return true;
      return false;
    });
    const syncResetDisposable = term.parser.registerCsiHandler({ prefix: '?', final: 'l' }, (params) => {
      const mode = typeof params[0] === 'number' ? params[0] : (Array.isArray(params[0]) ? params[0][0] : 0);
      if (mode === 2026) return true;
      return false;
    });

    const fitAddon = new FitAddon();
    const webLinksAddon = new WebLinksAddon();

    term.loadAddon(fitAddon);
    term.loadAddon(webLinksAddon);
    term.open(terminalContainerRef.current);
    patchCompositionHelper(term);
    patchXtermNoopSelectionRefresh(term);

    // Initialize CanvasAddon for 2D canvas offscreen double-buffered rendering.
    // Automatically falls back to DOM renderer if CanvasAddon fails to load.
    const canvasAddonHandle = initSafeCanvasAddon(term);
    canvasAddonRef.current = canvasAddonHandle.canvasAddon;

    patchXtermTransparentScrollbar(term);

    const getNow = () => (typeof performance !== 'undefined' && typeof performance.now === 'function' ? performance.now() : Date.now());
    let altScrollState: AlternateScrollState = {
      accumulatedPx: 0,
      lastEventTimeMs: 0,
      lastDispatchTimeMs: 0,
    };

    // iTerm2-style Alternate Screen Mouse Wheel / Trackpad Scroll:
    // When in Alternate Screen (Claude Code full-screen / transcript view, vim, htop, less),
    // pace scroll events: line-by-line SGR wheel sequences when mouse tracking is active,
    // or PageUp / PageDown keys with threshold and cooldown.
    term.attachCustomWheelEventHandler((domEvent: WheelEvent) => {
      if (term.buffer.active.type === 'alternate' && isRemoteAltScreenRef.current) {
        const mouseTrackingActive = Boolean(term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none');
        const stepRes = stepAlternateScreenScroll({
          state: altScrollState,
          deltaY: domEvent.deltaY,
          deltaMode: domEvent.deltaMode,
          nowMs: getNow(),
          mouseTrackingActive,
        });
        altScrollState = stepRes.nextState;
        if (stepRes.payload) {
          sendTerminalInputFrame(wsRef.current, stepRes.payload);
        }
        return false;
      } else {
        altScrollState = { accumulatedPx: 0, lastEventTimeMs: 0, lastDispatchTimeMs: 0 };
        if (term.buffer.active.type !== 'alternate' && term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none') {
          (term as any)._core?.coreMouseService?.reset?.();
        }
        if (term.buffer.active.type !== 'alternate') {
          return true;
        }
        return false;
      }
    });

    if (isMobileRef.current && terminalContainerRef.current) {
      const initialViewport = terminalContainerRef.current.querySelector('.xterm-viewport') as HTMLElement | null;
      const initialScreen = terminalContainerRef.current.querySelector('.xterm-screen') as HTMLElement | null;
      const initialXterm = terminalContainerRef.current.querySelector('.xterm') as HTMLElement | null;
      if (initialViewport) initialViewport.style.touchAction = 'none';
      if (initialScreen) initialScreen.style.touchAction = 'none';
      if (initialXterm) initialXterm.style.touchAction = 'none';
    }

    // Code-server mobile textarea optimization
    const helperTextarea = terminalContainerRef.current.querySelector('textarea');
    let handleFocus: (() => void) | null = null;
    let handleBlur: (() => void) | null = null;
    let imeController: TerminalImeController | null = null;
    if (helperTextarea) {
      helperTextarea.setAttribute('autocapitalize', 'none');
      helperTextarea.setAttribute('autocomplete', 'off');
      helperTextarea.setAttribute('autocorrect', 'off');
      helperTextarea.setAttribute('spellcheck', 'false');
      helperTextarea.setAttribute('tabindex', '0');
      helperTextarea.setAttribute('aria-label', 'Terminal input');
      helperTextarea.setAttribute('enterkeyhint', 'done');

      handleFocus = () => {
        onFocusPaneRef.current?.();
        setIsKeyboardOpen(true);
        setTimeout(() => updateViewport(), 50);
      };
      handleBlur = () => {
        setIsKeyboardOpen(false);
        isKeyboardShowingRef.current = false;
        cursorShiftYRef.current = 0;
        setCursorShiftY(0);
        if (typeof window !== 'undefined') {
          if (window.scrollY !== 0) {
            window.scrollTo(0, 0);
          }
          setTimeout(() => {
            if (typeof window !== 'undefined' && window.scrollY !== 0) {
              window.scrollTo(0, 0);
            }
          }, 100);
          setTimeout(() => {
            if (typeof window !== 'undefined' && window.scrollY !== 0) {
              window.scrollTo(0, 0);
            }
          }, 320);
        }
        if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
          scrollToBottomSafe(xtermRef.current);
          setTimeout(() => {
            if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
              scrollToBottomSafe(xtermRef.current);
            }
          }, 100);
          setTimeout(() => {
            if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
              scrollToBottomSafe(xtermRef.current);
            }
          }, 320);
        }
      };
      helperTextarea.addEventListener('focus', handleFocus);
      helperTextarea.addEventListener('blur', handleBlur);

      imeController = attachMobileImeHandler({
        textarea: helperTextarea,
        onDirectInput: (data) => {
          if (!isMountedRef.current || !xtermRef.current) return;
          term.input(data, true);
        },
      });
    }

    xtermRef.current = term;
    fitAddonRef.current = fitAddon;

    writeSchedulerRef.current = new TerminalWriteScheduler((batch: string, done: () => void) => {
      if (!isMountedRef.current || !xtermRef.current) {
        done();
        return;
      }
      const t = xtermRef.current;
      const wasAtBottom = isAtBottomRef.current;
      t.write(batch, () => {
        done();
        if (
          !isRefittingRef.current &&
          shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: t?.buffer.active.type }) &&
          (isReplayingRef.current || t.buffer.active.viewportY < t.buffer.active.baseY)
        ) {
          scrollToBottomSafe(t);
        }
        if (isReplayingRef.current && (writeSchedulerRef.current?.pendingBytes() ?? 0) === 0) {
          isReplayingRef.current = false;
        }
      });
    }, 8, 64 * 1024, 4096);

    let cursorShiftRaf: number | null = null;
    const scheduleCursorShift = () => {
      // Only schedule cursor shift when mobile virtual keyboard is actively showing
      if (!isKeyboardShowingRef.current && !isKeyboardOpen) return;
      if (cursorShiftRaf !== null) return;
      if (typeof requestAnimationFrame !== 'undefined') {
        cursorShiftRaf = requestAnimationFrame(() => {
          cursorShiftRaf = null;
          if (!isMountedRef.current) return;
          updateCursorShiftRef.current?.();
        });
      } else {
        updateCursorShiftRef.current?.();
      }
    };

    const cursorMoveDisposable = term.onCursorMove(() => {
      scheduleCursorShift();
    });
    const lineFeedDisposable = term.onLineFeed(() => {
      scheduleCursorShift();
    });
    const renderDisposable = term.onRender(() => {
      scheduleCursorShift();
    });
    let scrollDebounceTimer: NodeJS.Timeout | null = null;
    const scrollDisposable = term.onScroll(() => {
      if (!term || !isMountedRef.current) return;
      if (term.buffer.active.type === 'alternate') {
        if (!isAtBottomRef.current) {
          isAtBottomRef.current = true;
          setIsAtBottom(true);
        }
        return;
      }
      const atBottom = isUserAtBottom(term);
      isAtBottomRef.current = atBottom;
      if (isTouchScrollingActiveRef.current) {
        return;
      }
      if (scrollDebounceTimer) clearTimeout(scrollDebounceTimer);
      scrollDebounceTimer = setTimeout(() => {
        if (!isMountedRef.current) return;
        setIsAtBottom((prev) => (prev !== isAtBottomRef.current ? isAtBottomRef.current : prev));
      }, 100);
    });

    const syncAtBottomAfterTouchScroll = () => {
      isTouchScrollingActiveRef.current = false;
      if (scrollDebounceTimer) {
        clearTimeout(scrollDebounceTimer);
        scrollDebounceTimer = null;
      }
      if (!term || !isMountedRef.current) return;
      if (term.buffer.active.type === 'alternate') {
        if (!isAtBottomRef.current) {
          isAtBottomRef.current = true;
          setIsAtBottom(true);
        }
        return;
      }
      const atBottom = isUserAtBottom(term);
      isAtBottomRef.current = atBottom;
      setIsAtBottom((prev) => (prev !== isAtBottomRef.current ? isAtBottomRef.current : prev));
    };

    // Virtual modifier keyboard event handler (CTRL/ALT key combination interception & auto-release)
    term.attachCustomKeyEventHandler((domEvent: KeyboardEvent) => {
      if (domEvent.type !== 'keydown') {
        return true;
      }

      // Ignore CapsLock to prevent accidental duplicate inputs or unwanted behavior when toggling IME
      if (domEvent.keyCode === 20 || domEvent.key === 'CapsLock' || (domEvent as any).code === 'CapsLock') {
        return false;
      }

      const isCtrl = isCtrlActiveRef.current;
      const isAlt = isAltActiveRef.current;
      const isShift = isShiftActiveRef.current;

      if (!isCtrl && !isAlt && !isShift) {
        return true;
      }

      const encoded = encodeModifierKey(domEvent, isCtrl, isAlt, isShift);
      if (encoded !== null) {
        sendTerminalInputFrame(wsRef.current, encoded);
        term.focus();
        scrollToBottomSafe(term);

        setIsCtrlActive(false);
        setIsAltActive(false);
        setIsShiftActive(false);
        isCtrlActiveRef.current = false;
        isAltActiveRef.current = false;
        isShiftActiveRef.current = false;

        domEvent.preventDefault();
        domEvent.stopPropagation();
        return false;
      }

      return true;
    });

    // Track selection changes on xterm instance (throttled via RAF to prevent drag-select jank)
    let selectionRaf: number | null = null;
    const syncSelectionState = () => {
      if (!isMountedRef.current) return;
      const selected = term.hasSelection();
      setHasSelection((prev) => (prev !== selected ? selected : prev));
      if (selected) {
        if (isSelectModeRef.current) {
          const text = term.getSelection();
          setSelectedCharCount((prev) => (prev !== text.length ? text.length : prev));
        }
      } else {
        setSelectedCharCount((prev) => (prev !== 0 ? 0 : prev));
      }
    };
    const selectionDisposable = term.onSelectionChange(() => {
      if (selectionRaf !== null) return;
      if (typeof requestAnimationFrame !== 'undefined') {
        selectionRaf = requestAnimationFrame(() => {
          selectionRaf = null;
          syncSelectionState();
        });
      } else {
        syncSelectionState();
      }
    });

    // Observe container resize with RAF debouncing and mobile keyboard suppression
    let resizeRaf: number | null = null;
    let lastContainerWidth = 0;
    let lastContainerHeight = 0;

    const resizeObserver = new ResizeObserver(() => {
      if (resizeRaf !== null) {
        cancelAnimationFrame(resizeRaf);
      }
      resizeRaf = requestAnimationFrame(() => {
        resizeRaf = null;
        if (!isMountedRef.current || !terminalContainerRef.current) return;
        const width = terminalContainerRef.current.clientWidth;
        const height = terminalContainerRef.current.clientHeight;
        if (width <= 0 || height <= 0) return;

        // Skip if dimensions have not changed
        if (width === lastContainerWidth && height === lastContainerHeight) {
          return;
        }
        lastContainerWidth = width;
        lastContainerHeight = height;

        // Suppress fitting when mobile keyboard is open to avoid shrinking terminal rows
        if (isKeyboardShowingRef.current) {
          updateCursorShiftRef.current?.();
          return;
        }

        // Direct mobile virtual keyboard check to eliminate any race condition with updateViewport
        const isMobileDevice = isMobile || (typeof window !== 'undefined' && (window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)));
        if (isMobileDevice) {
          const isWidthStable = Math.abs(width - baseWidthRef.current) <= 25;
          const isKeyboardActive = (
            (typeof window !== 'undefined' && window.visualViewport && window.visualViewport.height < (baseHeightRef.current || window.innerHeight) * 0.85) ||
            isKeyboardShowingRef.current
          );
          if (isWidthStable && (isKeyboardActive || isKeyboardShowingRef.current)) {
            updateCursorShiftRef.current?.();
            return;
          }
        }

        safeFitRef.current?.(false);
      });
    });

    if (terminalContainerRef.current) {
      resizeObserver.observe(terminalContainerRef.current);
    }

    // Mobile Touch Gesture & Kinetic Momentum Scrolling
    let touchStartY = 0;
    let touchStartX = 0;
    let lastTouchY = 0;
    let touchStartTime = 0;
    let lastTouchMoveTime = 0;
    let touchVelocityY = 0;
    let isDragging = false;
    let accumulatedDeltaY = 0;
    let pendingTouchDeltaY = 0;
    let touchScrollRaf: number | null = null;
    let momentumRaf: number | null = null;
    let selectionStartPos: { col: number; viewportRow: number; bufferRow: number } | null = null;
    const container = terminalContainerRef.current;

    const stopMomentumScroll = () => {
      if (touchScrollRaf !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(touchScrollRaf);
        }
        touchScrollRaf = null;
      }
      pendingTouchDeltaY = 0;
      if (momentumRaf !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(momentumRaf);
        }
        momentumRaf = null;
      }
      touchVelocityY = 0;
    };

    const getTouchLineHeight = () => {
      const viewportRowHeight = (term as any)._core?.viewport?._currentRowHeight;
      if (typeof viewportRowHeight === 'number' && viewportRowHeight > 4) {
        return viewportRowHeight;
      }
      const renderService = (term as any)._core?._renderService;
      const cssCellHeight = renderService?.dimensions?.css?.cell?.height;
      if (typeof cssCellHeight === 'number' && cssCellHeight > 4) {
        return cssCellHeight;
      }
      const screenEl = container?.querySelector('.xterm-screen') as HTMLElement | null;
      if (screenEl && term.rows > 0 && screenEl.clientHeight > 0) {
        return screenEl.clientHeight / term.rows;
      }
      return Math.max(12, fontSizeRef.current * 1.3);
    };

    const applyScrollDelta = (deltaPx: number): boolean => {
      if (!term || !isMountedRef.current) return true;
      if (term.buffer?.active?.type === 'alternate') {
        if (!isRemoteAltScreenRef.current) {
          altScrollState = { accumulatedPx: 0, lastEventTimeMs: 0, lastDispatchTimeMs: 0 };
          return true;
        }
        const mouseTrackingActive = Boolean(term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none');
        const touchLineHeight = getTouchLineHeight();
        const mobileLineThresholdPx = Math.max(16, Math.round(touchLineHeight * 1.15));
        const stepRes = stepAlternateScreenScroll({
          state: altScrollState,
          deltaY: deltaPx,
          deltaMode: 0,
          nowMs: getNow(),
          mouseTrackingActive,
          lineThresholdPx: mobileLineThresholdPx,
          maxLineStepsPerEvent: 5,
        });
        altScrollState = stepRes.nextState;
        if (stepRes.payload) {
          sendTerminalInputFrame(wsRef.current, stepRes.payload);
        }
        return false;
      }
      const viewportEl = container?.querySelector('.xterm-viewport') as HTMLElement | null;
      const lineHeight = getTouchLineHeight();
      const res = applyViewportTouchScrollDelta({
        viewportEl,
        deltaY: deltaPx,
        lineHeight,
        accumulatedDeltaY,
        syncViewportScrollTop: false,
      });

      accumulatedDeltaY = res.remainderDeltaY;

      if (res.linesToScroll !== 0) {
        const linesToScroll = res.linesToScroll;
        term.scrollLines(linesToScroll);
        flushXtermScrollFrameSync(term);
        const active = term.buffer?.active;
        if (active) {
          if (linesToScroll < 0 && active.viewportY <= 0) {
            accumulatedDeltaY = 0;
            return true;
          }
          if (linesToScroll > 0 && active.viewportY >= active.baseY) {
            accumulatedDeltaY = 0;
            return true;
          }
        }
      }

      if (res.usedNativeScrollTop && res.hitBoundary) {
        accumulatedDeltaY = 0;
        return true;
      }

      return false;
    };

    const flushPendingTouchScroll = () => {
      touchScrollRaf = null;
      if (pendingTouchDeltaY === 0) return;
      const deltaToApply = pendingTouchDeltaY;
      pendingTouchDeltaY = 0;
      applyScrollDelta(deltaToApply);
    };

    const scheduleTouchScrollFlush = (deltaY: number) => {
      pendingTouchDeltaY += deltaY;
      if (touchScrollRaf !== null) return;
      if (typeof requestAnimationFrame !== 'undefined') {
        touchScrollRaf = requestAnimationFrame(flushPendingTouchScroll);
      } else {
        flushPendingTouchScroll();
      }
    };

    const startMomentumScroll = (
      initialVelocity: number,
      opts?: { friction?: number; minVelocity?: number; isAltScreen?: boolean }
    ) => {
      if (typeof requestAnimationFrame === 'undefined') return;
      isTouchScrollingActiveRef.current = true;
      let velocity = initialVelocity;
      let lastFrameTime = getNow();
      const friction = opts?.friction ?? 0.96;
      const minVelocity = opts?.minVelocity ?? 0.16;
      const startedInAltScreen = Boolean(opts?.isAltScreen);

      const stepFrame = () => {
        if (!isMountedRef.current || isSelectModeRef.current) {
          momentumRaf = null;
          syncAtBottomAfterTouchScroll();
          return;
        }
        const currentlyAlt = term.buffer?.active?.type === 'alternate';
        if (
          startedInAltScreen !== currentlyAlt ||
          (startedInAltScreen && !(term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none'))
        ) {
          momentumRaf = null;
          syncAtBottomAfterTouchScroll();
          return;
        }
        const now = getNow();
        const dt = Math.max(8, Math.min(48, now - lastFrameTime));
        lastFrameTime = now;

        velocity = stepMomentumVelocity(velocity, dt, friction, minVelocity);
        if (velocity === 0) {
          momentumRaf = null;
          syncAtBottomAfterTouchScroll();
          return;
        }

        const hitBoundary = applyScrollDelta(velocity * dt);
        if (hitBoundary) {
          accumulatedDeltaY = 0;
          momentumRaf = null;
          syncAtBottomAfterTouchScroll();
          return;
        }

        momentumRaf = requestAnimationFrame(stepFrame);
      };

      momentumRaf = requestAnimationFrame(stepFrame);
    };

    // Desktop Copy on Select: automatically copy selected text on mouseup
    const handleMouseUp = () => {
      const mobile = window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent);
      if (mobile) return;

      setTimeout(() => {
        if (!xtermRef.current) return;
        const term = xtermRef.current;
        if (term.hasSelection()) {
          const selectedText = term.getSelection();
          if (selectedText && selectedText.trim().length > 0) {
            if (navigator.clipboard && navigator.clipboard.writeText) {
              navigator.clipboard.writeText(selectedText).then(() => {
                showToast(t('webTerminal.copiedToClipboard'));
              }).catch(() => {
                // Fallback
                try {
                  const textarea = document.createElement('textarea');
                  textarea.value = selectedText;
                  textarea.style.position = 'fixed';
                  textarea.style.opacity = '0';
                  document.body.appendChild(textarea);
                  textarea.focus();
                  textarea.select();
                  document.execCommand('copy');
                  document.body.removeChild(textarea);
                  xtermRef.current?.focus();
                  showToast(t('webTerminal.copiedToClipboard'));
                } catch {}
              });
            }
          }
        }
      }, 30);
    };

    const containerEl = terminalContainerRef.current;
    if (containerEl) {
      containerEl.addEventListener('mouseup', handleMouseUp);
    }

    // Helper: convert screen touch coordinates to terminal cell coordinates (0-based)
    const getCellCoordsFromTouch = (clientX: number, clientY: number) => {
      const screenEl = (container?.querySelector('.xterm-screen') as HTMLElement) || container;
      if (!screenEl) return null;
      const rect = screenEl.getBoundingClientRect();
      const relativeX = clientX - rect.left;
      const relativeY = clientY - rect.top;

      // Extract rendered cell dimensions from xterm internal or fallback to font metrics
      const renderService = (term as any)._core?._renderService;
      const cellWidth = renderService?.dimensions?.css?.cell?.width || (rect.width / term.cols);
      const cellHeight = renderService?.dimensions?.css?.cell?.height || (rect.height / term.rows);

      const col = Math.max(0, Math.min(term.cols - 1, Math.floor(relativeX / cellWidth)));
      const viewportRow = Math.max(0, Math.min(term.rows - 1, Math.floor(relativeY / cellHeight)));
      const bufferRow = term.buffer.active.viewportY + viewportRow;

      return { col, viewportRow, bufferRow };
    };

    // Helper: apply terminal selection range supporting multi-line and reverse drag with strict document order
    const applySelection = (
      start: { col: number; bufferRow: number },
      current: { col: number; bufferRow: number }
    ) => {
      const selectionService = (term as any)._core?._selectionService;
      const startOrder = start.bufferRow * term.cols + start.col;
      const currentOrder = current.bufferRow * term.cols + current.col;
      const isReversed = startOrder > currentOrder;

      const from = isReversed ? current : start;
      const to = isReversed ? start : current;

      if (selectionService && selectionService._model) {
        selectionService._model.selectionStart = [from.col, from.bufferRow];
        selectionService._model.selectionEnd = [to.col + 1, to.bufferRow];
        selectionService._model.selectionStartLength = 0;
        selectionService.refresh();
        selectionService._fireEventIfSelectionChanged();
        return;
      }

      // Public API fallback using viewport-relative coordinates
      const viewportY = term.buffer.active.viewportY;
      const fromViewportRow = Math.max(0, Math.min(term.rows - 1, from.bufferRow - viewportY));
      const toViewportRow = Math.max(0, Math.min(term.rows - 1, to.bufferRow - viewportY));
      const length = Math.max(1, (to.bufferRow - from.bufferRow) * term.cols + (to.col - from.col) + 1);
      term.select(from.col, fromViewportRow, length);
    };

    const handleTouchStart = (e: TouchEvent) => {
      stopMomentumScroll();
      isTouchScrollingActiveRef.current = true;
      if (e.touches.length >= 1) {
        e.stopPropagation();
      }
      if (e.touches.length === 1) {
        touchStartY = e.touches[0].clientY;
        touchStartX = e.touches[0].clientX;
        lastTouchY = touchStartY;
        touchStartTime = getNow();
        lastTouchMoveTime = touchStartTime;
        touchVelocityY = 0;
        isDragging = false;
        accumulatedDeltaY = 0;
        pendingTouchDeltaY = 0;

        if (isSelectModeRef.current) {
          if (e.cancelable) {
            e.preventDefault();
          }
          // In Selection Mode: record initial selection touch origin and highlight initial cell
          const cell = getCellCoordsFromTouch(touchStartX, touchStartY);
          if (cell) {
            selectionStartPos = cell;
            applySelection(cell, cell);
          }
        }
      }
    };

    const handleTouchMove = (e: TouchEvent) => {
      if (e.touches.length < 1 || (!isDragging && e.touches.length > 1)) return;

      const currentY = e.touches[0].clientY;
      const currentX = e.touches[0].clientX;

      // IF IN SELECTION MODE: update selection range dynamically as finger drags immediately
      if (isSelectModeRef.current) {
        if (e.cancelable) {
          e.preventDefault();
        }
        e.stopPropagation();

        if (!selectionStartPos) {
          selectionStartPos = getCellCoordsFromTouch(touchStartX, touchStartY);
        }
        const currentCell = getCellCoordsFromTouch(currentX, currentY);
        if (selectionStartPos && currentCell) {
          applySelection(selectionStartPos, currentCell);
        }
        return;
      }

      const deltaY = touchStartY - currentY;
      const deltaX = touchStartX - currentX;

      // Prevent browser native pan-y gesture from hijacking touch stream during initial movement
      if (e.cancelable) {
        e.preventDefault();
      }
      e.stopPropagation();

      // When virtual keyboard is showing on mobile, swipe down to dismiss
      if (isKeyboardShowingRef.current && deltaY < -25) {
        handleHideKeyboard();
      }

      if (!isDragging && (Math.abs(deltaY) > 10 || Math.abs(deltaX) > 10)) {
        isDragging = true;
        isTouchScrollingActiveRef.current = true;
      }

      if (!isDragging) return;

      const frameDeltaY = lastTouchY - currentY;
      const now = getNow();
      const dt = Math.max(4, now - lastTouchMoveTime);
      lastTouchY = currentY;
      lastTouchMoveTime = now;

      // STANDARD MODE: terminal scrolling with velocity tracking and RAF coalescing
      touchVelocityY = computeTouchVelocity(touchVelocityY, frameDeltaY, dt);
      if (term.buffer?.active?.type === 'alternate') {
        applyScrollDelta(frameDeltaY);
      } else {
        scheduleTouchScrollFlush(frameDeltaY);
      }
      // Fallback path via applyScrollDelta / term.scrollLines(linesToScroll) when .xterm-viewport is not scrollable
    };

    const handleTouchEnd = (e: TouchEvent) => {
      const now = getNow();
      const elapsed = now - touchStartTime;

      if (isSelectModeRef.current) {
        if (e.cancelable) {
          e.preventDefault();
        }
        e.stopPropagation();
        selectionStartPos = null;
        isTouchScrollingActiveRef.current = false;
        return;
      }

      if (isDragging) {
        if (touchScrollRaf !== null) {
          if (typeof cancelAnimationFrame !== 'undefined') {
            cancelAnimationFrame(touchScrollRaf);
          }
          flushPendingTouchScroll();
        }
        if (e.cancelable) {
          e.preventDefault();
        }
        const timeSinceLastMove = now - lastTouchMoveTime;
        const isAltBuffer = term.buffer?.active?.type === 'alternate';
        const isAltMouseTracking =
          isAltBuffer &&
          isRemoteAltScreenRef.current &&
          Boolean(term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none');

        if (timeSinceLastMove < 80 && Math.abs(touchVelocityY) >= 0.12 && (!isAltBuffer || isAltMouseTracking)) {
          startMomentumScroll(
            touchVelocityY,
            isAltBuffer ? { friction: 0.91, minVelocity: 0.24, isAltScreen: true } : undefined
          );
        } else {
          touchVelocityY = 0;
          syncAtBottomAfterTouchScroll();
        }
        isDragging = false;
        return;
      }

      if (!isDragging && elapsed >= 350) {
        if (e.cancelable) {
          e.preventDefault();
        }
        syncAtBottomAfterTouchScroll();
        return;
      }

      if (!isDragging && elapsed < 350) {
        const cell = getCellCoordsFromTouch(touchStartX, touchStartY);
        const cursorBufferRow = (term.buffer.active.baseY || 0) + (term.buffer.active.cursorY || 0);
        const isAltMouseTracking =
          term.buffer?.active?.type === 'alternate' &&
          isRemoteAltScreenRef.current &&
          Boolean(term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none');

        if (isAltMouseTracking && cell && wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
          const sgrTap = encodeSgrMouseTap(cell.col, cell.viewportRow);
          if (sgrTap) {
            sendTerminalInputFrame(wsRef.current, sgrTap);
          }
        }

        if (cell && isTouchOnCursorLine({
          touchBufferRow: cell.bufferRow,
          cursorBufferRow,
          tolerance: isAltMouseTracking ? 0 : 1,
        })) {
          // Single tap on cursor input line -> Focus terminal & wake on-screen virtual keyboard synchronously.
          // Prevent synthetic mousedown/click 30ms later on canvas from blurring textarea.
          if (e.cancelable) {
            e.preventDefault();
          }
          term.focus();
          const textarea = container?.querySelector('textarea');
          if (textarea) {
            textarea.focus({ preventScroll: true });
          }
          isTouchScrollingActiveRef.current = false;
        } else {
          // Tapped outside cursor input line on mobile: suppress synthetic click/mousedown focus
          if (e.cancelable) {
            e.preventDefault();
          }
          syncAtBottomAfterTouchScroll();
        }
      }
    };

    const handleTouchCancel = () => {
      isDragging = false;
      selectionStartPos = null;
      stopMomentumScroll();
      syncAtBottomAfterTouchScroll();
    };

    if (container) {
      container.addEventListener('touchstart', handleTouchStart, { passive: false, capture: true });
      container.addEventListener('touchmove', handleTouchMove, { passive: false, capture: true });
      container.addEventListener('touchend', handleTouchEnd, { passive: false, capture: true });
      container.addEventListener('touchcancel', handleTouchCancel, { passive: false, capture: true });
    }

    const bufferChangeDisposable = term.buffer.onBufferChange((buf) => {
      if (buf.type === 'alternate') {
        isRemoteAltScreenRef.current = true;
      } else {
        isRemoteAltScreenRef.current = false;
        altScrollState = { accumulatedPx: 0, lastEventTimeMs: 0, lastDispatchTimeMs: 0 };
        stopMomentumScroll();
        if (term.modes?.mouseTrackingMode && term.modes.mouseTrackingMode !== 'none') {
          (term as any)._core?.coreMouseService?.reset?.();
        }
      }
    });

    term.onData((data) => {
      // 1. Suppress all synthetic reports during session replay or connect/reset window
      if (isReplayingRef.current && isSyntheticTerminalReport(data)) {
        console.debug('[WebTerminal] Suppressed synthetic replay report:', JSON.stringify(data));
        return;
      }

      // 2. Suppress unsolicited machine-generated color/device reports when at normal shell prompt
      if (term.buffer.active.type !== 'alternate' && isUnsolicitedShellDeviceReport(data)) {
        console.debug('[WebTerminal] Suppressed unsolicited shell device report:', JSON.stringify(data));
        return;
      }

      sendTerminalInputFrame(wsRef.current, data);
      if (data === '\r' || data === '\n' || isAtBottomRef.current) {
        isAtBottomRef.current = true;
        setIsAtBottom(true);
        scrollToBottomSafe(term);
      }
    });

    term.onKey(() => {});

    let cancelRaf = false;
    const fallbackTimers: NodeJS.Timeout[] = [];

    const triggerMountProbe = () => {
      if (typeof window === 'undefined') return;
      window.requestAnimationFrame(() => {
        if (cancelRaf) return;
        const scheduleFollowups = (needsInitialForce: boolean) => {
          const fitStep = () => safeFit(needsInitialForce && lastSentColsRef.current === 0);
          fallbackTimers.push(setTimeout(fitStep, 60));
          fallbackTimers.push(setTimeout(fitStep, 150));
          fallbackTimers.push(setTimeout(fitStep, 300));
          fallbackTimers.push(setTimeout(fitStep, 350));
          fallbackTimers.push(setTimeout(() => safeFit(false), 800));
        };
        if (!safeFit(true)) {
          window.requestAnimationFrame(() => {
            if (cancelRaf) return;
            scheduleFollowups(true);
          });
        } else {
          scheduleFollowups(false);
        }
      });
    };

    triggerMountProbe();

    if (typeof document !== 'undefined' && document.fonts?.ready) {
      document.fonts.ready.then(() => {
        if (isMountedRef.current) {
          try {
            canvasAddonRef.current?.clearTextureAtlas();
          } catch {}
          safeFit(false);
        }
      }).catch(() => {});
    }

    initWebSocket();

    const handleVisibilityOrOnline = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        isDragging = false;
        stopMomentumScroll();
        syncAtBottomAfterTouchScroll();
        return;
      }
      if (!activeHostIdRef.current) {
        return;
      }
      if (!wsRef.current || wsRef.current.readyState > WebSocket.OPEN) {
        reconnectAttemptRef.current = 0;
        initWebSocket();
      } else if (wsRef.current.readyState === WebSocket.OPEN) {
        try {
          sendControlFrame(wsRef.current, { type: 'ping' });
        } catch {}
        if (isActiveRef.current) {
          safeFit(false);
          setTimeout(() => safeFit(false), 120);
        }
      }
    };

    const handleWindowFocus = () => {
      if (isActiveRef.current && wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
        safeFit(false);
      }
    };

    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', handleVisibilityOrOnline);
    }
    if (typeof window !== 'undefined') {
      window.addEventListener('online', handleVisibilityOrOnline);
      window.addEventListener('focus', handleWindowFocus);
    }

    // Resize observer & Visual Viewport updater
    function updateViewport() {
      // Keep window scroll at top to avoid browser auto-scroll misalignment on mobile
      const mobile = window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent);
      setIsMobile((prev) => (prev !== mobile ? mobile : prev));
      if (typeof window !== 'undefined' && window.scrollY !== 0) {
        window.scrollTo(0, 0);
      }

      let isKeyboardShowing = false;
      let translateY = 0;

      const textarea = terminalContainerRef.current?.querySelector('textarea');
      const isInputFocused = document.activeElement === textarea;

      const screenHeight = typeof window !== 'undefined' && window.screen ? window.screen.height : 0;

      if (window.visualViewport) {
        const vv = window.visualViewport;
        const currentHeight = Math.max(window.innerHeight, vv?.height || window.innerHeight);

        // Only record baseHeightRef when height is near full physical viewport height.
        // Avoids pollution on Android Chrome when keyboard opens or focus leaves textarea.
        const isNearFullHeight = (
          (screenHeight > 0 ? currentHeight >= screenHeight * 0.72 : true) &&
          (baseHeightRef.current <= 0 || currentHeight >= baseHeightRef.current - 100)
        );

        if (!isInputFocused && isNearFullHeight) {
          baseHeightRef.current = Math.max(baseHeightRef.current, currentHeight);
          baseWidthRef.current = window.innerWidth;
        }

        const offsetResult = calculateKeyboardTranslateY({
          baseHeight: baseHeightRef.current,
          viewportHeight: vv.height,
          offsetTop: 0,
          isInputFocused: isInputFocused || isKeyboardShowingRef.current,
        });
        isKeyboardShowing = offsetResult.isKeyboardShowing;
        translateY = offsetResult.translateY;

        if (isKeyboardShowing) {
          setIsKeyboardOpen(true);
        } else {
          setIsKeyboardOpen(false);
        }
      } else {
        const currentHeight = window.innerHeight;
        const isNearFullHeight = (
          (screenHeight > 0 ? currentHeight >= screenHeight * 0.72 : true) &&
          (baseHeightRef.current <= 0 || currentHeight >= baseHeightRef.current - 100)
        );
        if (!isInputFocused && isNearFullHeight) {
          baseHeightRef.current = Math.max(baseHeightRef.current, currentHeight);
          baseWidthRef.current = window.innerWidth;
        }
      }

      const wasKeyboardShowing = isKeyboardShowingRef.current;
      isKeyboardShowingRef.current = isKeyboardShowing;

      const isWidthStable = Math.abs(window.innerWidth - baseWidthRef.current) <= 20;

      if (wasKeyboardShowing && !isKeyboardShowing) {
        cursorShiftYRef.current = 0;
        setCursorShiftY(0);

        // Multi-phase scroll reset for iOS Safari (immediate + 100ms + 320ms)
        if (typeof window !== 'undefined') {
          if (window.scrollY !== 0) {
            window.scrollTo(0, 0);
          }
          setTimeout(() => {
            if (typeof window !== 'undefined' && window.scrollY !== 0) {
              window.scrollTo(0, 0);
            }
          }, 100);
          setTimeout(() => {
            if (typeof window !== 'undefined' && window.scrollY !== 0) {
              window.scrollTo(0, 0);
            }
          }, 320);
        }

        // Always scroll to bottom when keyboard closes
        if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
          scrollToBottomSafe(xtermRef.current);
          setTimeout(() => {
            if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
              scrollToBottomSafe(xtermRef.current);
            }
          }, 100);
          setTimeout(() => {
            if (xtermRef.current && !isTouchScrollingActiveRef.current && isAtBottomRef.current) {
              scrollToBottomSafe(xtermRef.current);
            }
          }, 320);
        }

        // When keyboard closes on mobile standalone with stable width, rows was never shrunk,
        // so skip safeFit(true) to avoid triggering SIGWINCH and history buffer reflow.
        if (!mobile || !standalone || !isWidthStable) {
          setTimeout(() => {
            if (isMountedRef.current) {
              safeFit(true);
            }
          }, 260);
        }
      }

      if (mobile && standalone) {
        if (isKeyboardShowing) {
          const headerHeight = !hideHeader ? (headerRef.current?.offsetHeight || 44) : 0;
          const accessoryBarHeight = (!hideAccessoryBar && activeHostId)
            ? (accessoryBarRef.current?.offsetHeight || 44)
            : 0;
          const availableHeight = Math.max(120, (window.visualViewport?.height || baseHeightRef.current) - headerHeight - accessoryBarHeight);
          setViewportStyle({
            height: `${availableHeight}px`,
            maxHeight: `${availableHeight}px`,
            flex: 'none',
            transition: 'none',
            overflow: 'hidden',
          });
        } else {
          setViewportStyle({});
        }
      } else {
        setViewportStyle({});
      }

      const blockResize = shouldBlockPtyResize({
        baseWidth: baseWidthRef.current,
        currentWidth: window.innerWidth,
        isKeyboardShowing,
        isMobile: mobile,
        standalone,
        isInputFocused: isInputFocused || isKeyboardShowingRef.current,
      });

      if (blockResize) {
        if (!wasKeyboardShowing && xtermRef.current) {
          // Always keep viewport anchored to bottom cursor when keyboard opens
          scrollToBottomSafe(xtermRef.current);
        }
        updateCursorShiftRef.current?.();
      } else {
        // On mobile, never resize terminal rows on viewport changes unless width changes (screen rotation)
        const isWidthChanged = Math.abs(window.innerWidth - baseWidthRef.current) > 20;
        if ((!mobile || isWidthChanged) && !wasKeyboardShowing && fitAddonRef.current && xtermRef.current) {
          safeFit(false);
        }
      }
    }

    const handleViewportChange = () => {
      if (viewportDebounceTimerRef.current) {
        clearTimeout(viewportDebounceTimerRef.current);
      }
      viewportDebounceTimerRef.current = setTimeout(() => {
        updateViewport();
      }, 16);
    };

    let orientationTimer: NodeJS.Timeout | null = null;
    const handleOrientationChange = () => {
      handleHideKeyboard();
      baseWidthRef.current = window.innerWidth;
      baseHeightRef.current = window.innerHeight;
      if (orientationTimer) {
        clearTimeout(orientationTimer);
      }
      orientationTimer = setTimeout(() => {
        if (isMountedRef.current && fitAddonRef.current && xtermRef.current) {
          const term = xtermRef.current;
          const wasAtBottom = isUserAtBottom(term);
          fitAddonRef.current.fit();
          sendResize(term.cols, term.rows);
          if (shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: term.buffer.active.type })) {
            scrollToBottomSafe(term);
          }
        }
      }, 100);
    };

    window.addEventListener('resize', handleViewportChange);
    window.addEventListener('orientationchange', handleOrientationChange);

    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', handleViewportChange);
      window.visualViewport.addEventListener('scroll', handleViewportChange);
    }

    updateViewport();

    return () => {
      cancelRaf = true;
      fallbackTimers.forEach((t) => clearTimeout(t));
      isMountedRef.current = false;
      clearReconnectTimers();
      if (orientationTimer) {
        clearTimeout(orientationTimer);
      }
      if (viewportDebounceTimerRef.current) {
        clearTimeout(viewportDebounceTimerRef.current);
      }
      if (replayTimerRef.current) {
        clearTimeout(replayTimerRef.current);
      }
      if (resizeRaf !== null) {
        cancelAnimationFrame(resizeRaf);
        resizeRaf = null;
      }
      resizeObserver.disconnect();
      if (helperTextarea) {
        if (handleFocus) helperTextarea.removeEventListener('focus', handleFocus);
        if (handleBlur) helperTextarea.removeEventListener('blur', handleBlur);
      }
      imeController?.dispose();
      stopMomentumScroll();
      isTouchScrollingActiveRef.current = false;
      if (container) {
        container.removeEventListener('touchstart', handleTouchStart, { capture: true } as any);
        container.removeEventListener('touchmove', handleTouchMove, { capture: true } as any);
        container.removeEventListener('touchend', handleTouchEnd, { capture: true } as any);
        container.removeEventListener('touchcancel', handleTouchCancel, { capture: true } as any);
        container.removeEventListener('mouseup', handleMouseUp);
      }
      if (cursorShiftRaf !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(cursorShiftRaf);
        }
        cursorShiftRaf = null;
      }
      if (selectionRaf !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(selectionRaf);
        }
        selectionRaf = null;
      }
      if (magnifierRafRef.current !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(magnifierRafRef.current);
        }
        magnifierRafRef.current = null;
      }
      if (scrollDebounceTimer) {
        clearTimeout(scrollDebounceTimer);
        scrollDebounceTimer = null;
      }
      bufferChangeDisposable.dispose();
      csiDisposable.dispose();
      decrqmDisposable.dispose();
      syncSetDisposable.dispose();
      syncResetDisposable.dispose();
      canvasAddonHandle.dispose();
      canvasAddonRef.current = null;
      selectionDisposable.dispose();
      cursorMoveDisposable.dispose();
      lineFeedDisposable.dispose();
      renderDisposable.dispose();
      scrollDisposable.dispose();
      window.removeEventListener('resize', handleViewportChange);
      window.removeEventListener('orientationchange', handleOrientationChange);
      if (window.visualViewport) {
        window.visualViewport.removeEventListener('resize', handleViewportChange);
        window.visualViewport.removeEventListener('scroll', handleViewportChange);
      }
      clearPingInterval();
      if (wsRef.current) {
        const oldWs = wsRef.current;
        oldWs.onopen = null;
        oldWs.onmessage = null;
        oldWs.onerror = null;
        oldWs.onclose = null;
        try {
          oldWs.close();
        } catch {}
        wsRef.current = null;
      }
      if (writeSchedulerRef.current) {
        writeSchedulerRef.current.destroy();
        writeSchedulerRef.current = null;
      }
      backgroundQueueRef.current.clear();
      connectSeqRef.current += 1;
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', handleVisibilityOrOnline);
      }
      if (typeof window !== 'undefined') {
        window.removeEventListener('online', handleVisibilityOrOnline);
        window.removeEventListener('focus', handleWindowFocus);
      }
      term.dispose();
    };
  }, [sendResize, clearReconnectTimers, adminKey]);

  // Background buffer flush when transitioning to active tab
  useEffect(() => {
    if (isActive) {
      if (backgroundQueueRef.current && backgroundQueueRef.current.size() > 0) {
        const bufferedData = backgroundQueueRef.current.drain();
        if (bufferedData) {
          if (writeSchedulerRef.current) {
            writeSchedulerRef.current.push(bufferedData);
            safeFit(false);
            if (xtermRef.current) {
              xtermRef.current.refresh(0, Math.max(0, xtermRef.current.rows - 1));
              scrollToBottomSafe(xtermRef.current);
            }
          } else if (xtermRef.current) {
            xtermRef.current.write(bufferedData, () => {
              safeFit(false);
              if (xtermRef.current) {
                xtermRef.current.refresh(0, Math.max(0, xtermRef.current.rows - 1));
                scrollToBottomSafe(xtermRef.current);
              }
            });
          }
        }
      } else {
        safeFit(false);
        if (xtermRef.current) {
          xtermRef.current.refresh(0, Math.max(0, xtermRef.current.rows - 1));
          scrollToBottomSafe(xtermRef.current);
        }
      }
      const t1 = setTimeout(() => safeFit(false), 120);
      return () => clearTimeout(t1);
    }
  }, [isActive, safeFit]);

  // Re-fit and send resize when standalone mode toggles without disconnecting WS
  useEffect(() => {
    if (isInitialStandaloneMountRef.current) {
      isInitialStandaloneMountRef.current = false;
      return;
    }

    setIsRefitting(true);
    isRefittingRef.current = true;
    if (refitTimerRef.current) clearTimeout(refitTimerRef.current);
    if (resizeDebounceTimerRef.current) clearTimeout(resizeDebounceTimerRef.current);

    resizeDebounceTimerRef.current = setTimeout(() => {
      if (fitAddonRef.current && xtermRef.current) {
        const term = xtermRef.current;
        fitAddonRef.current.fit();
        sendResize(term.cols, term.rows);
        term.refresh(0, Math.max(0, term.rows - 1));
      }
    }, 80);

    refitTimerRef.current = setTimeout(() => {
      isRefittingRef.current = false;
      setIsRefitting(false);
      if (xtermRef.current) {
        scrollToBottomSafe(xtermRef.current);
        xtermRef.current.refresh(0, Math.max(0, xtermRef.current.rows - 1));
      }
    }, 120);

    return () => {
      if (refitTimerRef.current) clearTimeout(refitTimerRef.current);
      if (resizeDebounceTimerRef.current) clearTimeout(resizeDebounceTimerRef.current);
    };
  }, [standalone, sendResize]);

  // Sync font size change
  useEffect(() => {
    if (xtermRef.current && fitAddonRef.current) {
      const term = xtermRef.current;
      const wasAtBottom = isUserAtBottom(term);
      term.options.fontSize = fontSize;
      const storageKey = isMobile ? 'terminal_font_size_mobile' : 'terminal_font_size';
      localStorage.setItem(storageKey, fontSize.toString());
      fitAddonRef.current.fit();
      sendResize(term.cols, term.rows);
      if (shouldScrollToBottom({ isReplaying: isReplayingRef.current, wasAtBottom, bufferType: term.buffer.active.type })) {
        scrollToBottomSafe(term);
      }
    }
  }, [fontSize, isMobile, sendResize]);

  // Dynamically update terminal palette when resolvedTheme changes
  useEffect(() => {
    if (xtermRef.current) {
      xtermRef.current.options.theme = resolvedTheme === 'dark' ? DARK_TERMINAL_THEME : LIGHT_TERMINAL_THEME;
      if (xtermRef.current.rows > 0) {
        xtermRef.current.refresh(0, xtermRef.current.rows - 1);
      }
    }
  }, [resolvedTheme]);

  // Dynamically toggle xterm cursor blinking based on active pane focus
  useEffect(() => {
    if (xtermRef.current) {
      xtermRef.current.options.cursorBlink = Boolean(isFocusedPane);
    }
  }, [isFocusedPane]);

  // Sync touch-action & user-select styling during selection mode to prevent browser gesture cancellation
  useEffect(() => {
    const container = terminalContainerRef.current;
    if (!container) return;
    const xtermViewport = container.querySelector('.xterm-viewport') as HTMLElement | null;
    const xtermScreen = container.querySelector('.xterm-screen') as HTMLElement | null;
    const xtermEl = container.querySelector('.xterm') as HTMLElement | null;
    const defaultTouchAction = isMobile ? 'none' : '';
    if (isSelectMode) {
      container.style.touchAction = 'none';
      if (xtermViewport) {
        xtermViewport.style.touchAction = 'none';
      }
      if (xtermScreen) {
        xtermScreen.style.touchAction = 'none';
        xtermScreen.style.userSelect = 'none';
        xtermScreen.style.webkitUserSelect = 'none';
      }
      if (xtermEl) {
        xtermEl.style.touchAction = 'none';
        xtermEl.style.userSelect = 'none';
        xtermEl.style.webkitUserSelect = 'none';
      }
    } else {
      container.style.touchAction = defaultTouchAction;
      if (xtermViewport) {
        xtermViewport.style.touchAction = defaultTouchAction;
      }
      if (xtermScreen) {
        xtermScreen.style.touchAction = defaultTouchAction;
        xtermScreen.style.userSelect = '';
        xtermScreen.style.webkitUserSelect = '';
      }
      if (xtermEl) {
        xtermEl.style.touchAction = defaultTouchAction;
        xtermEl.style.userSelect = '';
        xtermEl.style.webkitUserSelect = '';
      }
    }
  }, [isSelectMode, isMobile]);

  const handleScrollToBottom = useCallback(() => {
    if (xtermRef.current) {
      isAtBottomRef.current = true;
      setIsAtBottom(true);
      scrollToBottomSafe(xtermRef.current);
      xtermRef.current.focus();
    }
  }, []);

  const handleSendInput = (data: string, shouldFocus = false) => {
    if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
      const isAppCursorMode = Boolean(xtermRef.current?.modes?.applicationCursorKeysMode);
      sendTerminalInputFrame(wsRef.current, adaptNavigationSequenceToMode(data, isAppCursorMode));
    }
    if (shouldFocus) {
      xtermRef.current?.focus();
    }
    scrollToBottomSafe(xtermRef.current);
  };

  const handleExecuteScript = useCallback((command: string) => {
    handleSendInput(command + '\r', true);
    xtermRef.current?.focus();
  }, []);

  const handleToggleKeyboard = () => {
    const textarea = terminalContainerRef.current?.querySelector('textarea');
    if (isKeyboardOpen) {
      handleHideKeyboard();
    } else {
      if (isMobile && standalone) {
        isKeyboardShowingRef.current = true;
      }
      if (xtermRef.current) {
        xtermRef.current.focus();
        textarea?.focus({ preventScroll: true });
        if (isUserAtBottom(xtermRef.current)) {
          scrollToBottomSafe(xtermRef.current);
        }
      }
      setIsKeyboardOpen(true);
    }
  };

  // Clipboard & Selection Action Handlers
  const handleCopySelection = useCallback(() => {
    const text = xtermRef.current?.getSelection();
    if (text) {
      const doCopy = () => {
        showToast(t('webTerminal.copiedToClipboard'));
        setIsSelectMode(false);
        isSelectModeRef.current = false;
        setMagnifier(prev => ({ ...prev, visible: false }));
        xtermRef.current?.clearSelection();
        setHasSelection(false);
        setSelectedCharCount(0);
      };

      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(doCopy).catch(() => {
          // Fallback if permission blocked or insecure context
          try {
            const textarea = document.createElement('textarea');
            textarea.value = text;
            textarea.style.position = 'fixed';
            textarea.style.opacity = '0';
            document.body.appendChild(textarea);
            textarea.focus();
            textarea.select();
            document.execCommand('copy');
            document.body.removeChild(textarea);
            xtermRef.current?.focus();
          } catch {
            // Ignore
          }
          doCopy();
        });
      } else {
        try {
          const textarea = document.createElement('textarea');
          textarea.value = text;
          textarea.style.position = 'fixed';
          textarea.style.opacity = '0';
          document.body.appendChild(textarea);
          textarea.focus();
          textarea.select();
          document.execCommand('copy');
          document.body.removeChild(textarea);
          xtermRef.current?.focus();
        } catch {
          // Ignore
        }
        doCopy();
      }
    }
  }, [showToast, t]);

  const handlePasteClipboard = useCallback(async () => {
    let clipText = '';

    // 1. Attempt modern asynchronous Clipboard API
    if (typeof navigator !== 'undefined' && navigator.clipboard && navigator.clipboard.readText) {
      try {
        clipText = await navigator.clipboard.readText();
      } catch (err) {
        console.warn('[WebTerminal] Clipboard readText failed, falling back to prompt:', err);
      }
    }

    // 2. Fallback: prompt for user input in insecure HTTP context or when permission denied
    if (!clipText && typeof window !== 'undefined') {
      const manualInput = window.prompt(t('webTerminal.pastePromptTip', '请长按粘贴文字：'));
      if (manualInput) {
        clipText = manualInput;
      }
    }

    // 3. If cancelled or still empty, safely return
    if (!clipText) {
      return;
    }

    // 4. Send directly to terminal via WebSocket pipeline & keep focus
    handleSendInput(clipText, false);
    if (xtermRef.current) {
      xtermRef.current.focus();
    }
  }, [handleSendInput, t]);

  const handleToggleSelectMode = useCallback(() => {
    setIsSelectMode((prev) => {
      const next = !prev;
      isSelectModeRef.current = next;
      if (next && xtermRef.current?.hasSelection()) {
        const len = xtermRef.current.getSelection().length;
        setSelectedCharCount((prevCount) => (prevCount !== len ? len : prevCount));
      }
      if (next) {
        handleHideKeyboard();
        showToast(t('webTerminal.selectModeTip'));
      }
      return next;
    });
  }, [handleHideKeyboard, showToast, t]);

  const handleSelectAll = useCallback(() => {
    if (xtermRef.current) {
      const term = xtermRef.current;
      const viewportY = term.buffer.active.viewportY;
      const endRow = Math.min(term.buffer.active.length - 1, viewportY + term.rows - 1);
      const selectionService = (term as any)._core?._selectionService;
      if (selectionService && selectionService._model) {
        selectionService._model.selectionStart = [0, viewportY];
        selectionService._model.selectionEnd = [term.cols, endRow];
        selectionService._model.selectionStartLength = 0;
        selectionService.refresh();
        selectionService._fireEventIfSelectionChanged();
      } else {
        term.selectAll();
      }
      setHasSelection(true);
    }
  }, []);

  const handleClearSelection = useCallback(() => {
    if (xtermRef.current) {
      xtermRef.current.clearSelection();
      setHasSelection(false);
      setSelectedCharCount(0);
    }
  }, []);

  const handleExitSelectMode = useCallback(() => {
    setIsSelectMode(false);
    isSelectModeRef.current = false;
    setMagnifier(prev => ({ ...prev, visible: false }));
    handleClearSelection();
  }, [handleClearSelection]);

  // Selection Gesture Overlay Handlers
  const overlaySelectionStartRef = useRef<{ col: number; viewportRow: number; bufferRow: number } | null>(null);
  const isOverlayMouseSelectingRef = useRef<boolean>(false);
  const overlayMouseStartRef = useRef<{ col: number; bufferRow: number } | null>(null);

  const getOverlayCellCoords = useCallback((clientX: number, clientY: number) => {
    const container = terminalContainerRef.current;
    const term = xtermRef.current;
    if (!container || !term) return null;

    const screenEl = (container.querySelector('.xterm-screen') as HTMLElement) || container;
    if (!screenEl) return null;
    const rect = screenEl.getBoundingClientRect();
    const relativeX = clientX - rect.left;
    const relativeY = clientY - rect.top;

    const renderService = (term as any)._core?._renderService;
    const cellWidth = renderService?.dimensions?.css?.cell?.width || (rect.width / term.cols);
    const cellHeight = renderService?.dimensions?.css?.cell?.height || (rect.height / term.rows);

    const col = Math.max(0, Math.min(term.cols - 1, Math.floor(relativeX / cellWidth)));
    const viewportRow = Math.max(0, Math.min(term.rows - 1, Math.floor(relativeY / cellHeight)));
    const bufferRow = term.buffer.active.viewportY + viewportRow;

    return { col, viewportRow, bufferRow };
  }, []);

  const updateMagnifierFromTouch = useCallback((clientX: number, clientY: number) => {
    const term = xtermRef.current;
    if (!term) return;

    const screenWidth = typeof window !== 'undefined' ? window.innerWidth : 375;
    const pos = calculateMagnifierPosition(clientX, clientY, screenWidth);
    const cell = getOverlayCellCoords(clientX, clientY);

    let textBefore = '';
    let focusChar = ' ';
    let textAfter = '';

    if (cell) {
      const line = term.buffer.active.getLine(cell.bufferRow);
      if (line) {
        const lineText = line.translateToString(true);
        const slice = extractMagnifierSlice(lineText, cell.col, 6);
        textBefore = slice.textBefore;
        focusChar = slice.focusChar;
        textAfter = slice.textAfter;
      }
    }

    setMagnifier({
      visible: true,
      x: pos.x,
      y: pos.y,
      textBefore,
      focusChar,
      textAfter,
      isFlippedBelow: pos.isFlippedBelow,
    });
  }, [getOverlayCellCoords]);

  const applyOverlaySelection = useCallback((
    start: { col: number; bufferRow: number },
    current: { col: number; bufferRow: number }
  ) => {
    const term = xtermRef.current;
    if (!term) return;

    const selectionService = (term as any)._core?._selectionService;
    const startOrder = start.bufferRow * term.cols + start.col;
    const currentOrder = current.bufferRow * term.cols + current.col;
    const isReversed = startOrder > currentOrder;

    const from = isReversed ? current : start;
    const to = isReversed ? start : current;

    if (selectionService && selectionService._model) {
      selectionService._model.selectionStart = [from.col, from.bufferRow];
      selectionService._model.selectionEnd = [to.col + 1, to.bufferRow];
      selectionService._model.selectionStartLength = 0;
      selectionService.refresh();
      selectionService._fireEventIfSelectionChanged();
      return;
    }

    const viewportY = term.buffer.active.viewportY;
    const fromViewportRow = Math.max(0, Math.min(term.rows - 1, from.bufferRow - viewportY));
    const length = Math.max(1, (to.bufferRow - from.bufferRow) * term.cols + (to.col - from.col) + 1);
    term.select(from.col, fromViewportRow, length);
  }, []);

  const handleOverlayTouchStart = (e: React.TouchEvent<HTMLDivElement>) => {
    if (e.touches.length === 1) {
      const touch = e.touches[0];
      const cell = getOverlayCellCoords(touch.clientX, touch.clientY);
      if (cell) {
        overlaySelectionStartRef.current = cell;
        applyOverlaySelection(cell, cell);
        updateMagnifierFromTouch(touch.clientX, touch.clientY);
      }
    }
  };

  const handleOverlayTouchMove = (e: React.TouchEvent<HTMLDivElement>) => {
    if (e.touches.length === 1 && overlaySelectionStartRef.current) {
      const touch = e.touches[0];
      const clientX = touch.clientX;
      const clientY = touch.clientY;
      if (magnifierRafRef.current !== null) {
        return;
      }
      const applyMove = () => {
        magnifierRafRef.current = null;
        if (!overlaySelectionStartRef.current) return;
        const currentCell = getOverlayCellCoords(clientX, clientY);
        if (currentCell) {
          applyOverlaySelection(overlaySelectionStartRef.current, currentCell);
          updateMagnifierFromTouch(clientX, clientY);
        }
      };
      if (typeof requestAnimationFrame !== 'undefined') {
        magnifierRafRef.current = requestAnimationFrame(applyMove);
      } else {
        applyMove();
      }
    }
  };

  const handleOverlayTouchEnd = () => {
    if (magnifierRafRef.current !== null) {
      if (typeof cancelAnimationFrame !== 'undefined') {
        cancelAnimationFrame(magnifierRafRef.current);
      }
      magnifierRafRef.current = null;
    }
    overlaySelectionStartRef.current = null;
    setMagnifier(prev => ({ ...prev, visible: false }));
  };

  const handleOverlayMouseDown = (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    isOverlayMouseSelectingRef.current = true;
    const cell = getOverlayCellCoords(e.clientX, e.clientY);
    if (cell) {
      overlayMouseStartRef.current = cell;
      applyOverlaySelection(cell, cell);
    }
  };

  const handleOverlayMouseMove = (e: React.MouseEvent<HTMLDivElement>) => {
    if (!isOverlayMouseSelectingRef.current || !overlayMouseStartRef.current) return;
    const currentCell = getOverlayCellCoords(e.clientX, e.clientY);
    if (currentCell) {
      applyOverlaySelection(overlayMouseStartRef.current, currentCell);
    }
  };

  const handleOverlayMouseUp = () => {
    if (isOverlayMouseSelectingRef.current) {
      isOverlayMouseSelectingRef.current = false;
      overlayMouseStartRef.current = null;
      // Desktop Copy on Select: if text is selected, copy immediately and exit select mode
      const text = xtermRef.current?.getSelection();
      if (text && text.trim().length > 0) {
        handleCopySelection();
      }
    }
  };

  const handleManualReconnect = () => {
    reconnectAttemptRef.current = 0;
    initWebSocket();
  };

  const handleHostChange = (newHostId: string) => {
    lastSentColsRef.current = 0;
    lastSentRowsRef.current = 0;
    lastForcedResizeAtRef.current = 0;
    if (newHostId === activeHostIdRef.current && (wsRef.current?.readyState === WebSocket.OPEN || wsRef.current?.readyState === WebSocket.CONNECTING)) {
      return;
    }
    setActiveHostId(newHostId);
    activeHostIdRef.current = newHostId;
    localStorage.setItem('terminal_active_host', newHostId);
    if (onControlledHostChange) {
      onControlledHostChange(newHostId);
    }
    if (xtermRef.current) {
      xtermRef.current.clear();
      xtermRef.current.reset();
    }
    reconnectAttemptRef.current = 0;
    initWebSocket();
  };

  useEffect(() => {
    if (activeHostId) {
      const timers = [
        setTimeout(() => {
          safeFit(true);
        }, 60),
        setTimeout(() => { safeFit(false); }, 200),
        setTimeout(() => { safeFit(true); }, 500),
      ];
      return () => timers.forEach(clearTimeout);
    }
  }, [activeHostId, safeFit]);

  useEffect(() => {
    if (controlledHostId !== undefined && controlledHostId !== activeHostId) {
      lastSentColsRef.current = 0;
      lastSentRowsRef.current = 0;
      lastForcedResizeAtRef.current = 0;
      setActiveHostId(controlledHostId);
      activeHostIdRef.current = controlledHostId;
      if (xtermRef.current) {
        xtermRef.current.clear();
        xtermRef.current.reset();
      }
      reconnectAttemptRef.current = 0;
      initWebSocket();
    }
  }, [controlledHostId, activeHostId, initWebSocket]);

  const executeReset = useCallback(() => {
    isRemoteAltScreenRef.current = false;
    altScreenEscapeTailRef.current = '';
    lastSentColsRef.current = 0;
    lastSentRowsRef.current = 0;
    lastForcedResizeAtRef.current = 0;
    reconnectAttemptRef.current = 0;
    sendControlFrame(wsRef.current, { type: 'reset' });
    backgroundQueueRef.current.clear();
    writeSchedulerRef.current?.clear();
    streamTextDecoderRef.current.decode();
    xtermRef.current?.clear();
    xtermRef.current?.reset();
  }, []);

  const handleResetSession = useCallback(() => {
    setIsResetConfirmOpen(true);
  }, []);

  useEffect(() => {
    onConnectionChange?.({ isConnected, isConnecting });
  }, [isConnected, isConnecting, onConnectionChange]);

  useEffect(() => {
    onSelectModeChange?.(isSelectMode);
  }, [isSelectMode, onSelectModeChange]);

  useImperativeHandle(ref, () => ({
    zoomIn: () => setFontSize((prev) => Math.min(22, prev + 1)),
    zoomOut: () => setFontSize((prev) => Math.max(9, prev - 1)),
    reconnect: handleManualReconnect,
    resetSession: executeReset,
    toggleSelectMode: handleToggleSelectMode,
    pasteClipboard: handlePasteClipboard,
    openScriptDrawer: () => setIsScriptDrawerOpen(true),
    fit: (force: boolean = false) => safeFit(force),
    scrollToBottomSafe: () => {
      handleScrollToBottom();
    },
    isAtBottom: () => {
      return isAtBottomRef.current;
    },
    updateCursorShift: () => {
      updateCursorShift();
    },
    get isSelectMode() {
      return isSelectModeRef.current;
    },
    closePaneSession: () => {
      isProcessExitedRef.current = true;
      clearReconnectTimers();
      if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
        try {
          sendControlFrame(wsRef.current, { type: 'pane_close', paneId });
        } catch {}
        try {
          wsRef.current.close(1000, 'Pane closed');
        } catch {}
      }
      setIsConnected(false);
      setIsConnecting(false);
    },
    focus: () => {
      xtermRef.current?.focus();
    },
    setFontSizeSynced: (size: number) => {
      setFontSize(Math.max(9, Math.min(22, size)));
    },
  }), [handleManualReconnect, executeReset, handleToggleSelectMode, handlePasteClipboard, safeFit, sendResize, updateCursorShift, handleScrollToBottom, clearReconnectTimers, paneId]);

  const handleFullscreenToggle = () => {
    if (standalone) {
      onExitStandalone?.();
    } else {
      onToggleStandalone?.(true);
    }
  };

  // Modular Custom Hooks (useTerminalSelection, useTerminalIme)
  // are re-exported below for standalone consumption.

  return (
    <div
      className={`mx-auto flex flex-col bg-[var(--bg-canvas)] overflow-hidden font-mono text-xs transition-none ${
        hideHeader
          ? 'w-full h-full flex-1 border-none shadow-none rounded-none'
          : standalone
          ? 'fixed inset-0 z-50 rounded-none h-[100dvh] w-screen overflow-hidden overscroll-none border-none shadow-2xl'
          : 'w-full h-full md:max-w-7xl md:h-[calc(100vh-140px)] md:min-h-[500px] rounded-none md:rounded-2xl border border-[var(--border-subtle)] border-x-0 md:border-x border-t-0 md:border-t shadow-2xl'
      }`}
    >
      {/* Top Window Bar */}
      {!hideHeader && (
      <div ref={headerRef} className="bg-[var(--bg-surface-sub)] border-b border-[var(--border-subtle)] px-2 sm:px-4 py-1.5 sm:py-2 flex items-center justify-between gap-1.5 sm:gap-2 select-none shrink-0 sticky top-0 z-30">
        <div className="flex items-center space-x-1.5 sm:space-x-2 min-w-0 flex-1 overflow-hidden">
          {/* Back to Console (Standalone Mode) */}
          {standalone && onExitStandalone && (
            <button
              type="button"
              onClick={onExitStandalone}
              className="mr-1 px-1.5 sm:px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all flex items-center space-x-1 text-xs active:scale-95"
              title={t('webTerminal.backToDashboard')}
            >
              <ArrowLeft className="w-3.5 h-3.5" />
              <span className="hidden sm:inline font-sans text-[11px]">{t('webTerminal.backToDashboard')}</span>
            </button>
          )}

          {onSubTabChange ? (
            <div className="ui-tab-container p-0.5 text-[11px] font-medium shrink-0">
              <button
                type="button"
                onClick={() => onSubTabChange('interactive')}
                className={`flex items-center space-x-1.5 px-2 sm:px-2.5 py-1 rounded-lg transition-all ${
                  (subTab || 'interactive') === 'interactive'
                    ? 'ui-tab-pill-active font-semibold shadow-xs'
                    : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                }`}
              >
                <TerminalSquare className="w-3.5 h-3.5" />
                <span className="hidden sm:inline">{t('terminal.interactiveTab')}</span>
              </button>
              <button
                type="button"
                onClick={() => onSubTabChange('logs')}
                className={`flex items-center space-x-1.5 px-2 sm:px-2.5 py-1 rounded-lg transition-all ${
                  subTab === 'logs'
                    ? 'ui-tab-pill-active font-semibold shadow-xs'
                    : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                }`}
              >
                <FileText className="w-3.5 h-3.5" />
                <span className="hidden sm:inline">{t('terminal.logsTab')}</span>
              </button>
            </div>
          ) : null}

          {/* Host Selector */}
          {(!hideInnerHostSelector || standalone) && (
            <TerminalHostSelector
              adminKey={adminKey}
              activeHostId={activeHostId}
              onSelectHost={handleHostChange}
              connectionStatus={{ isConnected, isConnecting }}
            />
          )}

          {/* Connection Status Badge (desktop only) */}
          <div
            className={`hidden sm:flex items-center space-x-1 sm:space-x-1.5 px-1.5 sm:px-2 py-0.5 rounded-md text-[11px] font-medium border shrink-0 ${
              !activeHostId
                ? 'bg-[var(--bg-control)] text-[var(--text-muted)] border-[var(--border-subtle)]'
                : isConnected
                ? 'bg-[var(--status-success-bg)] text-[var(--status-success-text)] border-[var(--status-success-border)]'
                : isConnecting
                ? 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)]'
                : 'bg-[var(--status-danger-bg)] text-[var(--status-danger-text)] border-[var(--status-danger-border)]'
            }`}
          >
            <span
              className={`w-1.5 h-1.5 rounded-full shrink-0 ${
                !activeHostId
                  ? 'bg-zinc-400 dark:bg-zinc-500'
                  : isConnected
                  ? 'bg-emerald-400 animate-pulse'
                  : isConnecting
                  ? 'bg-amber-400 animate-ping'
                  : 'bg-rose-400'
              }`}
            />
            <span className="hidden sm:inline text-[11px]">
              {!activeHostId
                ? t('webTerminal.emptyState.noOnlineHosts', '无在线节点')
                : isConnected
                ? t('webTerminal.connected')
                : isConnecting
                ? t('webTerminal.connecting')
                : t('webTerminal.disconnected')}
            </span>
          </div>
        </div>

        {/* Action Buttons */}
        <div className="flex items-center space-x-0.5 sm:space-x-1.5 shrink-0">
          {/* Paste Clipboard */}
          <button
            type="button"
            onClick={handlePasteClipboard}
            className="p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all flex items-center justify-center shrink-0"
            title={t('webTerminal.paste', '粘贴')}
          >
            <ClipboardPaste className="w-3.5 h-3.5" />
          </button>

          {/* Select / Copy Mode Toggle (Desktop & Mobile unified) */}
          <button
            type="button"
            onClick={handleToggleSelectMode}
            className={`p-1 sm:p-1.5 rounded-lg border transition-all flex items-center justify-center shrink-0 ${
              isSelectMode
                ? 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)] shadow-sm'
                : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)]'
            }`}
            title={isSelectMode ? t('webTerminal.exitSelectMode', '退出选择') : t('webTerminal.selectMode', '划选模式')}
          >
            <TextSelect className="w-3.5 h-3.5" />
          </button>

          {/* Desktop Divider */}
          <div className="h-3.5 w-px bg-[var(--border-subtle)] mx-0.5 hidden sm:block shrink-0" />

          {/* Script Library Drawer Toggle */}
          <button
            type="button"
            data-testid="open-scripts-btn"
            onClick={() => setIsScriptDrawerOpen(true)}
            className="p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all flex items-center justify-center shrink-0"
            title={t('scripts.title', '常用脚本库')}
          >
            <ScrollText className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
          </button>

          {/* Zoom Out */}
          <button
            type="button"
            onClick={() => setFontSize((prev) => Math.max(9, prev - 1))}
            className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
            title="Zoom Out"
          >
            <ZoomOut className="w-3.5 h-3.5" />
          </button>

          {/* Zoom In */}
          <button
            type="button"
            onClick={() => setFontSize((prev) => Math.min(22, prev + 1))}
            className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
            title="Zoom In"
          >
            <ZoomIn className="w-3.5 h-3.5" />
          </button>

          {/* Reconnect */}
          <button
            type="button"
            onClick={handleManualReconnect}
            className="p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
            title={t('webTerminal.reconnect')}
          >
            <RefreshCw className={`w-3.5 h-3.5 ${isConnecting ? 'animate-spin text-[var(--accent-primary)]' : ''}`} />
          </button>

          {/* Reset Terminal Session */}
          <button
            type="button"
            onClick={handleResetSession}
            className="p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--status-danger-bg)] text-[var(--text-secondary)] hover:text-[var(--status-danger-text)] border border-[var(--border-subtle)] hover:border-[var(--status-danger-border)] transition-all"
            title={t('webTerminal.resetSession')}
          >
            <Trash2 className="w-3.5 h-3.5" />
          </button>

          {/* Fullscreen / Standalone Toggle */}
          <button
            type="button"
            onClick={handleFullscreenToggle}
            className={`p-1 sm:p-1.5 rounded-lg border transition-all ${
              standalone
                ? 'hidden sm:inline-flex bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)]'
            }`}
            title={standalone ? t('webTerminal.exitFullscreen') : t('webTerminal.fullscreen')}
          >
            {standalone ? <Minimize2 className="w-3.5 h-3.5 text-[var(--accent-text)]" /> : <Maximize2 className="w-3.5 h-3.5" />}
          </button>
        </div>
      </div>
      )}

      {/* Terminal Workspace Container */}
      <div
        style={!hideHeader && isMobile && standalone ? viewportStyle : undefined}
        className="flex-1 min-h-0 flex flex-col relative overflow-hidden"
      >
        {/* xterm.js Canvas Container */}
      <div
        onClick={() => {
          onFocusPaneRef.current?.();
          if (!isSelectModeRef.current && !isMobileRef.current) {
            xtermRef.current?.focus();
          }
        }}
        className={`flex-1 py-1.5 sm:py-2 pl-[max(0.5rem,env(safe-area-inset-left,0px))] pr-[max(0.5rem,env(safe-area-inset-right,0px))] bg-[var(--bg-terminal)] overflow-hidden min-h-0 relative ${
          isSelectMode ? 'cursor-crosshair select-none' : 'cursor-text'
        } ${isRefitting ? 'opacity-40 select-none pointer-events-none' : isFocusedPane ? 'opacity-100' : 'opacity-75 hover:opacity-90'} transition-opacity duration-150`}
        style={{
          touchAction: isSelectMode || isMobile ? 'none' : 'pan-y',
          userSelect: isSelectMode ? 'none' : undefined,
          WebkitUserSelect: isSelectMode ? 'none' : undefined,
        }}
      >
        {/* Floating Disconnect & Auto-Reconnect Toast */}
        {!isConnected && !isConnecting && reconnectCountdown > 0 && (
          <div className="ui-elevated-glass absolute top-3 left-1/2 -translate-x-1/2 z-30 flex items-center space-x-2.5 px-3.5 py-1.5 rounded-xl border border-[var(--status-danger-border)] text-[var(--status-danger-text)] text-xs shadow-[var(--shadow-popover)] select-none">
            <div className="relative flex items-center justify-center">
              <span className="w-2 h-2 rounded-full bg-rose-500" />
              <span className="absolute w-2 h-2 rounded-full bg-rose-500 animate-ping opacity-75" />
            </div>
            <span className="font-mono text-[11px] tabular-nums">
              {t('webTerminal.reconnectCountdown', { count: reconnectCountdown.toString() }).replace('{count}', reconnectCountdown.toString())}
            </span>
            <button
              type="button"
              onClick={handleManualReconnect}
              className="px-2 py-0.5 rounded-lg bg-[var(--status-danger-bg)] hover:opacity-90 active:scale-95 text-[var(--status-danger-text)] font-medium text-[11px] transition-all border border-[var(--status-danger-border)] flex items-center space-x-1"
            >
              <RefreshCw className="w-3 h-3" />
              <span>{t('webTerminal.reconnectNow')}</span>
            </button>
          </div>
        )}

        {/* Selection Gesture Overlay: Decouples user gesture tracking from xterm character DOM rendering */}
        {isSelectMode && (
          <div
            className="selection-gesture-overlay absolute inset-0 z-20 cursor-crosshair touch-none select-none bg-transparent"
            onTouchStart={handleOverlayTouchStart}
            onTouchMove={handleOverlayTouchMove}
            onTouchEnd={handleOverlayTouchEnd}
            onTouchCancel={handleOverlayTouchEnd}
            onMouseDown={handleOverlayMouseDown}
            onMouseMove={handleOverlayMouseMove}
            onMouseUp={handleOverlayMouseUp}
          />
        )}

        {/* Mobile Touch Selection Magnifier Bubble */}
        {isSelectMode && magnifier.visible && (
          <div className="pointer-events-none select-none">
            <TerminalMagnifierBubble
              visible={magnifier.visible}
              x={magnifier.x}
              y={magnifier.y}
              textBefore={magnifier.textBefore}
              focusChar={magnifier.focusChar}
              textAfter={magnifier.textAfter}
              isFlippedBelow={magnifier.isFlippedBelow}
            />
          </div>
        )}

        {/* Floating Selection Mode Bar (Compact iOS-style Single-Line Capsule) */}
        {/* Uses TerminalSelectionToolbar with i18n: webTerminal.selectAllVisible, webTerminal.clearSelection, webTerminal.copy, webTerminal.done */}
        {isSelectMode && (
          <div className="whitespace-nowrap max-w-[95vw]">
            <TerminalSelectionToolbar
              isSelectMode={isSelectMode}
              hasSelection={hasSelection}
              selectedCharCount={selectedCharCount}
              onSelectAll={handleSelectAll}
              onClearSelection={handleClearSelection}
              onCopySelection={handleCopySelection}
              onExitSelectMode={handleExitSelectMode}
              t={t}
            />
          </div>
        )}

        {/* Floating Quick Action Toast */}
        {toastMessage && (
          <div className="ui-elevated-glass absolute bottom-4 left-1/2 -translate-x-1/2 z-30 flex items-center space-x-1.5 px-3 py-1.5 rounded-xl border border-[var(--border-default)] text-[var(--text-primary)] text-xs shadow-[var(--shadow-popover)] pointer-events-none select-none">
            <Check className="w-3.5 h-3.5 text-[var(--status-success-text)]" />
            <span className="text-[11px] font-medium">{toastMessage}</span>
          </div>
        )}

        {/* Floating Scroll to Bottom Button */}
        {!isAtBottom && activeHostId && !isSelectMode && xtermRef.current?.buffer.active.type !== 'alternate' && (
          <button
            type="button"
            onClick={handleScrollToBottom}
            aria-label={t('webTerminal.scrollToBottom', '跳到最后')}
            title={t('webTerminal.scrollToBottom', '跳到最后')}
            className={`ui-surface-glass absolute right-4 z-20 w-9 h-9 rounded-full hover:bg-[var(--bg-surface-hover)] border border-[var(--border-subtle)] shadow-[var(--shadow-popover)] flex items-center justify-center text-[var(--text-secondary)] hover:text-[var(--text-primary)] transition-all active:scale-95 cursor-pointer ${
              isMobile && !hideAccessoryBar ? 'bottom-14' : 'bottom-4'
            }`}
          >
            <ArrowDown className="w-4 h-4 text-[var(--accent-text)]" />
          </button>
        )}

        {/* Empty State Guard (Calm, flat placeholder matching File Manager) */}
        {!activeHostId && (
          <div className="absolute inset-0 z-20">
            <TerminalEmptyState
              visible={!activeHostId}
              onRequestAddNode={onRequestAddNode}
              t={t}
            />
          </div>
        )}

        <div
          ref={terminalContainerRef}
          onMouseDown={() => onFocusPaneRef.current?.()}
          onTouchStart={() => onFocusPaneRef.current?.()}
          className={`h-full w-full ${isSelectMode ? 'terminal-select-mode select-none cursor-crosshair' : 'cursor-text'}`}
          style={{
            touchAction: isSelectMode || isMobile ? 'none' : undefined,
            userSelect: isSelectMode ? 'none' : undefined,
            WebkitUserSelect: isSelectMode ? 'none' : undefined,
            transform: cursorShiftY > 0 ? `translateY(-${cursorShiftY}px)` : undefined,
            transition: isMobile ? 'transform 0.2s cubic-bezier(0.16, 1, 0.3, 1)' : 'none',
          }}
        />
      </div>

      {/* Mobile Touch Accessory Bar */}
      {activeHostId && !hideAccessoryBar && (
      <div ref={accessoryBarRef} className="terminal-accessory-bar shrink-0">
        <TerminalAccessoryBar
          onSendInput={(data) => {
            handleSendInput(data, false);
            if (isCtrlActiveRef.current || isAltActiveRef.current || isShiftActiveRef.current) {
              setIsCtrlActive(false);
              setIsAltActive(false);
              setIsShiftActive(false);
              isCtrlActiveRef.current = false;
              isAltActiveRef.current = false;
              isShiftActiveRef.current = false;
            }
          }}
          isCtrlActive={isCtrlActive}
          onToggleCtrl={() => setIsCtrlActive(!isCtrlActive)}
          isAltActive={isAltActive}
          onToggleAlt={() => setIsAltActive(!isAltActive)}
          isShiftActive={isShiftActive}
          onToggleShift={() => setIsShiftActive(!isShiftActive)}
          onToggleKeyboard={handleToggleKeyboard}
          onHideKeyboard={handleHideKeyboard}
          isKeyboardOpen={isKeyboardOpen}
          hasSelection={hasSelection}
          isSelectMode={isSelectMode}
          onCopy={handleCopySelection}
          onPaste={handlePasteClipboard}
          onToggleSelectMode={handleToggleSelectMode}
        />
      </div>
      )}
      {/* Script Management & Dispatch Drawer */}
      <TerminalScriptDrawer
        isOpen={isScriptDrawerOpen}
        onClose={() => setIsScriptDrawerOpen(false)}
        onExecute={handleExecuteScript}
        isConnected={isConnected}
        activeHostTitle={activeHostId}
        adminKey={adminKey}
      />

      <ConfirmDialog
        isOpen={isResetConfirmOpen}
        onClose={() => setIsResetConfirmOpen(false)}
        onConfirm={() => {
          setIsResetConfirmOpen(false);
          executeReset();
        }}
        title={t('webTerminal.resetSession')}
        description={t('webTerminal.resetConfirm')}
        confirmText={t('webTerminal.resetSession')}
      />
      </div>
    </div>
  );
});

export {
  useTerminalSelection,
  useTerminalIme,
  TerminalMagnifierBubble,
  TerminalSelectionToolbar,
  TerminalEmptyState,
};
export { useMobileKeyboard } from './terminal/hooks/useMobileKeyboard';

export default WebTerminalView;

