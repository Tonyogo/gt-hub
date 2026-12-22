import React, { useState, useEffect, useRef, useCallback, useImperativeHandle } from 'react';
import { Server, Gauge } from 'lucide-react';
import { useTranslation } from '../../i18n/LanguageContext';
import { apiFetch, getStoredAdminKey } from '../../utils/apiClient';
import { TerminalEmptyState } from './components/TerminalEmptyState';
import { ToastPortal } from '../ui/ToastPortal';
import { DirectProxyHeroCard } from './proxy/DirectProxyHeroCard';
import { ListeningPortsPanel } from './proxy/ListeningPortsPanel';
import { TunnelDiagnosticsPanel } from './proxy/TunnelDiagnosticsPanel';

export interface ListeningPortInfo {
  port: number;
  address: string;
  pid?: number;
  process?: string;
}

export interface TerminalProxyHandle {
  refresh: () => void;
}

export interface TerminalProxyViewProps {
  adminKey?: string;
  activeHostId?: string;
  activeHostName?: string;
  hubPort?: number;
  isConnected?: boolean;
  onRequestAddNode?: () => void;
  isActive?: boolean;
}

export interface AgentEgressInfo {
  ip: string;
  loc?: string;
  colo?: string;
  source?: string;
  checkedAt?: number;
}

export interface TargetProbeResult {
  url: string;
  ok: boolean;
  statusCode?: number;
  latencyMs: number;
  error?: string;
}

export const TerminalProxyView = React.forwardRef<TerminalProxyHandle, TerminalProxyViewProps>(
  ({ adminKey, activeHostId, activeHostName, hubPort, isConnected = true, onRequestAddNode, isActive = false }, ref) => {
    const { t } = useTranslation();

    const [mobileSection, setMobileSection] = useState<'ports' | 'diagnostics'>('ports');
    const [listeningPorts, setListeningPorts] = useState<ListeningPortInfo[]>([]);
    const [isLoadingPorts, setIsLoadingPorts] = useState<boolean>(false);
    const [egressInfo, setEgressInfo] = useState<AgentEgressInfo | null>(null);
    const [isLoadingEgress, setIsLoadingEgress] = useState<boolean>(false);
    const [egressError, setEgressError] = useState<boolean>(false);

    const [copiedKey, setCopiedKey] = useState<string | null>(null);
    const [toastMessage, setToastMessage] = useState<{ text: string; type: 'error' | 'success' } | null>(null);

    const toastTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
    const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

    const showToast = useCallback((text: string, type: 'error' | 'success' = 'success') => {
      if (toastTimerRef.current) {
        clearTimeout(toastTimerRef.current);
      }
      setToastMessage({ text, type });
      toastTimerRef.current = setTimeout(() => {
        setToastMessage(null);
        toastTimerRef.current = null;
      }, 2600);
    }, []);

    useEffect(() => {
      return () => {
        if (toastTimerRef.current) clearTimeout(toastTimerRef.current);
        if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      };
    }, []);

    const copyToClipboard = useCallback(
      async (text: string, displayLabel: string, badgeKey: string) => {
        try {
          if (typeof navigator === 'undefined' || !navigator.clipboard || typeof navigator.clipboard.writeText !== 'function') {
            throw new Error('Clipboard API unavailable');
          }
          await navigator.clipboard.writeText(text);
          if (copyTimerRef.current) {
            clearTimeout(copyTimerRef.current);
          }
          setCopiedKey(badgeKey);
          copyTimerRef.current = setTimeout(() => {
            setCopiedKey(null);
            copyTimerRef.current = null;
          }, 2000);
          showToast(`${t('proxy.copied', 'Copied to clipboard')}: ${displayLabel}`, 'success');
        } catch {
          showToast(t('proxy.copyFailed', 'Copy failed; check clipboard permissions'), 'error');
        }
      },
      [showToast, t]
    );

    const getHeaders = useCallback(() => {
      const headers: Record<string, string> = {
        'Content-Type': 'application/json',
      };
      const key = adminKey || getStoredAdminKey();
      if (key) {
        headers['x-admin-key'] = key;
      }
      return headers;
    }, [adminKey]);

    const activeHostIdRef = useRef<string | undefined>(activeHostId);
    activeHostIdRef.current = activeHostId;

    const fetchListeningPorts = useCallback(
      async (silent = false) => {
        if (!activeHostId || !isConnected) {
          setListeningPorts([]);
          return;
        }

        const requestHostId = activeHostId;
        if (!silent) {
          setIsLoadingPorts(true);
        }

        try {
          const res = await apiFetch(`/api/proxy/${encodeURIComponent(requestHostId)}/ports`, {
            headers: getHeaders(),
          });
          if (activeHostIdRef.current !== requestHostId) return;

          if (res.ok) {
            const data = await res.json();
            if (activeHostIdRef.current !== requestHostId) return;
            if (Array.isArray(data.ports)) {
              setListeningPorts(data.ports);
            } else {
              setListeningPorts([]);
            }
          } else {
            setListeningPorts([]);
          }
        } catch (err: any) {
          if (activeHostIdRef.current !== requestHostId) return;
          if (!silent) {
            showToast(err.message || t('proxy.scanFailed', 'Failed to scan listening ports'), 'error');
          }
        } finally {
          if (activeHostIdRef.current === requestHostId && !silent) {
            setIsLoadingPorts(false);
          }
        }
      },
      [activeHostId, isConnected, getHeaders, showToast, t]
    );

    const fetchEgressIp = useCallback(
      async (refresh = false) => {
        if (!activeHostId || !isConnected) {
          setEgressInfo(null);
          setEgressError(false);
          return;
        }
        const requestHostId = activeHostId;
        setIsLoadingEgress(true);
        setEgressError(false);
        try {
          const qs = refresh ? '?refresh=1' : '';
          const res = await apiFetch(`/api/proxy/${encodeURIComponent(requestHostId)}/egress${qs}`, {
            headers: getHeaders(),
          });
          if (activeHostIdRef.current !== requestHostId) return;
          if (res.ok) {
            const data = await res.json();
            if (activeHostIdRef.current !== requestHostId) return;
            if (data && typeof data.ip === 'string' && data.ip) {
              setEgressInfo({
                ip: data.ip,
                loc: data.loc,
                colo: data.colo,
                source: data.source,
                checkedAt: data.checkedAt,
              });
              setEgressError(false);
              return;
            }
          }
          setEgressInfo(null);
          setEgressError(true);
        } catch {
          if (activeHostIdRef.current !== requestHostId) return;
          setEgressInfo(null);
          setEgressError(true);
        } finally {
          if (activeHostIdRef.current === requestHostId) {
            setIsLoadingEgress(false);
          }
        }
      },
      [activeHostId, isConnected, getHeaders]
    );

    useImperativeHandle(
      ref,
      () => ({
        refresh: () => {
          fetchListeningPorts(false);
          fetchEgressIp(true);
        },
      }),
      [fetchListeningPorts, fetchEgressIp]
    );

    useEffect(() => {
      setListeningPorts([]);
      setIsLoadingPorts(false);
      setEgressInfo(null);
      setIsLoadingEgress(false);
      setEgressError(false);
    }, [activeHostId]);

    useEffect(() => {
      if (isActive && activeHostId && isConnected) {
        fetchListeningPorts(false);
        fetchEgressIp(false);
      }
    }, [isActive, activeHostId, isConnected, fetchListeningPorts, fetchEgressIp]);

    if (!activeHostId || !isConnected) {
      return (
        <div className="relative w-full h-full flex items-center justify-center bg-[var(--bg-canvas)]">
          <TerminalEmptyState visible={true} onRequestAddNode={onRequestAddNode} t={t} />
        </div>
      );
    }

    const proxyIdentifier = (activeHostName || '').trim() || activeHostId;
    const browserHost = typeof window !== 'undefined' ? window.location.host : 'localhost:8000';
    const browserHostname = typeof window !== 'undefined' ? window.location.hostname : 'localhost';
    const browserProtocol = typeof window !== 'undefined' ? window.location.protocol : 'http:';
    const effectiveHubPort =
      typeof hubPort === 'number' && Number.isInteger(hubPort) && hubPort > 0
        ? hubPort
        : 8000;

    const proxyOptions = {
      hostId: proxyIdentifier,
      host: browserHost,
      hostname: browserHostname,
      protocol: browserProtocol,
      adminKey: adminKey || getStoredAdminKey() || undefined,
    };

    const localProxyOptions = {
      hostId: proxyIdentifier,
      host: `127.0.0.1:${effectiveHubPort}`,
      hostname: '127.0.0.1',
      protocol: 'http:',
    };

    return (
      <div className="flex-1 min-h-0 flex flex-col bg-[var(--bg-canvas)] text-[var(--text-primary)] overflow-y-auto lg:overflow-hidden relative">
        <ToastPortal
          toasts={toastMessage ? [{ id: 'proxy-toast', message: toastMessage.text, type: toastMessage.type }] : []}
          onDismiss={() => setToastMessage(null)}
          position="top-right"
        />

        <div className="flex-1 min-h-0 flex flex-col gap-3 p-3 sm:p-4 lg:overflow-hidden">
          {/* Top Full-Width Hero Card */}
          <DirectProxyHeroCard
            hostId={proxyIdentifier}
            proxyOptions={proxyOptions}
            localProxyOptions={localProxyOptions}
            egressInfo={egressInfo}
            isLoadingEgress={isLoadingEgress}
            egressError={egressError}
            onRefreshEgress={() => fetchEgressIp(true)}
            copiedKey={copiedKey}
            onCopy={copyToClipboard}
          />

          {/* Mobile-only Section Switcher (Hidden on Desktop lg+) */}
          <div className="lg:hidden grid grid-cols-2 gap-2 shrink-0">
            <button
              type="button"
              data-testid="mobile-tab-ports"
              onClick={() => setMobileSection('ports')}
              className={`flex items-center justify-center space-x-1.5 py-1.5 px-2.5 rounded-lg text-xs font-medium border transition-colors cursor-pointer ${
                mobileSection === 'ports'
                  ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                  : 'bg-[var(--bg-surface)] text-[var(--text-secondary)] border-[var(--border-subtle)] hover:text-[var(--text-primary)]'
              }`}
            >
              <Server className="w-3.5 h-3.5 shrink-0" />
              <span className="truncate">{t('proxy.mobileTabPorts', 'Listening Ports')}</span>
            </button>

            <button
              type="button"
              data-testid="mobile-tab-diagnostics"
              onClick={() => setMobileSection('diagnostics')}
              className={`flex items-center justify-center space-x-1.5 py-1.5 px-2.5 rounded-lg text-xs font-medium border transition-colors cursor-pointer ${
                mobileSection === 'diagnostics'
                  ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)]'
                  : 'bg-[var(--bg-surface)] text-[var(--text-secondary)] border-[var(--border-subtle)] hover:text-[var(--text-primary)]'
              }`}
            >
              <Gauge className="w-3.5 h-3.5 shrink-0" />
              <span className="truncate">{t('proxy.mobileTabDiagnostics', 'Speedtest & Probe')}</span>
            </button>
          </div>

          {/* Bottom Asymmetric 7:5 Dual-Column Workbench */}
          <div className="flex-1 min-h-0 grid grid-cols-1 lg:grid-cols-12 gap-3 lg:overflow-hidden">
            {/* Left 7 cols: Searchable Listening Ports & Forwarding */}
            <div
              className={`lg:col-span-7 min-h-0 flex-col lg:overflow-hidden ${
                mobileSection === 'ports' ? 'flex' : 'hidden lg:flex'
              }`}
            >
              <ListeningPortsPanel
                hostId={activeHostId}
                ports={listeningPorts}
                isLoading={isLoadingPorts}
                copiedKey={copiedKey}
                onRefresh={() => fetchListeningPorts(false)}
                onCopy={copyToClipboard}
              />
            </div>

            {/* Right 5 cols: Tunnel Diagnostics (Speedtest + Outbound Probe) */}
            <div
              className={`lg:col-span-5 min-h-0 flex-col lg:overflow-y-auto lg:pr-0.5 ${
                mobileSection === 'diagnostics' ? 'flex' : 'hidden lg:flex'
              }`}
            >
              <TunnelDiagnosticsPanel
                hostId={activeHostId}
                getHeaders={getHeaders}
                copiedKey={copiedKey}
                onCopy={copyToClipboard}
                onToast={showToast}
              />
            </div>
          </div>
        </div>
      </div>
    );
  }
);

TerminalProxyView.displayName = 'TerminalProxyView';
export default TerminalProxyView;
