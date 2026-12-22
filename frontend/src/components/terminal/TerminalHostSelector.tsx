import React, { useState, useEffect, useRef, useMemo, useCallback } from 'react';
import { createPortal } from 'react-dom';
import {
  Server,
  ChevronDown,
  Check,
  Plus,
  Copy,
  Search,
  RefreshCw,
  Terminal,
  Trash2,
  Wifi,
} from 'lucide-react';
import { useTranslation } from '../../i18n/LanguageContext';
import { formatRelativeTime, formatUptime } from '../../utils/timeHelpers';
import { apiFetch, getStoredAdminKey } from '../../utils/apiClient';
import { ModalShell } from '../ui/ModalShell';
import { ConfirmDialog } from '../ui/ConfirmDialog';

export interface ManagedHostItem {
  id: string;
  name: string;
  hostname: string;
  ip: string;
  platform: string;
  status: 'online' | 'offline';
  lastSeen: number;
  startTime?: number;
  type: 'agent';
  version?: string;
}

export interface TerminalHostSelectorProps {
  adminKey: string;
  activeHostId: string;
  onSelectHost: (hostId: string) => void;
  onHostsMetaChange?: (meta: { activeHostName?: string; hubPort?: number }) => void;
  isAddModalOpen?: boolean;
  onAddModalOpenChange?: (open: boolean) => void;
  connectionStatus?: {
    isConnected: boolean;
    isConnecting: boolean;
  };
}

export function TerminalHostSelector({
  adminKey,
  activeHostId,
  onSelectHost,
  onHostsMetaChange,
  isAddModalOpen: propIsAddModalOpen,
  onAddModalOpenChange,
  connectionStatus,
}: TerminalHostSelectorProps) {
  const { t, lang } = useTranslation();
  const [hosts, setHosts] = useState<ManagedHostItem[]>(() => {
    if (typeof window !== 'undefined') {
      try {
        const cached = window.sessionStorage?.getItem('cached_terminal_hosts');
        if (cached) {
          const parsed = JSON.parse(cached);
          if (Array.isArray(parsed) && parsed.length > 0) return parsed;
        }
      } catch {}
    }
    return [];
  });
  const [serverStartTime, setServerStartTime] = useState<number | null>(() => {
    if (typeof window !== 'undefined') {
      try {
        const cached = window.sessionStorage?.getItem('cached_terminal_server_start_time');
        if (cached) {
          const parsed = Number(cached);
          if (!isNaN(parsed) && parsed > 0) return parsed;
        }
      } catch {}
    }
    return null;
  });
  const [hubPort, setHubPort] = useState<number | undefined>(() => {
    if (typeof window !== 'undefined') {
      try {
        const cached = window.sessionStorage?.getItem('cached_terminal_hub_port');
        if (cached) {
          const parsed = Number(cached);
          if (Number.isInteger(parsed) && parsed > 0 && parsed <= 65535) return parsed;
        }
      } catch {}
    }
    return undefined;
  });
  const hasLoadedRef = useRef<boolean>(false);
  const [isOpen, setIsOpen] = useState<boolean>(false);
  const [internalAddModalOpen, setInternalAddModalOpen] = useState<boolean>(false);
  const isAddModalOpen = propIsAddModalOpen !== undefined ? propIsAddModalOpen : internalAddModalOpen;
  const setIsAddModalOpen = (open: boolean) => {
    setInternalAddModalOpen(open);
    onAddModalOpenChange?.(open);
  };
  const [searchQuery, setSearchQuery] = useState<string>('');
  const [hideOffline, setHideOffline] = useState<boolean>(() => {
    if (typeof window !== 'undefined') {
      try {
        return localStorage.getItem('terminal_hide_offline_hosts') === 'true';
      } catch {}
    }
    return false;
  });

  const toggleHideOffline = () => {
    setHideOffline((prev) => {
      const next = !prev;
      try {
        localStorage.setItem('terminal_hide_offline_hosts', String(next));
      } catch {}
      return next;
    });
  };
  const [copiedInstall, setCopiedInstall] = useState<boolean>(false);
  const [copied, setCopied] = useState<boolean>(false);
  const [installPlatform, setInstallPlatform] = useState<'unix' | 'windows'>('unix');
  const [isLoading, setIsLoading] = useState<boolean>(false);
  const [isClearingOffline, setIsClearingOffline] = useState<boolean>(false);
  const [isClearOfflineConfirmOpen, setIsClearOfflineConfirmOpen] = useState<boolean>(false);
  const [clearOfflineError, setClearOfflineError] = useState<string | null>(null);

  const triggerRef = useRef<HTMLButtonElement>(null);
  const popoverRef = useRef<HTMLDivElement>(null);
  const [dropdownPos, setDropdownPos] = useState<{
    top: number;
    left: number;
    width?: number;
    maxHeight?: number;
  }>({ top: 0, left: 0 });

  const updateDropdownPosition = useCallback(() => {
    if (!triggerRef.current) return;
    const rect = triggerRef.current.getBoundingClientRect();
    const dropdownWidth = 320; // sm:w-80 default approx
    const margin = 8;

    // Horizontal boundary clamping
    let left = rect.left;
    if (typeof window !== 'undefined') {
      left = Math.max(margin, Math.min(rect.left, window.innerWidth - dropdownWidth - margin));
    }

    // Vertical boundary checking & flipping
    let top = rect.bottom + 6;
    const popoverHeight = 360;
    if (typeof window !== 'undefined') {
      if (window.innerHeight - rect.bottom < 280 && rect.top > 280) {
        top = Math.max(margin, rect.top - popoverHeight - 6);
      }
    }

    const maxHeight = typeof window !== 'undefined' ? Math.min(380, window.innerHeight - 32) : 380;

    setDropdownPos({
      top,
      left,
      width: dropdownWidth,
      maxHeight,
    });
  }, []);

  const fetchHosts = async () => {
    try {
      setIsLoading(true);
      const effectiveKey = adminKey || getStoredAdminKey();
      const res = await apiFetch('/api/terminal/hosts', {
        headers: effectiveKey ? { 'x-admin-key': effectiveKey } : {},
      });
      if (res.ok) {
        const data = await res.json();
        if (Array.isArray(data.hosts)) {
          setHosts(data.hosts);
          try {
            window.sessionStorage?.setItem('cached_terminal_hosts', JSON.stringify(data.hosts));
          } catch {}
        }
        if (typeof data.serverStartTime === 'number' && data.serverStartTime > 0) {
          setServerStartTime(data.serverStartTime);
          try {
            window.sessionStorage?.setItem('cached_terminal_server_start_time', data.serverStartTime.toString());
          } catch {}
        }
        if (typeof data.hubPort === 'number' && Number.isInteger(data.hubPort) && data.hubPort > 0) {
          setHubPort(data.hubPort);
          try {
            window.sessionStorage?.setItem('cached_terminal_hub_port', data.hubPort.toString());
          } catch {}
        }
      }
    } catch {
      // Ignore network fetch error
    } finally {
      setIsLoading(false);
      hasLoadedRef.current = true;
    }
  };

  const handleClearOfflineHosts = (e: React.MouseEvent) => {
    e.stopPropagation();
    setIsOpen(false);
    setClearOfflineError(null);
    setIsClearOfflineConfirmOpen(true);
  };

  const confirmClearOfflineHosts = async () => {
    try {
      setIsClearingOffline(true);
      setClearOfflineError(null);
      const effectiveKey = adminKey || getStoredAdminKey();
      const res = await apiFetch('/api/terminal/hosts/offline', {
        method: 'DELETE',
        headers: effectiveKey ? { 'x-admin-key': effectiveKey } : {},
      });
      if (!res.ok) {
        const data = await res.json().catch(() => ({}));
        setClearOfflineError(data?.error || `HTTP ${res.status}`);
        return;
      }
      await fetchHosts();
      setIsClearOfflineConfirmOpen(false);
    } catch (err: any) {
      setClearOfflineError(err?.message || 'Failed to clear offline hosts');
    } finally {
      setIsClearingOffline(false);
    }
  };

  useEffect(() => {
    fetchHosts();
    const interval = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) {
        return;
      }
      fetchHosts();
    }, 10000);
    return () => clearInterval(interval);
  }, [adminKey]);

  // Auto-switch to first online host if current activeHostId is absent or invalid
  useEffect(() => {
    // Prevent wiping activeHostId before the initial fetch completes when local state is empty
    if (!hasLoadedRef.current && hosts.length === 0) {
      return;
    }

    if (hosts.length === 0) {
      if (activeHostId) {
        onSelectHost('');
      }
      return;
    }

    const currentHost = hosts.find((h) => h.id === activeHostId);
    if (!currentHost || currentHost.status !== 'online') {
      const firstOnline = hosts.find((h) => h.status === 'online');
      if (firstOnline) {
        if (firstOnline.id !== activeHostId) {
          onSelectHost(firstOnline.id);
        }
      } else if (!currentHost && hosts.length > 0) {
        onSelectHost(hosts[0].id);
      }
    }
  }, [hosts, activeHostId, onSelectHost]);

  useEffect(() => {
    if (!isOpen) return;
    updateDropdownPosition();

    const handleOutsideClick = (e: MouseEvent) => {
      const target = e.target as Node;
      if (
        triggerRef.current &&
        !triggerRef.current.contains(target) &&
        popoverRef.current &&
        !popoverRef.current.contains(target)
      ) {
        setIsOpen(false);
      }
    };

    const handleWindowChange = () => {
      updateDropdownPosition();
    };

    document.addEventListener('mousedown', handleOutsideClick);
    window.addEventListener('resize', handleWindowChange);
    window.addEventListener('scroll', handleWindowChange, true);

    return () => {
      document.removeEventListener('mousedown', handleOutsideClick);
      window.removeEventListener('resize', handleWindowChange);
      window.removeEventListener('scroll', handleWindowChange, true);
    };
  }, [isOpen, updateDropdownPosition]);

  const activeHost = useMemo(() => {
    return hosts.find((h) => h.id === activeHostId) || null;
  }, [hosts, activeHostId]);

  useEffect(() => {
    if (onHostsMetaChange) {
      onHostsMetaChange({
        activeHostName: activeHost?.name,
        hubPort,
      });
    }
  }, [activeHost?.name, hubPort, onHostsMetaChange]);

  const filteredHosts = useMemo(() => {
    let list = hosts;
    if (hideOffline) {
      list = list.filter((h) => h.status === 'online');
    }
    if (searchQuery.trim()) {
      const q = searchQuery.toLowerCase();
      list = list.filter(
        (h) =>
          h.name.toLowerCase().includes(q) ||
          h.id.toLowerCase().includes(q) ||
          h.ip.toLowerCase().includes(q) ||
          h.platform.toLowerCase().includes(q)
      );
    }

    // Defensive deduplication by name (online takes precedence over offline)
    const nameMap = new Map<string, ManagedHostItem>();
    for (const h of list) {
      const existing = nameMap.get(h.name);
      if (!existing) {
        nameMap.set(h.name, h);
      } else if (h.status === 'online' && existing.status !== 'online') {
        nameMap.set(h.name, h);
      } else if (h.status === existing.status && (h.lastSeen || 0) > (existing.lastSeen || 0)) {
        nameMap.set(h.name, h);
      }
    }

    return Array.from(nameMap.values()).sort((a, b) => {
      if (a.status !== b.status) {
        return a.status === 'online' ? -1 : 1;
      }
      return a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' });
    });
  }, [hosts, searchQuery, hideOffline]);

  const onlineCount = useMemo(() => hosts.filter((h) => h.status === 'online').length, [hosts]);
  const hasOfflineHosts = useMemo(() => hosts.some((h) => h.status === 'offline'), [hosts]);

  const installCommand = useMemo(() => {
    const origin = typeof window !== 'undefined' ? window.location.origin : 'http://localhost:3000';
    return installPlatform === 'windows'
      ? `irm "${origin}/install.ps1" | iex`
      : `curl -fsSL "${origin}/install.sh" | bash`;
  }, [installPlatform]);

  const agentCommand = useMemo(() => {
    const origin = typeof window !== 'undefined' ? window.location.origin : 'http://localhost:3000';
    const effectiveKey = adminKey || (typeof localStorage !== 'undefined' ? localStorage.getItem('adminKey') || '' : '');
    return `gt login "${origin}" "${effectiveKey}" && gt agent name "my-server" && gt agent start`;
  }, [adminKey]);

  const copyToClipboard = (text: string, onSuccess: () => void) => {
    if (typeof navigator !== 'undefined' && navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard
        .writeText(text)
        .then(onSuccess)
        .catch(() => {
          fallbackCopy(text, onSuccess);
        });
    } else {
      fallbackCopy(text, onSuccess);
    }
  };

  const fallbackCopy = (text: string, onSuccess: () => void) => {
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
      onSuccess();
    } catch {
      // Ignore
    }
  };

  const handleCopyInstall = () => {
    copyToClipboard(installCommand, () => {
      setCopiedInstall(true);
      setTimeout(() => setCopiedInstall(false), 2000);
    });
  };

  const handleCopyCommand = () => {
    copyToClipboard(agentCommand, () => {
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    });
  };

  const serverUptimeRaw = serverStartTime ? formatUptime(serverStartTime, lang) : '';
  const serverUptimeText = serverUptimeRaw
    ? t('webTerminal.hostSelector.serverUptime', { uptime: serverUptimeRaw }).replace('{uptime}', serverUptimeRaw)
    : '';

  const popoverContent = isOpen && typeof document !== 'undefined' ? (
    <div
      ref={popoverRef}
      style={{
        position: 'fixed',
        top: `${dropdownPos.top}px`,
        left: `${dropdownPos.left}px`,
        maxHeight: dropdownPos.maxHeight ? `${dropdownPos.maxHeight}px` : undefined,
      }}
      className="ui-modal-shell w-72 sm:w-80 rounded-xl bg-[var(--bg-surface)] border border-[var(--border-subtle)] shadow-[var(--shadow-popover)] z-[55] overflow-hidden font-sans flex flex-col"
    >
      {/* Header with Search, Add Node Button & Clear Offline */}
      <div className="p-2 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-sub)] space-y-2 shrink-0">
        <div className="flex flex-wrap items-center justify-between gap-1 text-xs px-1">
          <span className="font-semibold text-[var(--text-secondary)] flex items-center space-x-1.5 min-w-0">
            <Server className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
            <span>
              {t('webTerminal.hostSelector.hostsCount', {
                online: onlineCount.toString(),
                total: hosts.length.toString(),
              })
                .replace('{online}', onlineCount.toString())
                .replace('{total}', hosts.length.toString())}
            </span>
            {serverUptimeText && (
              <span
                className="text-[11px] font-normal text-[var(--text-muted)] font-mono tabular-nums truncate"
                title={
                  serverStartTime
                    ? `${t('webTerminal.hostSelector.serverStartedAt', '服务启动时间: ')}${new Date(serverStartTime).toLocaleString()}`
                    : undefined
                }
              >
                · {serverUptimeText}
              </span>
            )}
          </span>

          <div className="flex items-center space-x-1.5">
            {hasOfflineHosts && (
              <button
                type="button"
                onClick={handleClearOfflineHosts}
                disabled={isClearingOffline}
                className="flex items-center space-x-1 px-1.5 py-0.5 rounded-md bg-[var(--status-danger-bg)] hover:opacity-90 text-[var(--status-danger-text)] border border-[var(--status-danger-border)] text-[11px] font-medium transition-all active:scale-95 cursor-pointer disabled:opacity-50"
                title={t('webTerminal.hostSelector.clearOfflineTooltip', '清除当前所有已离线的主机节点')}
              >
                <Trash2 className="w-3 h-3" />
                <span>{t('webTerminal.hostSelector.clearOffline', '清理离线')}</span>
              </button>
            )}

            <button
              type="button"
              onClick={() => {
                setIsOpen(false);
                setIsAddModalOpen(true);
              }}
              className="flex items-center space-x-1 px-2 py-0.5 rounded-md bg-[var(--accent-soft-bg)] hover:opacity-90 text-[var(--accent-text)] border border-[var(--accent-soft-border)] text-[11px] font-medium transition-all active:scale-95 cursor-pointer"
            >
              <Plus className="w-3 h-3" />
              <span>{t('webTerminal.hostSelector.addNode')}</span>
            </button>
          </div>
        </div>

        {/* Filter Input */}
        <div className="relative">
          <Search className="w-3.5 h-3.5 absolute left-2.5 top-1/2 -translate-y-1/2 text-[var(--text-muted)]" />
          <input
            type="text"
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            placeholder={t('webTerminal.hostSelector.filterPlaceholder')}
            className="w-full pl-8 pr-8 py-1 bg-[var(--bg-input)] border border-[var(--border-input)] rounded-lg text-xs text-[var(--text-primary)] placeholder-[var(--text-muted)] focus:outline-none focus:border-[var(--accent-fill)]"
          />
          <button
            type="button"
            onClick={toggleHideOffline}
            className={`absolute right-1.5 top-1/2 -translate-y-1/2 p-1 rounded-md transition-all ${
              hideOffline
                ? 'text-[var(--status-success-text)] bg-[var(--status-success-bg)] border border-[var(--status-success-border)]'
                : 'text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
            }`}
            title={hideOffline ? t('webTerminal.hostSelector.showAllHosts') : t('webTerminal.hostSelector.showOnlyOnline')}
          >
            <Wifi className="w-3 h-3" />
          </button>
        </div>
      </div>

      {/* Host Item List */}
      <div className="max-h-64 sm:max-h-80 overflow-y-auto overscroll-contain p-1 pb-2 divide-y divide-[var(--border-subtle)]">
        {filteredHosts.map((h) => {
          const isSelected = h.id === activeHostId;
          const isOnline = h.status === 'online';
          const onlineSince = h.startTime || h.lastSeen;
          const nodeUptimeRaw = isOnline && onlineSince ? formatUptime(onlineSince, lang) : '';
          const nodeUptimeText = nodeUptimeRaw
            ? t('webTerminal.hostSelector.nodeUptime', { uptime: nodeUptimeRaw }).replace('{uptime}', nodeUptimeRaw)
            : '';
          const buttonTooltip = isOnline && onlineSince
            ? `${t('webTerminal.hostSelector.nodeOnlineAt', '节点上线时间: ')}${new Date(onlineSince).toLocaleString()}`
            : !isOnline && h.lastSeen
            ? `${t('webTerminal.hostSelector.offlineAt', '最后离线时间: ')}${new Date(h.lastSeen).toLocaleString()}`
            : undefined;

          return (
            <button
              key={h.id}
              type="button"
              onClick={() => {
                onSelectHost(h.id);
                setIsOpen(false);
              }}
              title={buttonTooltip}
              className={`relative w-full p-2 rounded-lg flex items-center justify-between text-left transition-all ${
                isSelected
                  ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] font-medium'
                  : 'hover:bg-[var(--bg-control-hover)] text-[var(--text-primary)]'
              }`}
            >
              {isSelected && <span className="ui-row-indicator" />}
              <div className="flex items-center space-x-2.5 min-w-0">
                <div
                  className={`w-7 h-7 rounded-lg flex items-center justify-center shrink-0 ${
                    isSelected
                      ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)]'
                      : isOnline
                      ? 'bg-[var(--status-success-bg)] text-[var(--status-success-text)]'
                      : 'bg-[var(--bg-control)] text-[var(--text-muted)]'
                  }`}
                >
                  <Server className="w-4 h-4" />
                </div>

                <div className="min-w-0">
                  <div className="flex items-center space-x-1.5">
                    <span className="text-xs truncate font-mono">
                      {h.name}
                    </span>
                    <span
                      className={`w-1.5 h-1.5 rounded-full shrink-0 ${
                        isOnline ? 'bg-emerald-400 dark:shadow-[0_0_8px_rgba(52,211,153,0.65)]' : 'bg-zinc-400 dark:bg-zinc-500'
                      }`}
                    />
                  </div>
                  <div className="text-[11px] text-[var(--text-muted)] truncate font-mono tabular-nums">
                    {isOnline
                      ? `${h.ip} · ${h.platform}${nodeUptimeText ? ` · ${nodeUptimeText}` : ''}`
                      : `${h.ip} · ${formatRelativeTime(h.lastSeen, lang)}`}
                  </div>
                </div>
              </div>

              {isSelected && <Check className="w-4 h-4 text-[var(--accent-text)] shrink-0 ml-2" />}
            </button>
          );
        })}

        {filteredHosts.length === 0 && (
          <div className="p-4 text-center text-xs text-[var(--text-muted)] font-sans space-y-1.5">
            {isLoading ? <RefreshCw className="w-4 h-4 animate-spin mx-auto mb-1 text-[var(--accent-text)]" /> : null}
            <div>{t('webTerminal.hostSelector.noHosts', '未找到匹配的主机节点')}</div>
            {hideOffline && hasOfflineHosts && (
              <button
                type="button"
                onClick={() => {
                  setHideOffline(false);
                  try {
                    localStorage.setItem('terminal_hide_offline_hosts', 'false');
                  } catch {}
                }}
                className="text-[11px] text-[var(--accent-text)] hover:underline inline-flex items-center space-x-1"
              >
                <span>{t('webTerminal.hostSelector.clickToShowAll', '显示全部')}</span>
              </button>
            )}
          </div>
        )}

        {/* Helper tip when no hosts exist */}
        {hosts.length === 0 && !searchQuery.trim() && (
          <div className="p-2.5 bg-[var(--accent-soft-bg)] rounded-lg m-1 border border-[var(--accent-soft-border)] text-[11px] text-[var(--text-secondary)] font-sans leading-relaxed">
            {t(
              'webTerminal.hostSelector.onlyLocalTip',
              '当前暂无在线主机。点击上方「接入内网新节点」即可通过反向隧道将服务器接入此终端。'
            )}
          </div>
        )}
      </div>
    </div>
  ) : null;

  return (
    <div className="relative inline-flex items-center space-x-1">
      {/* Node Trigger Pill Button */}
      <button
        ref={triggerRef}
        type="button"
        onClick={() => {
          const nextOpen = !isOpen;
          setIsOpen(nextOpen);
          if (nextOpen) {
            updateDropdownPosition();
            fetchHosts();
          }
        }}
        className={`flex items-center space-x-1.5 px-2 py-1 rounded-lg border text-xs font-mono transition-all select-none active:scale-95 ${
          isOpen
            ? 'bg-[var(--accent-soft-bg)] border-[var(--accent-soft-border)] text-[var(--accent-text)] shadow-xs'
            : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)]'
        }`}
        title={t('webTerminal.hostSelector.switchHostPrompt')}
      >
        <Server className={`w-3.5 h-3.5 shrink-0 ${activeHost && activeHost.status === 'online' ? 'text-[var(--status-success-text)]' : 'text-[var(--text-muted)]'}`} />

        <span className="font-medium text-[11px] max-w-[72px] sm:max-w-[130px] truncate">
          {activeHost ? activeHost.name : t('webTerminal.emptyState.noOnlineHosts', '无在线节点')}
        </span>

        {/* Online/Connection Status Dot */}
        <span className="relative flex items-center justify-center w-2 h-2 shrink-0">
          {!activeHost ? (
            <span className="w-1.5 h-1.5 rounded-full bg-zinc-400 dark:bg-zinc-500" />
          ) : connectionStatus ? (
            connectionStatus.isConnected ? (
              <>
                <span className="w-1.5 h-1.5 rounded-full bg-emerald-400" />
                <span className="absolute w-2 h-2 rounded-full bg-emerald-400 animate-ping opacity-60" />
              </>
            ) : connectionStatus.isConnecting ? (
              <>
                <span className="w-1.5 h-1.5 rounded-full bg-amber-400" />
                <span className="absolute w-2 h-2 rounded-full bg-amber-400 animate-ping opacity-60" />
              </>
            ) : (
              <span className="w-1.5 h-1.5 rounded-full bg-rose-400" />
            )
          ) : activeHost.status === 'online' ? (
            <>
              <span className="w-1.5 h-1.5 rounded-full bg-emerald-400" />
              <span className="absolute w-2 h-2 rounded-full bg-emerald-400 animate-ping opacity-60" />
            </>
          ) : (
            <span className="w-1.5 h-1.5 rounded-full bg-zinc-400 dark:bg-zinc-500" />
          )}
        </span>

        <ChevronDown className={`w-3 h-3 text-[var(--text-muted)] transition-transform duration-200 ${isOpen ? 'rotate-180 text-[var(--accent-text)]' : ''}`} />
      </button>

      {/* Quick Add Node Plus Button Beside Trigger (hidden on mobile to prevent header overcrowding) */}
      <button
        type="button"
        onClick={() => {
          setIsOpen(false);
          setIsAddModalOpen(true);
        }}
        className="hidden sm:inline-flex p-1 sm:p-1.5 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-secondary)] hover:text-[var(--text-primary)] border border-[var(--border-subtle)] transition-all cursor-pointer shrink-0"
        title={t('webTerminal.hostSelector.addNode', '接入内网新节点')}
        aria-label={t('webTerminal.hostSelector.addNode', '接入内网新节点')}
      >
        <Plus className="w-3.5 h-3.5" />
      </button>

      {/* Host Dropdown Popover via Portal */}
      {typeof document !== 'undefined' && popoverContent && (() => {
        const dropdownPortal = createPortal(popoverContent, document.body);
        return dropdownPortal;
      })()}

      {/* Add Intranet Node Guide Modal */}
      <ModalShell
        isOpen={isAddModalOpen}
        onClose={() => setIsAddModalOpen(false)}
        title={t('webTerminal.hostSelector.addNodeTitle')}
        icon={<Terminal className="w-4 h-4 text-[var(--accent-text)]" />}
        maxWidthClassName="max-w-lg"
        footer={
          <div className="flex justify-end">
            <button
              type="button"
              onClick={() => setIsAddModalOpen(false)}
              className="ui-btn-secondary px-4 py-1.5 cursor-pointer"
            >
              {t('webTerminal.done')}
            </button>
          </div>
        }
      >
        <div className="space-y-4 text-xs font-sans">
          <p className="text-[var(--text-secondary)] leading-relaxed">
            {t('webTerminal.hostSelector.addNodeDesc')}
          </p>

          {/* Step 1: Install gt CLI */}
          <div className="space-y-1.5">
            <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-[var(--text-muted)]">
              <div className="flex items-center gap-2">
                <span className="font-semibold text-[var(--text-primary)]">
                  {t('webTerminal.hostSelector.step1InstallTitle', '步骤 1：安装 gt 命令行工具')}
                </span>
                <div className="inline-flex items-center rounded-lg bg-[var(--bg-control)] p-0.5 border border-[var(--border-input)]">
                  <button
                    type="button"
                    onClick={() => setInstallPlatform('unix')}
                    className={`px-2 py-0.5 rounded-md text-[10px] font-medium transition-colors cursor-pointer border ${
                      installPlatform === 'unix'
                        ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                        : 'border-transparent text-[var(--text-muted)] hover:text-[var(--text-primary)]'
                    }`}
                  >
                    Linux / macOS
                  </button>
                  <button
                    type="button"
                    onClick={() => setInstallPlatform('windows')}
                    className={`px-2 py-0.5 rounded-md text-[10px] font-medium transition-colors cursor-pointer border ${
                      installPlatform === 'windows'
                        ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                        : 'border-transparent text-[var(--text-muted)] hover:text-[var(--text-primary)]'
                    }`}
                  >
                    Windows
                  </button>
                </div>
              </div>
              <span className="font-mono text-[var(--status-success-text)]">
                {t('webTerminal.hostSelector.installRequirements', '零依赖单二进制，支持 Linux & macOS (x64/arm64) 与 Windows (x64)')}
              </span>
            </div>

            <div className="relative group">
              <pre className="p-3 pr-10 rounded-xl bg-[var(--code-bg)] border border-[var(--border-input)] font-mono text-[11px] text-[var(--code-text)] overflow-x-auto whitespace-pre-wrap break-all select-all">
                {installCommand}
              </pre>
              <button
                type="button"
                onClick={handleCopyInstall}
                className={`absolute top-2 right-2 p-1.5 flex items-center justify-center cursor-pointer transition-colors ${
                  copiedInstall
                    ? 'rounded-lg bg-[var(--status-success-bg)] text-[var(--status-success-text)] border border-[var(--status-success-border)]'
                    : 'ui-btn-primary'
                }`}
                title={copiedInstall ? t('webTerminal.hostSelector.commandCopied', '命令已复制！') : t('webTerminal.hostSelector.copyInstallCommand', '复制安装命令')}
                aria-label={copiedInstall ? t('webTerminal.hostSelector.commandCopied', '命令已复制！') : t('webTerminal.hostSelector.copyInstallCommand', '复制安装命令')}
              >
                {copiedInstall ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
              </button>
            </div>
          </div>

          {/* Step 2: Connect & Start Agent */}
          <div className="space-y-1.5">
            <div className="flex flex-wrap items-center justify-between gap-1 text-[11px] text-[var(--text-muted)]">
              <span className="font-semibold text-[var(--text-primary)]">
                {t('webTerminal.hostSelector.step2RunTitle', '步骤 2：连接并启动后台 Agent')}
              </span>
              <span className="font-mono text-[var(--status-success-text)]">
                {t('webTerminal.hostSelector.autoConnectTip', '自动建立出站安全长连接，同名节点重启将自动重新上线')}
              </span>
            </div>

            <div className="relative group">
              <pre className="p-3 pr-10 rounded-xl bg-[var(--code-bg)] border border-[var(--border-input)] font-mono text-[11px] text-[var(--code-text)] overflow-x-auto whitespace-pre-wrap break-all select-all">
                {agentCommand}
              </pre>
              <button
                type="button"
                onClick={handleCopyCommand}
                className={`absolute top-2 right-2 p-1.5 flex items-center justify-center cursor-pointer transition-colors ${
                  copied
                    ? 'rounded-lg bg-[var(--status-success-bg)] text-[var(--status-success-text)] border border-[var(--status-success-border)]'
                    : 'ui-btn-primary'
                }`}
                title={copied ? t('webTerminal.hostSelector.commandCopied', '命令已复制！') : t('webTerminal.hostSelector.copyRunCommand', '复制启动命令')}
                aria-label={copied ? t('webTerminal.hostSelector.commandCopied', '命令已复制！') : t('webTerminal.hostSelector.copyRunCommand', '复制启动命令')}
              >
                {copied ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
              </button>
            </div>
          </div>

          <div className="rounded-xl bg-[var(--accent-soft-bg)] border border-[var(--accent-soft-border)] p-3 text-[11px] text-[var(--accent-text)] space-y-1">
            <div className="font-semibold flex items-center space-x-1">
              <span>💡 {t('webTerminal.hostSelector.directTunnelTitle', '反向安全隧道')}</span>
            </div>
            <p className="text-[var(--text-secondary)] leading-normal">
              {t(
                'webTerminal.hostSelector.directTunnelDesc',
                'Agent 启动后会直接与当前代理建立出站 WebSocket 安全长连接，无需公网 IP 和开放端口。连接成功后将立即出现在上方节点列表中。'
              )}
            </p>
            <p className="text-[var(--text-secondary)] leading-normal pt-1 border-t border-[var(--accent-soft-border)]">
              {t(
                'webTerminal.hostSelector.addNodeTip',
                '可通过 gt agent name "my-server" 设置持久化机器标识，同名节点重启时将自动复用并更新状态，避免重复卡片。'
              )}
            </p>
          </div>
        </div>
      </ModalShell>

      <ConfirmDialog
        isOpen={isClearOfflineConfirmOpen}
        onClose={() => {
          setIsClearOfflineConfirmOpen(false);
          setClearOfflineError(null);
        }}
        onConfirm={confirmClearOfflineHosts}
        isLoading={isClearingOffline}
        errorMessage={clearOfflineError}
        title={t('webTerminal.hostSelector.clearOffline', '清理离线')}
        description={t('webTerminal.hostSelector.clearOfflineConfirm', '确定清除所有离线节点吗？')}
        confirmText={t('webTerminal.hostSelector.clearOffline', '清理离线')}
      />
    </div>
  );
}

