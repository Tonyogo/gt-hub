import React, { useState } from 'react';
import { Globe, Copy, Check, Terminal, RefreshCw, Loader2 } from 'lucide-react';
import { useTranslation } from '../../../i18n/LanguageContext';
import type { AgentEgressInfo } from '../TerminalProxyView';
import {
  DirectProxyUrlOptions,
  buildDirectProxyUrl,
  buildDirectProxyExportCommand,
  buildDirectProxyCurlCommand,
  buildDirectProxyClientFields,
} from '../../../utils/directProxyUrl';

type DirectProxyMode = 'url' | 'export' | 'curl' | 'fields';

export interface DirectProxyHeroCardProps {
  hostId: string;
  proxyOptions: DirectProxyUrlOptions;
  localProxyOptions: DirectProxyUrlOptions;
  egressInfo?: AgentEgressInfo | null;
  isLoadingEgress?: boolean;
  egressError?: boolean;
  onRefreshEgress?: () => void;
  copiedKey: string | null;
  onCopy: (text: string, displayLabel: string, badgeKey: string) => void;
}

export const DirectProxyHeroCard: React.FC<DirectProxyHeroCardProps> = ({
  hostId,
  proxyOptions,
  localProxyOptions,
  egressInfo,
  isLoadingEgress = false,
  egressError = false,
  onRefreshEgress,
  copiedKey,
  onCopy,
}) => {
  const { t } = useTranslation();
  const [mode, setMode] = useState<DirectProxyMode>('url');
  const [endpointMode, setEndpointMode] = useState<'local' | 'current'>('local');

  const isSameAsLocal =
    proxyOptions.hostname.toLowerCase() === '127.0.0.1' &&
    proxyOptions.host === localProxyOptions.host;

  const activeProxyOptions =
    endpointMode === 'local' ? localProxyOptions : proxyOptions;

  const urlInfo = buildDirectProxyUrl(activeProxyOptions);
  const exportInfo = buildDirectProxyExportCommand(activeProxyOptions);
  const curlInfo = buildDirectProxyCurlCommand(activeProxyOptions);
  const fields = buildDirectProxyClientFields(activeProxyOptions);

  const isLan = urlInfo.isLan;
  const fallbackCmd = `gt proxy ${hostId} -p 1080`;

  const egressMeta = [egressInfo?.loc, egressInfo?.colo].filter(Boolean).join(' · ');
  const egressDisplay = egressInfo?.ip
    ? `${egressInfo.ip}${egressMeta ? ` (${egressMeta})` : ''}`
    : '';

  const activeCopyTarget =
    mode === 'export'
      ? { text: exportInfo.command, display: exportInfo.displayCommand, badgeKey: 'direct-export' }
      : mode === 'curl'
      ? { text: curlInfo.command, display: curlInfo.displayCommand, badgeKey: 'direct-curl' }
      : { text: urlInfo.url, display: urlInfo.displayUrl, badgeKey: 'direct-proxy' };

  const isPrimaryCopied = copiedKey === activeCopyTarget.badgeKey;

  const primaryButtonLabel =
    mode === 'export'
      ? t('proxy.copyDirectExport', 'Copy export')
      : mode === 'curl'
      ? 'Copy cURL'
      : t('proxy.copyDirectUrl', 'Copy URL');

  return (
    <section
      data-testid="proxy-direct-hero"
      className="ui-card border-[var(--accent-soft-border)] p-3 sm:p-3.5 shrink-0 space-y-2.5"
    >
      {/* Header Row */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center flex-wrap gap-2 min-w-0">
          <div className="w-7 h-7 rounded-lg bg-[var(--accent-soft-bg)] border border-[var(--accent-soft-border)] flex items-center justify-center text-[var(--accent-text)] shrink-0">
            <Globe className="w-3.5 h-3.5" />
          </div>
          <span className="text-xs sm:text-sm font-semibold text-[var(--text-primary)] truncate">
            {t('proxy.directProxyTitle', 'Hub Direct HTTP/HTTPS Proxy')}
          </span>
          <span
            className={`px-2 py-0.5 rounded-md text-[11px] font-medium border shrink-0 ${
              isLan
                ? 'bg-[var(--status-success-bg)] text-[var(--status-success-text)] border-[var(--status-success-border)]'
                : 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
            }`}
          >
            {isLan
              ? t('proxy.lanNoAuthBadge', 'LAN No-Auth')
              : t('proxy.wanKeyAuthBadge', 'Key Auth')}
          </span>

          {/* Egress IP Badge */}
          <div
            data-testid="proxy-egress-ip-badge"
            className="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-mono tabular-nums border bg-[var(--bg-surface-sub)] border-[var(--border-subtle)] text-[var(--text-secondary)] shrink-0"
          >
            <span className="font-sans text-[var(--text-muted)]">
              {t('proxy.egressIpLabel', 'Exit IP')}:
            </span>
            {isLoadingEgress ? (
              <span className="inline-flex items-center gap-1 text-[var(--text-muted)]">
                <Loader2 className="w-3 h-3 animate-spin" />
                <span className="font-sans">{t('proxy.egressIpLoading', 'Checking...')}</span>
              </span>
            ) : egressInfo?.ip ? (
              <button
                type="button"
                onClick={() => onCopy(egressInfo.ip, egressInfo.ip, 'egress-ip')}
                title={egressDisplay}
                className="inline-flex items-center gap-1 text-[var(--text-primary)] hover:text-[var(--accent-text)] cursor-pointer transition-colors"
              >
                <span>{egressDisplay}</span>
                {copiedKey === 'egress-ip' ? (
                  <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                ) : (
                  <Copy className="w-3 h-3 text-[var(--text-muted)] shrink-0" />
                )}
              </button>
            ) : (
              <span className="font-sans text-[var(--text-muted)]">
                {egressError ? t('proxy.egressIpFailed', 'Unavailable') : '--'}
              </span>
            )}
            {onRefreshEgress && (
              <button
                type="button"
                data-testid="proxy-egress-refresh-btn"
                onClick={onRefreshEgress}
                disabled={isLoadingEgress}
                title={t('proxy.egressIpRefresh', 'Refresh agent exit IP')}
                className="p-0.5 rounded hover:bg-[var(--bg-control-hover)] text-[var(--text-muted)] hover:text-[var(--text-primary)] disabled:opacity-50 cursor-pointer transition-colors"
              >
                <RefreshCw className={`w-3 h-3 ${isLoadingEgress ? 'animate-spin' : ''}`} />
              </button>
            )}
          </div>
        </div>

        {/* Endpoint & Format Switchers */}
        <div className="flex items-center flex-wrap gap-1.5">
          {!isSameAsLocal && (
            <div
              role="tablist"
              className="flex items-center gap-1 bg-[var(--bg-surface-sub)] p-0.5 rounded-lg border border-[var(--border-subtle)]"
            >
              <button
                type="button"
                role="tab"
                aria-selected={endpointMode === 'local'}
                data-testid="direct-proxy-endpoint-local"
                onClick={() => setEndpointMode('local')}
                className={`px-2 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
                  endpointMode === 'local'
                    ? 'bg-[var(--status-success-bg)] text-[var(--status-success-text)] border-[var(--status-success-border)]'
                    : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                }`}
                title={localProxyOptions.host}
              >
                {t('proxy.endpointLocal', 'Local Direct')}
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={endpointMode === 'current'}
                data-testid="direct-proxy-endpoint-current"
                onClick={() => setEndpointMode('current')}
                className={`px-2 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
                  endpointMode === 'current'
                    ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                    : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
                }`}
                title={proxyOptions.host}
              >
                {t('proxy.endpointCurrent', 'Current Host')}
              </button>
            </div>
          )}

          {/* Mode Segmented Tabs */}
          <div
            role="tablist"
            className="flex items-center flex-wrap gap-1 bg-[var(--bg-surface-sub)] p-0.5 rounded-lg border border-[var(--border-subtle)]"
          >
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'url'}
            data-testid="direct-proxy-mode-url"
            onClick={() => setMode('url')}
            className={`px-2.5 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
              mode === 'url'
                ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
            }`}
          >
            {t('proxy.directProxyTabUrl', 'Proxy URL')}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'export'}
            data-testid="direct-proxy-mode-export"
            onClick={() => setMode('export')}
            className={`px-2.5 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
              mode === 'export'
                ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
            }`}
          >
            {t('proxy.directProxyTabExport', 'Shell export')}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'curl'}
            data-testid="direct-proxy-mode-curl"
            onClick={() => setMode('curl')}
            className={`px-2.5 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
              mode === 'curl'
                ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
            }`}
          >
            {t('proxy.directProxyTabCurl', 'cURL')}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'fields'}
            data-testid="direct-proxy-mode-fields"
            onClick={() => setMode('fields')}
            className={`px-2.5 py-1 rounded-md text-[11px] font-medium border transition-colors cursor-pointer ${
              mode === 'fields'
                ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                : 'border-transparent text-[var(--text-secondary)] hover:text-[var(--text-primary)]'
            }`}
          >
            {t('proxy.directProxyTabFields', 'Client Fields')}
          </button>
          </div>
        </div>
      </div>

      {/* Mode Body */}
      {mode === 'fields' ? (
        <div className="space-y-2.5">
          <div
            data-testid="direct-proxy-fields-grid"
            className="grid grid-cols-2 lg:grid-cols-4 gap-2"
          >
            {/* Server */}
            <button
              type="button"
              onClick={() => onCopy(fields.server, fields.server, 'field-server')}
              title={fields.server}
              className="ui-card-sub px-2.5 py-2 text-left hover:border-[var(--accent-soft-border)] transition-colors cursor-pointer group min-w-0"
            >
              <div className="flex items-center justify-between text-[11px] text-[var(--text-muted)]">
                <span>{t('proxy.clientFieldServer', 'Server')}</span>
                {copiedKey === 'field-server' ? (
                  <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                ) : (
                  <Copy className="w-3 h-3 text-[var(--text-muted)] group-hover:text-[var(--accent-text)] shrink-0" />
                )}
              </div>
              <div className="mt-0.5 font-mono text-xs text-[var(--text-primary)] truncate tabular-nums">
                {fields.server || '--'}
              </div>
            </button>

            {/* Port */}
            <button
              type="button"
              onClick={() => onCopy(fields.port, fields.port, 'field-port')}
              title={fields.port}
              className="ui-card-sub px-2.5 py-2 text-left hover:border-[var(--accent-soft-border)] transition-colors cursor-pointer group min-w-0"
            >
              <div className="flex items-center justify-between text-[11px] text-[var(--text-muted)]">
                <span>{t('proxy.clientFieldPort', 'Port')}</span>
                {copiedKey === 'field-port' ? (
                  <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                ) : (
                  <Copy className="w-3 h-3 text-[var(--text-muted)] group-hover:text-[var(--accent-text)] shrink-0" />
                )}
              </div>
              <div className="mt-0.5 font-mono text-xs text-[var(--text-primary)] truncate tabular-nums">
                {fields.port}
              </div>
            </button>

            {/* Username */}
            <button
              type="button"
              onClick={() => onCopy(fields.username, fields.username, 'field-username')}
              title={fields.username}
              className="ui-card-sub px-2.5 py-2 text-left hover:border-[var(--accent-soft-border)] transition-colors cursor-pointer group min-w-0"
            >
              <div className="flex items-center justify-between text-[11px] text-[var(--text-muted)]">
                <span>{t('proxy.clientFieldUsername', 'Username')}</span>
                {copiedKey === 'field-username' ? (
                  <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                ) : (
                  <Copy className="w-3 h-3 text-[var(--text-muted)] group-hover:text-[var(--accent-text)] shrink-0" />
                )}
              </div>
              <div className="mt-0.5 font-mono text-xs text-[var(--text-primary)] truncate">
                {fields.username}
              </div>
            </button>

            {/* Password */}
            {fields.isLan ? (
              <div className="ui-card-sub px-2.5 py-2 text-left min-w-0 opacity-80">
                <div className="text-[11px] text-[var(--text-muted)]">
                  {t('proxy.clientFieldPassword', 'Password')}
                </div>
                <div className="mt-0.5 font-mono text-xs text-[var(--text-muted)] truncate">
                  {t('proxy.passwordNotRequired', 'Not required')}
                </div>
              </div>
            ) : fields.password ? (
              <button
                type="button"
                onClick={() => onCopy(fields.password, '***', 'field-password')}
                title="***"
                className="ui-card-sub px-2.5 py-2 text-left hover:border-[var(--accent-soft-border)] transition-colors cursor-pointer group min-w-0"
              >
                <div className="flex items-center justify-between text-[11px] text-[var(--text-muted)]">
                  <span>{t('proxy.clientFieldPassword', 'Password')}</span>
                  {copiedKey === 'field-password' ? (
                    <Check className="w-3 h-3 text-[var(--status-success-text)] shrink-0" />
                  ) : (
                    <Copy className="w-3 h-3 text-[var(--text-muted)] group-hover:text-[var(--accent-text)] shrink-0" />
                  )}
                </div>
                <div className="mt-0.5 font-mono text-xs text-[var(--text-primary)] truncate">
                  {fields.maskedPassword}
                </div>
              </button>
            ) : (
              <div className="ui-card-sub px-2.5 py-2 text-left min-w-0 opacity-80">
                <div className="text-[11px] text-[var(--text-muted)]">
                  {t('proxy.clientFieldPassword', 'Password')}
                </div>
                <div className="mt-0.5 font-mono text-xs text-[var(--text-muted)] truncate">
                  --
                </div>
              </div>
            )}
          </div>

          <div className="flex flex-wrap items-center justify-end gap-2">
            <button
              type="button"
              data-testid="proxy-copy-direct-proxy-btn"
              onClick={() =>
                onCopy(activeCopyTarget.text, activeCopyTarget.display, activeCopyTarget.badgeKey)
              }
              title={activeCopyTarget.display}
              className="ui-btn-primary flex items-center space-x-1.5 px-3 py-1.5 cursor-pointer"
            >
              {isPrimaryCopied ? (
                <Check className="w-3.5 h-3.5" />
              ) : (
                <Copy className="w-3.5 h-3.5" />
              )}
              <span>{t('proxy.copyDirectUrl', 'Copy URL')}</span>
            </button>

            <button
              type="button"
              data-testid="proxy-copy-proxy-btn"
              onClick={() => onCopy(fallbackCmd, fallbackCmd, 'proxy')}
              title={t(
                'proxy.cliProxyFallbackHint',
                'Local SOCKS5/HTTP CLI fallback when Hub sits behind an L7 reverse proxy without HTTP CONNECT'
              )}
              className="ui-btn-secondary flex items-center space-x-1.5 px-2.5 py-1.5 text-xs cursor-pointer"
            >
              {copiedKey === 'proxy' ? (
                <Check className="w-3.5 h-3.5 text-[var(--status-success-text)]" />
              ) : (
                <Terminal className="w-3.5 h-3.5 text-[var(--accent-text)]" />
              )}
              <span className="font-mono">{t('proxy.cliProxyFallback', 'gt proxy')}</span>
            </button>
          </div>
        </div>
      ) : (
        <div className="flex flex-col sm:flex-row items-stretch sm:items-center gap-2">
          <button
            type="button"
            data-testid="proxy-direct-url-bar"
            onClick={() =>
              onCopy(activeCopyTarget.text, activeCopyTarget.display, activeCopyTarget.badgeKey)
            }
            title={activeCopyTarget.display}
            className="flex-1 min-w-0 px-3 py-2 rounded-lg bg-[var(--bg-surface-sub)] border border-[var(--border-subtle)] hover:border-[var(--accent-soft-border)] text-left font-mono text-xs text-[var(--text-primary)] truncate transition-colors cursor-pointer"
          >
            {activeCopyTarget.display}
          </button>

          <div className="flex items-center gap-2 shrink-0">
            <button
              type="button"
              data-testid="proxy-copy-direct-proxy-btn"
              onClick={() =>
                onCopy(activeCopyTarget.text, activeCopyTarget.display, activeCopyTarget.badgeKey)
              }
              title={activeCopyTarget.display}
              className="ui-btn-primary flex items-center space-x-1.5 px-3 py-1.5 cursor-pointer"
            >
              {isPrimaryCopied ? (
                <Check className="w-3.5 h-3.5" />
              ) : (
                <Copy className="w-3.5 h-3.5" />
              )}
              <span>{primaryButtonLabel}</span>
            </button>

            <button
              type="button"
              data-testid="proxy-copy-proxy-btn"
              onClick={() => onCopy(fallbackCmd, fallbackCmd, 'proxy')}
              title={t(
                'proxy.cliProxyFallbackHint',
                'Local SOCKS5/HTTP CLI fallback when Hub sits behind an L7 reverse proxy without HTTP CONNECT'
              )}
              className="ui-btn-secondary flex items-center space-x-1.5 px-2.5 py-1.5 text-xs cursor-pointer"
            >
              {copiedKey === 'proxy' ? (
                <Check className="w-3.5 h-3.5 text-[var(--status-success-text)]" />
              ) : (
                <Terminal className="w-3.5 h-3.5 text-[var(--accent-text)]" />
              )}
              <span className="font-mono">{t('proxy.cliProxyFallback', 'gt proxy')}</span>
            </button>
          </div>
        </div>
      )}
    </section>
  );
};

export default DirectProxyHeroCard;
