import React, { useState, useRef, useEffect, useCallback } from 'react';
import WebTerminalView, { WebTerminalHandle } from './WebTerminalView';
import TerminalFileManagerView, { TerminalFileManagerHandle } from './terminal/TerminalFileManagerView';
import TerminalCronView, { TerminalCronHandle } from './terminal/TerminalCronView';
import TerminalTaskView, { TerminalTaskHandle } from './terminal/TerminalTaskView';
import TerminalProxyView, { TerminalProxyHandle } from './terminal/TerminalProxyView';
import { TerminalHostSelector } from './terminal/TerminalHostSelector';
import { ConfirmDialog } from './ui/ConfirmDialog';
import {
  TerminalSquare,
  FolderOpen,
  Clock,
  Activity,
  Globe,
  Maximize2,
  Minimize2,
  ZoomIn,
  ZoomOut,
  RefreshCw,
  Trash2,
  TextSelect,
  ClipboardPaste,
  ArrowLeft,
  Github,
  Sun,
  Moon,
  LogOut,
  ScrollText,
  MoreVertical,
  Columns2,
  X,
} from 'lucide-react';
import { useTranslation } from '../i18n/LanguageContext';
import { useTheme, getEmbeddedShellVisibility } from '../theme/ThemeContext';
import { calculateKeyboardTranslateY } from '../utils/mobileViewportHelper';
import { apiFetch, onUnauthorized, getStoredAdminKey } from '../utils/apiClient';
import {
  isFullscreenActive,
  toggleBrowserFullscreen,
  onFullscreenChange,
} from '../utils/browserFullscreenHelper';
import { formatTimezoneOffset } from '../utils/timeHelpers';

export interface UnifiedTerminalViewProps {
  adminKey?: string;
  isStandalone?: boolean;
  isSsoAuthenticated?: boolean;
  onEnterStandalone?: () => void;
  onExitStandalone?: () => void;
  onLogout?: () => void;
}

export type TerminalSubTab = 'interactive' | 'files' | 'cron' | 'tasks' | 'proxy';


export default function UnifiedTerminalView({
  adminKey: propAdminKey,
  isStandalone = true,
  isSsoAuthenticated = false,
  onEnterStandalone,
  onExitStandalone,
  onLogout,
}: UnifiedTerminalViewProps) {
  const { t, language, setLanguage } = useTranslation();
  const { theme, resolvedTheme, isEmbedded, toggleTheme } = useTheme();
  const shellVisibility = getEmbeddedShellVisibility({
    isEmbedded,
    isSsoAuthenticated: Boolean(isSsoAuthenticated),
    hasLogout: Boolean(onLogout),
  });
  const [adminKey, setAdminKey] = useState<string>(() => {
    return propAdminKey || getStoredAdminKey() || (typeof localStorage !== 'undefined' ? localStorage.getItem('admin_secret_key') || '' : '');
  });

  useEffect(() => {
    if (propAdminKey !== undefined) {
      setAdminKey(propAdminKey);
    }
  }, [propAdminKey]);

  // Auto-logout on 401 unauthorized responses from terminal API
  useEffect(() => {
    if (!onLogout) return;
    return onUnauthorized(onLogout);
  }, [onLogout]);

  const [subTab, setSubTab] = useState<TerminalSubTab>('interactive');
  const [activeHostId, setActiveHostId] = useState<string>(() => {
    return localStorage.getItem('terminal_active_host') || '';
  });
  const [activeHostName, setActiveHostName] = useState<string>('');
  const [hubPort, setHubPort] = useState<number | undefined>(undefined);

  const handleHostsMetaChange = useCallback((meta: { activeHostName?: string; hubPort?: number }) => {
    setActiveHostName(meta.activeHostName || '');
    if (typeof meta.hubPort === 'number' && meta.hubPort > 0) {
      setHubPort(meta.hubPort);
    }
  }, []);

  const terminalRef = useRef<WebTerminalHandle>(null);
  const splitTerminalRef = useRef<WebTerminalHandle>(null);
  const splitContainerRef = useRef<HTMLDivElement>(null);
  const fileManagerRef = useRef<TerminalFileManagerHandle>(null);
  const cronRef = useRef<TerminalCronHandle>(null);
  const taskRef = useRef<TerminalTaskHandle>(null);
  const proxyRef = useRef<TerminalProxyHandle>(null);
  const [serverTimezone, setServerTimezone] = useState<string>('');

  const [splitHostsMap, setSplitHostsMap] = useState<Record<string, boolean>>(() => {
    try {
      const saved = localStorage.getItem('terminal_split_hosts');
      if (saved) {
        const parsed = JSON.parse(saved);
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          return parsed as Record<string, boolean>;
        }
      }
    } catch {
      // Silently ignore corrupt JSON
    }
    return {};
  });
  const isSplitMode = Boolean(activeHostId && splitHostsMap[activeHostId]);
  const [splitRatio, setSplitRatio] = useState<number>(() => {
    const saved = localStorage.getItem('terminal_split_ratio');
    if (!saved) return 50;
    const parsed = parseInt(saved, 10);
    if (Number.isNaN(parsed)) return 50;
    return Math.max(20, Math.min(80, parsed));
  });
  const [activePane, setActivePane] = useState<'main' | 'split'>('main');
  const isDraggingSplitterRef = useRef<boolean>(false);

  useEffect(() => {
    let isMounted = true;
    const fetchServerTimezone = async () => {
      try {
        const headers: Record<string, string> = {};
        const key = adminKey || getStoredAdminKey();
        if (key) headers['x-admin-key'] = key;
        const res = await apiFetch('/api/terminal/version', { headers });
        if (res.ok) {
          const data = await res.json();
          if (isMounted && data.timezone) {
            setServerTimezone(data.timezone);
          }
        }
      } catch {
        // Silently ignore
      }
    };
    fetchServerTimezone();
    return () => {
      isMounted = false;
    };
  }, [adminKey]);


  const [connectionStatus, setConnectionStatus] = useState<{ isConnected: boolean; isConnecting: boolean }>({
    isConnected: false,
    isConnecting: true,
  });
  const [isSelectMode, setIsSelectMode] = useState<boolean>(false);
  const [isAddNodeModalOpen, setIsAddNodeModalOpen] = useState<boolean>(false);
  const [isBrowserFullscreen, setIsBrowserFullscreen] = useState<boolean>(() => isFullscreenActive());
  const [isMoreMenuOpen, setIsMoreMenuOpen] = useState<boolean>(false);
  const [isResetConfirmOpen, setIsResetConfirmOpen] = useState<boolean>(false);
  const moreMenuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!isMoreMenuOpen) return;
    const handleClickOutside = (e: MouseEvent | TouchEvent) => {
      if (moreMenuRef.current && !moreMenuRef.current.contains(e.target as Node)) {
        setIsMoreMenuOpen(false);
      }
    };
    document.addEventListener('mousedown', handleClickOutside as EventListener);
    document.addEventListener('touchstart', handleClickOutside as EventListener);
    return () => {
      document.removeEventListener('mousedown', handleClickOutside as EventListener);
      document.removeEventListener('touchstart', handleClickOutside as EventListener);
    };
  }, [isMoreMenuOpen]);

  useEffect(() => {
    return onFullscreenChange((active) => {
      setIsBrowserFullscreen(active);
      setTimeout(() => {
        terminalRef.current?.fit(true);
      }, 150);
    });
  }, []);

  const headerRef = useRef<HTMLDivElement>(null);
  const mainPaneRef = useRef<HTMLDivElement>(null);
  const splitPaneRef = useRef<HTMLDivElement>(null);
  const splitterRafRef = useRef<number | null>(null);
  const tabFitTimersRef = useRef<Array<ReturnType<typeof setTimeout>>>([]);
  // Mobile Visual Viewport tracking for virtual keyboard positioning in standalone mode
  const [workspaceStyle, setWorkspaceStyle] = useState<React.CSSProperties>({});
  const baseHeightRef = useRef<number>(typeof window !== 'undefined' ? window.innerHeight : 0);
  const isMobile = typeof window !== 'undefined'
    ? window.innerWidth < 768 || /Android|iPhone|iPad|iPod/i.test(navigator.userAgent)
    : false;

  const isKeyboardShowingRef = useRef<boolean>(false);

  useEffect(() => {
    if (typeof window !== 'undefined') {
      const screenHeight = window.screen ? window.screen.height : 0;
      const currentHeight = window.innerHeight;
      const isNearFullHeight = (
        (screenHeight > 0 ? currentHeight >= screenHeight * 0.72 : true) &&
        (baseHeightRef.current <= 0 || currentHeight >= baseHeightRef.current - 100)
      );
      if (isNearFullHeight) {
        baseHeightRef.current = Math.max(baseHeightRef.current, currentHeight);
      }
    }
  }, [isStandalone]);

  useEffect(() => {
    const handleOrientation = () => {
      if (typeof window !== 'undefined') {
        const screenHeight = window.screen ? window.screen.height : 0;
        const currentHeight = window.innerHeight;
        const isNearFullHeight = (
          (screenHeight > 0 ? currentHeight >= screenHeight * 0.72 : true) &&
          (baseHeightRef.current <= 0 || currentHeight >= baseHeightRef.current - 100)
        );
        if (isNearFullHeight) {
          baseHeightRef.current = currentHeight;
        }
      }
    };
    window.addEventListener('orientationchange', handleOrientation);
    return () => window.removeEventListener('orientationchange', handleOrientation);
  }, []);

  useEffect(() => {
    if (!isStandalone || !isMobile || typeof window === 'undefined' || !window.visualViewport) {
      setWorkspaceStyle({});
      return;
    }

    const handleViewportChange = () => {
      const vv = window.visualViewport;
      if (!vv) return;

      const screenHeight = typeof window !== 'undefined' && window.screen ? window.screen.height : 0;
      const currentHeight = Math.max(window.innerHeight, vv.height);
      const isNearFullHeight = (
        (screenHeight > 0 ? currentHeight >= screenHeight * 0.72 : true) &&
        (baseHeightRef.current <= 0 || currentHeight >= baseHeightRef.current - 100)
      );
      if (isNearFullHeight) {
        baseHeightRef.current = Math.max(baseHeightRef.current, currentHeight);
      }

      // Keep window scroll at top to avoid browser auto-scroll misalignment on mobile
      if (typeof window !== 'undefined' && window.scrollY !== 0) {
        window.scrollTo(0, 0);
      }

      const offsetResult = calculateKeyboardTranslateY({
        baseHeight: baseHeightRef.current,
        viewportHeight: vv.height,
        offsetTop: vv.offsetTop || 0,
      });

      const wasKeyboardShowing = isKeyboardShowingRef.current;
      isKeyboardShowingRef.current = offsetResult.isKeyboardShowing;

      const headerHeight = headerRef.current?.offsetHeight || 44;

      if (offsetResult.isKeyboardShowing) {
        const availableHeight = Math.max(120, vv.height - headerHeight);
        setWorkspaceStyle({
          height: `${availableHeight}px`,
          maxHeight: `${availableHeight}px`,
          flex: 'none',
          transition: 'none',
          overflow: 'hidden',
        });
        // Anchor to bottom and align cursor on keyboard open transition
        if (!wasKeyboardShowing) {
          const _wasAtBottom = terminalRef.current?.isAtBottom ? terminalRef.current.isAtBottom() : false;
          terminalRef.current?.scrollToBottomSafe?.();
        }
        terminalRef.current?.updateCursorShift?.();
      } else {
        setWorkspaceStyle({});
        terminalRef.current?.updateCursorShift?.();
        if (wasKeyboardShowing) {
          terminalRef.current?.scrollToBottomSafe?.();
          if (typeof window !== 'undefined') {
            if (window.scrollY !== 0) {
              window.scrollTo(0, 0);
            }
            setTimeout(() => {
              if (typeof window !== 'undefined' && window.scrollY !== 0) {
                window.scrollTo(0, 0);
              }
              terminalRef.current?.scrollToBottomSafe?.();
            }, 100);
            setTimeout(() => {
              if (typeof window !== 'undefined' && window.scrollY !== 0) {
                window.scrollTo(0, 0);
              }
              terminalRef.current?.scrollToBottomSafe?.();
            }, 320);
          }
        }
      }
    };

    window.visualViewport.addEventListener('resize', handleViewportChange);
    window.visualViewport.addEventListener('scroll', handleViewportChange);
    return () => {
      window.visualViewport?.removeEventListener('resize', handleViewportChange);
      window.visualViewport?.removeEventListener('scroll', handleViewportChange);
    };
  }, [isStandalone, isMobile]);

  const handleHostChange = useCallback((newHostId: string) => {
    setActiveHostId(newHostId);
    setActivePane('main');
    localStorage.setItem('terminal_active_host', newHostId);
  }, []);

  const updateHostSplitMode = useCallback((hostId: string, enabled: boolean) => {
    if (!hostId) return;
    setSplitHostsMap((prev) => {
      const next = { ...prev };
      if (enabled) {
        next[hostId] = true;
      } else {
        delete next[hostId];
      }
      try {
        localStorage.setItem('terminal_split_hosts', JSON.stringify(next));
      } catch {
        // Silently ignore storage errors
      }
      return next;
    });
  }, []);

  const getActiveTerminalRef = useCallback((): WebTerminalHandle | null => {
    if (isSplitMode && activePane === 'split') {
      return splitTerminalRef.current;
    }
    return terminalRef.current;
  }, [isSplitMode, activePane]);

  const fitAllPanes = useCallback((force: boolean = false) => {
    terminalRef.current?.fit(force);
    if (isSplitMode) {
      splitTerminalRef.current?.fit(force);
    }
  }, [isSplitMode]);

  const openSplitPane = useCallback(() => {
    if (!activeHostId) return;
    updateHostSplitMode(activeHostId, true);
    setActivePane('split');
    setTimeout(() => {
      terminalRef.current?.fit(true);
      splitTerminalRef.current?.fit(true);
      splitTerminalRef.current?.focus();
    }, 100);
  }, [activeHostId, updateHostSplitMode]);

  const closeSplitPane = useCallback((notifyBackend: boolean = true) => {
    if (notifyBackend) {
      splitTerminalRef.current?.closePaneSession();
    }
    if (activeHostId) {
      updateHostSplitMode(activeHostId, false);
    }
    setActivePane('main');
    setTimeout(() => {
      terminalRef.current?.fit(true);
      terminalRef.current?.focus();
    }, 100);
  }, [activeHostId, updateHostSplitMode]);

  const applySplitPreviewRatio = useCallback((clamped: number) => {
    if (mainPaneRef.current) {
      mainPaneRef.current.style.width = `${clamped}%`;
    }
    if (splitPaneRef.current) {
      splitPaneRef.current.style.width = `${100 - clamped}%`;
    }
    if (splitterRafRef.current === null) {
      splitterRafRef.current = requestAnimationFrame(() => {
        splitterRafRef.current = null;
        terminalRef.current?.fit();
        splitTerminalRef.current?.fit();
      });
    }
  }, []);

  const commitSplitRatio = useCallback((clamped: number | null) => {
    if (splitterRafRef.current !== null) {
      cancelAnimationFrame(splitterRafRef.current);
      splitterRafRef.current = null;
    }
    if (clamped !== null) {
      setSplitRatio(clamped);
      localStorage.setItem('terminal_split_ratio', String(clamped));
    }
    terminalRef.current?.fit(true);
    splitTerminalRef.current?.fit(true);
  }, []);

  const computeSplitRatioFromClientX = (clientX: number): number | null => {
    if (!splitContainerRef.current) return null;
    const rect = splitContainerRef.current.getBoundingClientRect();
    if (rect.width <= 0) return null;
    const rawRatio = ((clientX - rect.left) / rect.width) * 100;
    return Math.max(20, Math.min(80, Math.round(rawRatio)));
  };

  const handleSplitterMouseDown = useCallback((e: React.MouseEvent) => {
    e.preventDefault();
    isDraggingSplitterRef.current = true;
    document.body.style.cursor = 'col-resize';
    document.body.style.userSelect = 'none';
    let latestRatio: number | null = null;

    const onMouseMove = (moveEvent: MouseEvent) => {
      if (!isDraggingSplitterRef.current) return;
      const clamped = computeSplitRatioFromClientX(moveEvent.clientX);
      if (clamped === null) return;
      latestRatio = clamped;
      applySplitPreviewRatio(clamped);
    };

    const onMouseUp = () => {
      isDraggingSplitterRef.current = false;
      document.body.style.cursor = '';
      document.body.style.userSelect = '';
      window.removeEventListener('mousemove', onMouseMove);
      window.removeEventListener('mouseup', onMouseUp);
      commitSplitRatio(latestRatio);
    };

    window.addEventListener('mousemove', onMouseMove);
    window.addEventListener('mouseup', onMouseUp);
  }, [applySplitPreviewRatio, commitSplitRatio]);

  const handleSplitterTouchStart = useCallback((e: React.TouchEvent) => {
    isDraggingSplitterRef.current = true;
    let latestRatio: number | null = null;

    const onTouchMove = (moveEvent: TouchEvent) => {
      if (!isDraggingSplitterRef.current || moveEvent.touches.length === 0) return;
      const clamped = computeSplitRatioFromClientX(moveEvent.touches[0].clientX);
      if (clamped === null) return;
      latestRatio = clamped;
      applySplitPreviewRatio(clamped);
    };

    const onTouchEnd = () => {
      isDraggingSplitterRef.current = false;
      window.removeEventListener('touchmove', onTouchMove);
      window.removeEventListener('touchend', onTouchEnd);
      commitSplitRatio(latestRatio);
    };

    window.addEventListener('touchmove', onTouchMove, { passive: true });
    window.addEventListener('touchend', onTouchEnd);
  }, [applySplitPreviewRatio, commitSplitRatio]);

  const handleSplitterDoubleClick = useCallback(() => {
    setSplitRatio(50);
    localStorage.setItem('terminal_split_ratio', '50');
    setTimeout(() => {
      terminalRef.current?.fit(true);
      splitTerminalRef.current?.fit(true);
    }, 50);
  }, []);

  useEffect(() => {
    if (subTab !== 'interactive') return;

    const handleKeyDown = (e: KeyboardEvent) => {
      if (!e.altKey) return;

      if (e.code === 'KeyD' || e.key.toLowerCase() === 'd') {
        e.preventDefault();
        if (isSplitMode) {
          closeSplitPane(true);
        } else {
          openSplitPane();
        }
        return;
      }

      if (e.code === 'KeyW' || e.key.toLowerCase() === 'w') {
        if (isSplitMode) {
          e.preventDefault();
          closeSplitPane(true);
        }
        return;
      }

      if (e.key === 'ArrowLeft' || e.code === 'ArrowLeft') {
        if (isSplitMode) {
          e.preventDefault();
          setActivePane('main');
          terminalRef.current?.focus();
        }
        return;
      }

      if (e.key === 'ArrowRight' || e.code === 'ArrowRight') {
        if (isSplitMode) {
          e.preventDefault();
          setActivePane('split');
          splitTerminalRef.current?.focus();
        }
        return;
      }
    };

    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [subTab, isSplitMode, openSplitPane, closeSplitPane]);

  const handleSubTabChange = useCallback((newTab: TerminalSubTab) => {
    tabFitTimersRef.current.forEach(clearTimeout);
    tabFitTimersRef.current = [];
    setSubTab(newTab);
    if (newTab === 'interactive') {
      tabFitTimersRef.current.push(
        setTimeout(() => {
          fitAllPanes(false);
        }, 50),
        setTimeout(() => {
          fitAllPanes(false);
        }, 200)
      );
    }
  }, [fitAllPanes]);

  useEffect(() => {
    return () => {
      tabFitTimersRef.current.forEach(clearTimeout);
      if (splitterRafRef.current !== null) {
        cancelAnimationFrame(splitterRafRef.current);
      }
    };
  }, []);

  const handleFullscreenToggle = useCallback(() => {
    toggleBrowserFullscreen(isMobile).catch(() => {});
  }, [isMobile]);

  const handleResetSession = useCallback(() => {
    setIsResetConfirmOpen(true);
  }, []);

  const handleToggleSelectMode = useCallback(() => {
    getActiveTerminalRef()?.toggleSelectMode();
  }, [getActiveTerminalRef]);

  const handlePasteClipboard = useCallback(() => {
    getActiveTerminalRef()?.pasteClipboard();
  }, [getActiveTerminalRef]);

  useEffect(() => {
    if (subTab === 'interactive' && activeHostId) {
      const t1 = setTimeout(() => {
        terminalRef.current?.fit();
        splitTerminalRef.current?.fit();
      }, 60);
      const t2 = setTimeout(() => {
        terminalRef.current?.fit();
        splitTerminalRef.current?.fit();
      }, 200);
      const t3 = setTimeout(() => {
        terminalRef.current?.fit();
        splitTerminalRef.current?.fit();
      }, 500);
      return () => {
        clearTimeout(t1);
        clearTimeout(t2);
        clearTimeout(t3);
      };
    }
  }, [subTab, activeHostId]);

  useEffect(() => {
    const handleWindowResize = () => {
      if (subTab === 'interactive' && !isMobile) {
        fitAllPanes();
      }
    };
    window.addEventListener('resize', handleWindowResize);
    return () => window.removeEventListener('resize', handleWindowResize);
  }, [subTab, isMobile, fitAllPanes]);

  return (
    <div
      className={`mx-auto flex flex-col bg-[var(--bg-canvas)] overflow-hidden font-sans text-xs transition-none ${
        isStandalone
          ? 'fixed inset-0 z-50 rounded-none h-[100dvh] w-screen overflow-hidden overscroll-none border-none shadow-none'
          : isEmbedded
          ? 'w-full h-full flex-1 rounded-none border-none shadow-none'
          : 'w-full h-full flex-1 min-h-[420px] md:max-w-7xl md:h-[calc(100vh-140px)] md:min-h-[500px] rounded-none md:rounded-xl border border-[var(--border-subtle)] border-x-0 md:border-x border-t-0 md:border-t shadow-[var(--shadow-card)]'
      }`}
    >
      {/* Top Window Bar */}
      <div ref={headerRef} className="bg-[var(--bg-surface)] border-b border-[var(--border-subtle)] px-2 sm:px-4 py-1.5 sm:py-2 flex items-center justify-between gap-1.5 sm:gap-2 select-none shrink-0 sticky top-0 z-30">
        <div className="flex items-center space-x-1 sm:space-x-2 min-w-0 flex-1 overflow-hidden">
          {/* Back to Console (Standalone Mode) */}
          {isStandalone && onExitStandalone && (
            <button
              type="button"
              onClick={onExitStandalone}
              className="mr-1 px-1.5 sm:px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all flex items-center space-x-1 text-xs active:scale-95 shrink-0"
              title={t('webTerminal.backToDashboard')}
            >
              <ArrowLeft className="w-3.5 h-3.5" />
              <span className="hidden lg:inline font-sans text-[11px]">{t('webTerminal.backToDashboard')}</span>
            </button>
          )}

          {/* Host Node Selector */}
          <TerminalHostSelector
            adminKey={adminKey}
            activeHostId={activeHostId}
            onSelectHost={handleHostChange}
            onHostsMetaChange={handleHostsMetaChange}
            isAddModalOpen={isAddNodeModalOpen}
            onAddModalOpenChange={setIsAddNodeModalOpen}
            connectionStatus={connectionStatus}
          />

          <div className="h-4 w-px bg-[var(--border-subtle)] hidden sm:block shrink-0" />

          {/* SubTab Underline Navigation */}
          <div className="flex items-center gap-0.5 shrink-0">
            <button
              type="button"
              onClick={() => handleSubTabChange('interactive')}
              title={t('terminal.interactiveTab', '命令行终端')}
              className={`ui-tab-underline px-2 lg:px-2.5 py-1.5 whitespace-nowrap ${
                subTab === 'interactive' ? 'ui-tab-underline-active' : ''
              }`}
            >
              <TerminalSquare className={`w-3.5 h-3.5 shrink-0 ${subTab === 'interactive' ? 'text-[var(--accent-text)]' : ''}`} />
              <span className="hidden md:inline">{t('terminal.interactiveTab', '命令行终端')}</span>
            </button>
            <button
              type="button"
              onClick={() => handleSubTabChange('files')}
              title={t('files.title', '文件管理')}
              className={`ui-tab-underline px-2 lg:px-2.5 py-1.5 whitespace-nowrap ${
                subTab === 'files' ? 'ui-tab-underline-active' : ''
              }`}
            >
              <FolderOpen className={`w-3.5 h-3.5 shrink-0 ${subTab === 'files' ? 'text-[var(--accent-text)]' : ''}`} />
              <span className="hidden md:inline">{t('files.title', '文件管理')}</span>
            </button>
            <button
              type="button"
              onClick={() => handleSubTabChange('cron')}
              title={t('cron.title', '定时任务')}
              className={`ui-tab-underline px-2 lg:px-2.5 py-1.5 whitespace-nowrap ${
                subTab === 'cron' ? 'ui-tab-underline-active' : ''
              }`}
            >
              <Clock className={`w-3.5 h-3.5 shrink-0 ${subTab === 'cron' ? 'text-[var(--accent-text)]' : ''}`} />
              <span className="hidden md:inline">{t('cron.title', '定时任务')}</span>
            </button>
            <button
              type="button"
              onClick={() => handleSubTabChange('tasks')}
              title={t('tasks.tabName', '任务管理')}
              className={`ui-tab-underline px-2 lg:px-2.5 py-1.5 whitespace-nowrap ${
                subTab === 'tasks' ? 'ui-tab-underline-active' : ''
              }`}
            >
              <Activity className={`w-3.5 h-3.5 shrink-0 ${subTab === 'tasks' ? 'text-[var(--accent-text)]' : ''}`} />
              <span className="hidden md:inline">{t('tasks.tabName', '任务管理')}</span>
            </button>
            <button
              type="button"
              data-testid="subtab-proxy"
              onClick={() => handleSubTabChange('proxy')}
              title={t('proxy.tabName', '网络代理')}
              className={`ui-tab-underline px-2 lg:px-2.5 py-1.5 whitespace-nowrap ${
                subTab === 'proxy' ? 'ui-tab-underline-active' : ''
              }`}
            >
              <Globe className={`w-3.5 h-3.5 shrink-0 ${subTab === 'proxy' ? 'text-[var(--accent-text)]' : ''}`} />
              <span className="hidden md:inline">{t('proxy.tabName', '网络代理')}</span>
            </button>
          </div>

          {/* Global Server Timezone Badge (Concise UTC Offset format, e.g. UTC+8) */}
          {serverTimezone && (
            <div
              className="hidden sm:flex items-center space-x-1 px-1.5 sm:px-2 py-0.5 sm:py-1 rounded-lg bg-[var(--bg-control)] border border-[var(--border-subtle)] text-[var(--text-secondary)] font-mono text-[11px] shrink-0 whitespace-nowrap cursor-default"
              title={`${t('common.serverTimezone', '服务器时区')}: ${serverTimezone}`}
            >
              <span className="text-xs">🌐</span>
              <span>{formatTimezoneOffset(serverTimezone)}</span>
            </div>
          )}
        </div>


        {/* Action Buttons */}
        <div className="flex items-center space-x-0.5 sm:space-x-1 lg:space-x-1.5 shrink-0">
          {subTab === 'interactive' && (
            <>
              {/* Paste Clipboard */}
              <button
                type="button"
                data-testid="top-paste-btn"
                onClick={handlePasteClipboard}
                className="p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all flex items-center justify-center shrink-0"
                title={t('webTerminal.paste', '粘贴')}
              >
                <ClipboardPaste className="w-3.5 h-3.5" />
              </button>

              {/* Select / Copy Mode Toggle */}
              <button
                type="button"
                data-testid="top-select-mode-btn"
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

              {/* Split Terminal Toggle Button */}
              <button
                type="button"
                data-testid="split-terminal-btn"
                className={`hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg border transition-all ${
                  isSplitMode
                    ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                    : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border-[var(--border-subtle)]'
                }`}
                onClick={() => {
                  if (isSplitMode) {
                    closeSplitPane(true);
                  } else {
                    openSplitPane();
                  }
                }}
                title={isSplitMode ? t('webTerminal.closeSplitPane', '关闭分屏') : t('webTerminal.splitPane', '左右分屏')}
              >
                <Columns2 className="w-3.5 h-3.5" />
              </button>

              {/* Script Library Drawer Toggle */}
              <button
                type="button"
                data-testid="unified-open-scripts-btn"
                className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all items-center justify-center shrink-0"
                onClick={() => getActiveTerminalRef()?.openScriptDrawer()}
                title={t('scripts.title', '常用脚本库')}
              >
                <ScrollText className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
              </button>

              {/* Zoom Out */}
              <button
                type="button"
                onClick={() => {
                  terminalRef.current?.zoomOut();
                  if (isSplitMode) {
                    splitTerminalRef.current?.zoomOut();
                  }
                }}
                className="hidden lg:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
                title="Zoom Out"
              >
                <ZoomOut className="w-3.5 h-3.5" />
              </button>

              {/* Zoom In */}
              <button
                type="button"
                onClick={() => {
                  terminalRef.current?.zoomIn();
                  if (isSplitMode) {
                    splitTerminalRef.current?.zoomIn();
                  }
                }}
                className="hidden lg:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
                title="Zoom In"
              >
                <ZoomIn className="w-3.5 h-3.5" />
              </button>

              {/* Reconnect */}
              <button
                type="button"
                onClick={() => getActiveTerminalRef()?.reconnect()}
                className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
                title={t('webTerminal.reconnect')}
              >
                <RefreshCw className={`w-3.5 h-3.5 ${connectionStatus.isConnecting ? 'animate-spin text-[var(--accent-primary)]' : ''}`} />
              </button>

              {/* Reset Terminal Session */}
              <button
                type="button"
                onClick={handleResetSession}
                className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--status-danger-bg)] text-[var(--text-secondary)] hover:text-[var(--status-danger-text)] border border-[var(--border-subtle)] hover:border-[var(--status-danger-border)] transition-all"
                title={t('webTerminal.resetSession')}
              >
                <Trash2 className="w-3.5 h-3.5" />
              </button>
            </>
          )}

          {subTab === 'files' && (
            <button
              type="button"
              onClick={() => fileManagerRef.current?.refresh()}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={t('files.refresh', '刷新')}
            >
              <RefreshCw className="w-3.5 h-3.5" />
            </button>
          )}

          {subTab === 'cron' && (
            <button
              type="button"
              onClick={() => cronRef.current?.refresh()}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={t('cron.refresh', '刷新')}
            >
              <RefreshCw className="w-3.5 h-3.5" />
            </button>
          )}

          {subTab === 'tasks' && (
            <button
              type="button"
              onClick={() => taskRef.current?.refresh()}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={t('tasks.refresh', '刷新')}
            >
              <RefreshCw className="w-3.5 h-3.5" />
            </button>
          )}

          {subTab === 'proxy' && (
            <button
              type="button"
              onClick={() => proxyRef.current?.refresh()}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={t('proxy.refresh', '刷新')}
            >
              <RefreshCw className="w-3.5 h-3.5" />
            </button>
          )}


          {/* Fullscreen Toggle (All devices, landscape mode on mobile) */}
          <button
            type="button"
            data-testid="fullscreen-toggle-btn"
            onClick={handleFullscreenToggle}
            className={`hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg border transition-all ${
              isBrowserFullscreen
                ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)]'
            }`}
            title={isBrowserFullscreen ? t('webTerminal.exitFullscreen') : t('webTerminal.fullscreen')}
          >
            {isBrowserFullscreen ? <Minimize2 className="w-3.5 h-3.5 text-[var(--accent-text)]" /> : <Maximize2 className="w-3.5 h-3.5" />}
          </button>

          {/* Mobile More Actions Menu */}
          <div className="relative sm:hidden" ref={moreMenuRef}>
            <button
              type="button"
              data-testid="mobile-more-btn"
              onClick={() => setIsMoreMenuOpen((prev) => !prev)}
              className={`p-1 rounded-lg border transition-all ${
                isMoreMenuOpen
                  ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                  : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)]'
              }`}
              title={t('common.moreActions', '更多操作')}
            >
              <MoreVertical className="w-3.5 h-3.5" />
            </button>

            {isMoreMenuOpen && (
              <div
                data-testid="mobile-more-menu"
                className="ui-modal-shell absolute right-0 top-full mt-1.5 w-48 bg-[var(--bg-elevated)] border border-[var(--border-default)] rounded-xl shadow-[var(--shadow-popover)] py-1 z-50 divide-y divide-[var(--border-subtle)] text-xs text-[var(--text-primary)]"
              >
                {subTab === 'interactive' && (
                  <div className="py-1">
                    <button
                      type="button"
                      data-testid="mobile-split-terminal-btn"
                      onClick={() => {
                        if (isSplitMode) {
                          closeSplitPane(true);
                        } else {
                          openSplitPane();
                        }
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <Columns2 className="w-3.5 h-3.5 text-[var(--accent-text)]" />
                      <span>{isSplitMode ? t('webTerminal.closeSplitPane', '关闭分屏') : t('webTerminal.splitPane', '左右分屏')}</span>
                    </button>

                    <button
                      type="button"
                      onClick={() => {
                        getActiveTerminalRef()?.openScriptDrawer();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <ScrollText className="w-3.5 h-3.5 text-[var(--accent-text)]" />
                      <span>{t('scripts.title', '常用脚本库')}</span>
                    </button>

                    <button
                      type="button"
                      onClick={() => {
                        getActiveTerminalRef()?.reconnect();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <RefreshCw className="w-3.5 h-3.5 text-[var(--accent-text)]" />
                      <span>{t('webTerminal.reconnect', '重新连接')}</span>
                    </button>

                    <button
                      type="button"
                      onClick={() => {
                        handleResetSession();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--status-danger-bg)] text-[var(--status-danger-text)] text-left transition-colors"
                    >
                      <Trash2 className="w-3.5 h-3.5" />
                      <span>{t('webTerminal.resetSession', '重置会话')}</span>
                    </button>
                  </div>
                )}

                {subTab !== 'interactive' && (
                  <div className="py-1">
                    <button
                      type="button"
                      data-testid="mobile-refresh-btn"
                      onClick={() => {
                        if (subTab === 'files') fileManagerRef.current?.refresh();
                        else if (subTab === 'cron') cronRef.current?.refresh();
                        else if (subTab === 'tasks') taskRef.current?.refresh();
                        else if (subTab === 'proxy') proxyRef.current?.refresh();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <RefreshCw className="w-3.5 h-3.5 text-[var(--accent-text)]" />
                      <span>{t('files.refresh', '刷新')}</span>
                    </button>
                  </div>
                )}

                <div className="py-1">
                  <button
                    type="button"
                    data-testid="mobile-fullscreen-btn"
                    onClick={() => {
                      handleFullscreenToggle();
                      setIsMoreMenuOpen(false);
                    }}
                    className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                  >
                    {isBrowserFullscreen ? (
                      <Minimize2 className="w-3.5 h-3.5 text-[var(--accent-text)]" />
                    ) : (
                      <Maximize2 className="w-3.5 h-3.5 text-[var(--text-secondary)]" />
                    )}
                    <span>{isBrowserFullscreen ? t('webTerminal.exitFullscreen') : t('webTerminal.fullscreen')}</span>
                  </button>

                  {shellVisibility.showLanguage && (
                    <button
                      type="button"
                      data-testid="mobile-language-toggle-btn"
                      onClick={() => {
                        setLanguage(language === 'zh' ? 'en' : 'zh');
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <span
                        aria-hidden="true"
                        className="inline-flex items-center justify-center w-3.5 h-3.5 text-[10px] font-semibold leading-none tracking-tight text-[var(--text-secondary)] shrink-0"
                      >
                        {language === 'zh' ? '中' : 'EN'}
                      </span>
                      <span>{language === 'zh' ? 'English' : '简体中文'}</span>
                    </button>
                  )}

                  {shellVisibility.showThemeToggle && (
                    <button
                      type="button"
                      onClick={() => {
                        toggleTheme();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      {resolvedTheme === 'dark' ? <Sun className="w-3.5 h-3.5 text-[var(--text-secondary)]" /> : <Moon className="w-3.5 h-3.5 text-[var(--text-secondary)]" />}
                      <span>{resolvedTheme === 'dark' ? t('common.lightTheme', '亮色主题') : t('common.darkTheme', '暗色主题')}</span>
                    </button>
                  )}

                  {shellVisibility.showGithub && (
                    <a
                      href="https://github.com/Tonyogo/gt-hub"
                      target="_blank"
                      rel="noopener noreferrer"
                      onClick={() => setIsMoreMenuOpen(false)}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--bg-control-hover)] text-left transition-colors"
                    >
                      <Github className="w-3.5 h-3.5 text-[var(--text-secondary)]" />
                      <span>GitHub</span>
                    </a>
                  )}
                </div>

                {shellVisibility.showLogout && onLogout && (
                  <div className="py-1">
                    <button
                      type="button"
                      onClick={() => {
                        onLogout();
                        setIsMoreMenuOpen(false);
                      }}
                      className="w-full px-3 py-2 flex items-center space-x-2.5 hover:bg-[var(--status-danger-bg)] text-[var(--status-danger-text)] text-left transition-colors"
                    >
                      <LogOut className="w-3.5 h-3.5" />
                      <span>{t('nav.logout', '退出登录')}</span>
                    </button>
                  </div>
                )}
              </div>
            )}
          </div>

          {/* Global Settings Separator */}
          <div className="h-3.5 w-px bg-[var(--border-subtle)] mx-0.5 sm:mx-1 hidden sm:block" />

          {/* GitHub Repository Link */}
          {shellVisibility.showGithub && (
            <a
              href="https://github.com/Tonyogo/gt-hub"
              target="_blank"
              rel="noopener noreferrer"
              className="hidden sm:flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all items-center justify-center"
              title={t('nav.github', 'GitHub 仓库')}
            >
              <Github className="w-3.5 h-3.5" />
            </a>
          )}

          {/* Language Switcher */}
          {shellVisibility.showLanguage && (
            <button
              type="button"
              data-testid="language-toggle-btn"
              onClick={() => setLanguage(language === 'zh' ? 'en' : 'zh')}
              className="hidden sm:inline-flex items-center justify-center p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={language === 'zh' ? 'Switch to English' : '切换至简体中文'}
              aria-label={language === 'zh' ? 'Switch to English' : '切换至简体中文'}
            >
              <span className="inline-flex items-center justify-center min-w-[14px] h-3.5 text-[11px] font-semibold leading-none tracking-tight">
                {language === 'zh' ? '中' : 'EN'}
              </span>
            </button>
          )}

          {/* Theme Switcher */}
          {shellVisibility.showThemeToggle && (
            <button
              type="button"
              onClick={toggleTheme}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all"
              title={`Toggle Theme (${theme}: ${resolvedTheme})`}
            >
              {resolvedTheme === 'dark' ? <Sun className="w-3.5 h-3.5" /> : <Moon className="w-3.5 h-3.5" />}
            </button>
          )}

          {/* Logout Action */}
          {shellVisibility.showLogout && onLogout && (
            <button
              type="button"
              onClick={onLogout}
              className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--status-danger-bg)] text-[var(--text-secondary)] hover:text-[var(--status-danger-text)] border border-[var(--border-subtle)] hover:border-[var(--status-danger-border)] transition-all"
              title={t('nav.logout', '退出登录')}
            >
              <LogOut className="w-3.5 h-3.5" />
            </button>
          )}
        </div>
      </div>

      {/* Dual Panels Workspace Container */}
      <div
        style={isMobile && isStandalone ? workspaceStyle : undefined}
        className="flex-1 min-h-0 flex flex-col relative overflow-hidden"
      >
        {/* Main Dual Panels Workspace (Preserved via CSS hidden / flex toggle) */}
        <div
          ref={splitContainerRef}
          className={`flex-1 min-h-0 ${subTab === 'interactive' ? 'flex' : 'hidden'} ${isSplitMode ? 'flex-row' : 'flex-col'} relative overflow-hidden`}
        >
          {/* Main Terminal Pane */}
          <div
            ref={mainPaneRef}
            style={isSplitMode ? { width: `${splitRatio}%` } : undefined}
            className={`h-full flex flex-col min-w-0 min-h-0 relative transition-colors duration-150 ${
              isSplitMode
                ? activePane === 'main'
                  ? 'border-r border-[var(--accent-soft-border)] ring-1 ring-inset ring-[var(--accent-primary)]'
                  : 'border-r border-[var(--border-subtle)]'
                : 'w-full flex-1'
            }`}
          >
            {isSplitMode && (
              <div
                onClick={() => {
                  setActivePane('main');
                  terminalRef.current?.focus();
                }}
                className={`flex items-center justify-between px-2.5 py-1 border-t-2 border-b text-[11px] select-none shrink-0 cursor-pointer transition-colors duration-150 ${
                  activePane === 'main'
                    ? 'border-t-[var(--accent-primary)] bg-[var(--accent-soft-bg)] border-b-[var(--accent-soft-border)] text-[var(--text-primary)]'
                    : 'border-t-transparent bg-[var(--bg-surface-sub)] border-b-[var(--border-subtle)] text-[var(--text-muted)] hover:text-[var(--text-secondary)]'
                }`}
              >
                <div className="flex items-center space-x-2">
                  <span
                    className={`w-2 h-2 rounded-full transition-all ${
                      activePane === 'main'
                        ? 'bg-emerald-400 ring-2 ring-emerald-400/30 shadow-xs'
                        : 'bg-[var(--border-hover)]'
                    }`}
                  />
                  <span className={activePane === 'main' ? 'font-semibold text-[var(--accent-text)]' : 'text-[var(--text-muted)]'}>
                    {t('webTerminal.paneMain', '终端 #1')}
                  </span>
                  {activePane === 'main' && (
                    <span
                      data-testid="active-pane-badge"
                      className="px-1.5 py-0.5 rounded-md text-[11px] font-semibold bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border border-[var(--accent-soft-border)] leading-tight"
                    >
                      {t('webTerminal.activePaneBadge', '当前活动')}
                    </span>
                  )}
                </div>
                <span className="hidden sm:inline text-[11px] font-mono text-[var(--text-muted)]">Alt+←</span>
              </div>
            )}
            <div className="flex-1 min-h-0 min-w-0 h-full relative">
              <WebTerminalView
                ref={terminalRef}
                paneId="main"
                isFocusedPane={!isSplitMode || activePane === 'main'}
                onFocusPane={() => setActivePane('main')}
                adminKey={adminKey}
                hideHeader={true}
                standalone={Boolean(isStandalone)}
                isActive={subTab === 'interactive'}
                onExitStandalone={onExitStandalone}
                onToggleStandalone={(val) => {
                  if (val && onEnterStandalone) {
                    onEnterStandalone();
                  } else if (!val && onExitStandalone) {
                    onExitStandalone();
                  }
                }}
                controlledHostId={activeHostId}
                onControlledHostChange={handleHostChange}
                hideInnerHostSelector={true}
                onConnectionChange={setConnectionStatus}
                onSelectModeChange={setIsSelectMode}
                onRequestAddNode={() => setIsAddNodeModalOpen(true)}
              />
            </div>
          </div>

          {/* Draggable Vertical Splitter Divider */}
          {isSplitMode && (
            <div
              data-testid="terminal-split-divider"
              onMouseDown={handleSplitterMouseDown}
              onTouchStart={handleSplitterTouchStart}
              onDoubleClick={handleSplitterDoubleClick}
              className="w-1 hover:w-1.5 bg-[var(--border-subtle)] hover:bg-[var(--accent-primary)] cursor-col-resize transition-all shrink-0 z-20 flex items-center justify-center select-none"
              title={t('webTerminal.splitterTooltip', '双击恢复 50% 居中，拖拽调整比例')}
            >
              <div className="w-0.5 h-6 bg-[var(--border-hover)] rounded-full" />
            </div>
          )}

          {/* Secondary Split Terminal Pane */}
          {isSplitMode && (
            <div
              ref={splitPaneRef}
              style={{ width: `${100 - splitRatio}%` }}
              className={`h-full flex flex-col min-w-0 min-h-0 relative transition-colors duration-150 ${
                activePane === 'split'
                  ? 'ring-1 ring-inset ring-[var(--accent-primary)]'
                  : ''
              }`}
            >
              <div
                onClick={() => {
                  setActivePane('split');
                  splitTerminalRef.current?.focus();
                }}
                className={`flex items-center justify-between px-2.5 py-1 border-t-2 border-b text-[11px] select-none shrink-0 cursor-pointer transition-colors duration-150 ${
                  activePane === 'split'
                    ? 'border-t-[var(--accent-primary)] bg-[var(--accent-soft-bg)] border-b-[var(--accent-soft-border)] text-[var(--text-primary)]'
                    : 'border-t-transparent bg-[var(--bg-surface-sub)] border-b-[var(--border-subtle)] text-[var(--text-muted)] hover:text-[var(--text-secondary)]'
                }`}
              >
                <div className="flex items-center space-x-2">
                  <span
                    className={`w-2 h-2 rounded-full transition-all ${
                      activePane === 'split'
                        ? 'bg-emerald-400 ring-2 ring-emerald-400/30 shadow-xs'
                        : 'bg-[var(--border-hover)]'
                    }`}
                  />
                  <span className={activePane === 'split' ? 'font-semibold text-[var(--accent-text)]' : 'text-[var(--text-muted)]'}>
                    {t('webTerminal.paneSplit', '终端 #2')}
                  </span>
                  {activePane === 'split' && (
                    <span
                      data-testid="active-pane-badge"
                      className="px-1.5 py-0.5 rounded-md text-[11px] font-semibold bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border border-[var(--accent-soft-border)] leading-tight"
                    >
                      {t('webTerminal.activePaneBadge', '当前活动')}
                    </span>
                  )}
                </div>
                <div className="flex items-center space-x-2">
                  <span className="hidden sm:inline text-[11px] font-mono text-[var(--text-muted)]">Alt+→</span>
                  <button
                    type="button"
                    data-testid="close-split-pane-btn"
                    onClick={(e) => {
                      e.stopPropagation();
                      closeSplitPane(true);
                    }}
                    className="p-0.5 rounded hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] transition-colors"
                    title={t('webTerminal.closeSplitPane', '关闭分屏')}
                  >
                    <X className="w-3 h-3" />
                  </button>
                </div>
              </div>
              <div className="flex-1 min-h-0 min-w-0 h-full relative">
                <WebTerminalView
                  ref={splitTerminalRef}
                  paneId="split"
                  isFocusedPane={activePane === 'split'}
                  onFocusPane={() => setActivePane('split')}
                  onPaneExit={() => closeSplitPane(false)}
                  adminKey={adminKey}
                  hideHeader={true}
                  standalone={Boolean(isStandalone)}
                  isActive={subTab === 'interactive'}
                  onExitStandalone={onExitStandalone}
                  onToggleStandalone={(val) => {
                    if (val && onEnterStandalone) {
                      onEnterStandalone();
                    } else if (!val && onExitStandalone) {
                      onExitStandalone();
                    }
                  }}
                  controlledHostId={activeHostId}
                  onControlledHostChange={handleHostChange}
                  hideInnerHostSelector={true}
                  onConnectionChange={setConnectionStatus}
                  onSelectModeChange={setIsSelectMode}
                  onRequestAddNode={() => setIsAddNodeModalOpen(true)}
                />
              </div>
            </div>
          )}
        </div>

        <div className={`flex-1 min-h-0 ${subTab === 'files' ? 'flex' : 'hidden'} flex-col`}>
          <TerminalFileManagerView
            ref={fileManagerRef}
            adminKey={adminKey}
            activeHostId={activeHostId}
            isActive={subTab === 'files'}
            onRequestAddNode={() => setIsAddNodeModalOpen(true)}
          />
        </div>

        <div className={`flex-1 min-h-0 ${subTab === 'cron' ? 'flex' : 'hidden'} flex-col`}>
          <TerminalCronView
            ref={cronRef}
            adminKey={adminKey}
            activeHostId={activeHostId}
            isConnected={connectionStatus.isConnected}
            isActive={subTab === 'cron'}
            onRequestAddNode={() => setIsAddNodeModalOpen(true)}
          />
        </div>

        <div className={`flex-1 min-h-0 ${subTab === 'tasks' ? 'flex' : 'hidden'} flex-col`}>
          <TerminalTaskView
            ref={taskRef}
            adminKey={adminKey}
            activeHostId={activeHostId}
            isConnected={connectionStatus.isConnected}
            isActive={subTab === 'tasks'}
            onRequestAddNode={() => setIsAddNodeModalOpen(true)}
          />
        </div>

        <div className={`flex-1 min-h-0 ${subTab === 'proxy' ? 'flex' : 'hidden'} flex-col`}>
          <TerminalProxyView
            ref={proxyRef}
            adminKey={adminKey}
            activeHostId={activeHostId}
            activeHostName={activeHostName}
            hubPort={hubPort}
            isConnected={connectionStatus.isConnected}
            isActive={subTab === 'proxy'}
            onRequestAddNode={() => setIsAddNodeModalOpen(true)}
          />
        </div>
      </div>

      <ConfirmDialog
        isOpen={isResetConfirmOpen}
        onClose={() => setIsResetConfirmOpen(false)}
        onConfirm={() => {
          setIsResetConfirmOpen(false);
          getActiveTerminalRef()?.resetSession();
        }}
        title={t('webTerminal.resetSession')}
        description={t('webTerminal.resetConfirm')}
        confirmText={t('webTerminal.resetSession')}
      />
    </div>
  );
}
