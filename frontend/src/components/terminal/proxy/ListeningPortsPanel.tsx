import React, { useState, useEffect, useMemo } from 'react';
import { Server, RefreshCw, Copy, Check, Search } from 'lucide-react';
import { useTranslation } from '../../../i18n/LanguageContext';
import { buildPortForwardCommand } from '../../../utils/directProxyUrl';
import type { ListeningPortInfo } from '../TerminalProxyView';

export interface ListeningPortsPanelProps {
  hostId: string;
  ports: ListeningPortInfo[];
  isLoading: boolean;
  copiedKey: string | null;
  onRefresh: () => void;
  onCopy: (text: string, displayLabel: string, badgeKey: string) => void;
}

export const ListeningPortsPanel: React.FC<ListeningPortsPanelProps> = ({
  hostId,
  ports,
  isLoading,
  copiedKey,
  onRefresh,
  onCopy,
}) => {
  const { t, language } = useTranslation();
  const isZh = language === 'zh';
  const [filterQuery, setFilterQuery] = useState<string>('');

  useEffect(() => {
    setFilterQuery('');
  }, [hostId]);

  const filteredPorts = useMemo(() => {
    const q = filterQuery.trim().toLowerCase();
    if (!q) return ports;
    return ports.filter((p) => {
      if (String(p.port).toLowerCase().includes(q)) return true;
      if (p.process && p.process.toLowerCase().includes(q)) return true;
      if (p.address && p.address.toLowerCase().includes(q)) return true;
      return false;
    });
  }, [ports, filterQuery]);

  const defaultForwardCmd = buildPortForwardCommand(hostId, 8000, '127.0.0.1') || `gt forward ${hostId} 8000:8000`;

  return (
    <section className="ui-card flex-1 min-h-0 flex flex-col overflow-hidden">
      {/* Header */}
      <div className="px-3.5 py-2.5 border-b border-[var(--border-subtle)] flex flex-wrap items-center justify-between gap-2 shrink-0">
        <div className="flex items-center gap-2 min-w-0">
          <Server className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
          <span className="text-xs font-semibold text-[var(--text-primary)] truncate">
            {t('proxy.portsPanelTitle', 'Listening Ports & Forwarding')}
          </span>
          <span className="px-1.5 py-0.5 rounded-md bg-[var(--bg-surface-sub)] border border-[var(--border-subtle)] text-[11px] font-mono tabular-nums text-[var(--text-secondary)] shrink-0">
            {ports.length}
          </span>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          <button
            type="button"
            data-testid="proxy-ports-refresh-btn"
            onClick={onRefresh}
            disabled={isLoading}
            title={t('proxy.refresh', 'Refresh')}
            className="ui-icon-btn cursor-pointer disabled:opacity-50"
          >
            <RefreshCw className={`w-3.5 h-3.5 ${isLoading ? 'animate-spin text-[var(--accent-primary)]' : ''}`} />
          </button>

          <button
            type="button"
            data-testid="proxy-copy-forward-btn"
            onClick={() => onCopy(defaultForwardCmd, defaultForwardCmd, 'forward')}
            title={defaultForwardCmd}
            className="ui-btn-secondary flex items-center space-x-1.5 px-2.5 py-1 text-[11px] cursor-pointer"
          >
            {copiedKey === 'forward' ? (
              <Check className="w-3 h-3 text-[var(--status-success-text)]" />
            ) : (
              <Copy className="w-3 h-3 text-[var(--accent-text)]" />
            )}
            <span className="font-mono">{t('proxy.copyCliForward', 'Copy gt forward')}</span>
          </button>
        </div>
      </div>

      {/* Filter Bar */}
      <div className="px-3.5 py-2 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-sub)] shrink-0">
        <div className="relative flex items-center">
          <Search className="w-3.5 h-3.5 text-[var(--text-muted)] absolute left-2.5 pointer-events-none" />
          <input
            type="text"
            data-testid="proxy-ports-filter-input"
            value={filterQuery}
            onChange={(e) => setFilterQuery(e.target.value)}
            placeholder={t('proxy.filterPortsPlaceholder', 'Filter by port, process, or address...')}
            className="ui-input w-full pl-8 pr-2.5 py-1.5 font-mono"
          />
        </div>
      </div>

      {/* Port Rows */}
      <div className="flex-1 min-h-0 overflow-y-auto p-2.5 space-y-1.5">
        {ports.length === 0 ? (
          <div className="h-full min-h-[140px] flex items-center justify-center text-xs text-[var(--text-muted)] font-mono text-center px-4">
            {isLoading
              ? isZh
                ? '正在扫描节点监听端口...'
                : 'Scanning listening ports on agent...'
              : t('proxy.noListeningPorts', 'No listening ports discovered on this agent')}
          </div>
        ) : filteredPorts.length === 0 ? (
          <div className="h-full min-h-[140px] flex items-center justify-center text-xs text-[var(--text-muted)] font-mono text-center px-4">
            {t('proxy.noMatchingPorts', 'No matching listening ports')}
          </div>
        ) : (
          filteredPorts.map((p) => {
            const cmd = buildPortForwardCommand(hostId, p.port, p.address);
            const badgeKey = `port-${p.port}-${p.address}`;
            const isCopied = copiedKey === badgeKey;

            return (
              <div
                key={`${p.address}-${p.port}-${p.pid ?? 'nopid'}`}
                data-testid={`proxy-port-row-${p.port}`}
                className="flex items-center justify-between gap-2 px-3 py-2 rounded-lg bg-[var(--bg-surface-sub)] border border-[var(--border-subtle)] hover:border-[var(--border-hover)] transition-colors"
              >
                <div className="flex items-center gap-2 min-w-0 flex-wrap">
                  <span className="font-mono text-xs font-bold text-[var(--accent-text)] tabular-nums shrink-0">
                    :{p.port}
                  </span>
                  {p.process && (
                    <span className="px-1.5 py-0.5 rounded-md bg-[var(--bg-control)] border border-[var(--border-subtle)] text-[11px] font-mono text-[var(--text-primary)] truncate max-w-[160px]">
                      {p.process}
                    </span>
                  )}
                  <span className="px-1.5 py-0.5 rounded-md bg-[var(--bg-surface)] border border-[var(--border-subtle)] text-[11px] font-mono text-[var(--text-muted)] tabular-nums shrink-0">
                    {p.address}
                  </span>
                </div>

                <div className="flex items-center gap-2 shrink-0 min-w-0">
                  {cmd && (
                    <span className="hidden sm:inline font-mono text-[11px] text-[var(--text-muted)] truncate max-w-[240px]">
                      {cmd}
                    </span>
                  )}
                  <button
                    type="button"
                    disabled={!cmd}
                    onClick={() => cmd && onCopy(cmd, cmd, badgeKey)}
                    title={cmd || undefined}
                    className={`flex items-center space-x-1 px-2 py-1 rounded-md text-[11px] font-mono border transition-colors cursor-pointer shrink-0 disabled:opacity-50 ${
                      isCopied
                        ? 'bg-[var(--status-success-bg)] text-[var(--status-success-text)] border-[var(--status-success-border)]'
                        : 'bg-[var(--bg-surface)] text-[var(--text-secondary)] border-[var(--border-subtle)] hover:border-[var(--accent-soft-border)] hover:text-[var(--accent-text)]'
                    }`}
                  >
                    {isCopied ? (
                      <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                    ) : (
                      <Copy className="w-3 h-3 text-[var(--accent-text)] shrink-0" />
                    )}
                    <span>{isCopied ? (isZh ? '已复制' : 'Copied') : 'gt forward'}</span>
                  </button>
                </div>
              </div>
            );
          })
        )}
      </div>
    </section>
  );
};

export default ListeningPortsPanel;
