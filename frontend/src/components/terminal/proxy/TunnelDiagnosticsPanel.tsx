import React, { useState, useEffect, useRef, useCallback } from 'react';
import {
  Gauge,
  Copy,
  Check,
  Loader2,
  Activity,
  Zap,
  ArrowDown,
  ArrowUp,
  Globe,
  RefreshCw,
  CheckCircle2,
  XCircle,
} from 'lucide-react';
import { useTranslation } from '../../../i18n/LanguageContext';
import { apiFetch } from '../../../utils/apiClient';
import type { TargetProbeResult } from '../TerminalProxyView';

export interface TunnelDiagnosticsPanelProps {
  hostId: string;
  getHeaders: () => Record<string, string>;
  copiedKey: string | null;
  onCopy: (text: string, displayLabel: string, badgeKey: string) => void;
  onToast: (text: string, type?: 'error' | 'success') => void;
}

export const TunnelDiagnosticsPanel: React.FC<TunnelDiagnosticsPanelProps> = ({
  hostId,
  getHeaders,
  copiedKey,
  onCopy,
  onToast,
}) => {
  const { t, language } = useTranslation();
  const isZh = language === 'zh';

  const activeHostIdRef = useRef<string>(hostId);
  activeHostIdRef.current = hostId;

  const [speedtestSizeMb, setSpeedtestSizeMb] = useState<number>(1);
  const [isRunningSpeedtest, setIsRunningSpeedtest] = useState<boolean>(false);
  const [speedtestPhase, setSpeedtestPhase] = useState<'idle' | 'ping' | 'download' | 'upload' | 'done'>('idle');
  const [dlProgress, setDlProgress] = useState<number>(0);
  const [dlCurrentMbps, setDlCurrentMbps] = useState<number>(0);
  const [ulProgress, setUlProgress] = useState<number>(0);
  const [ulCurrentMbps, setUlCurrentMbps] = useState<number>(0);
  const [latencyMetrics, setLatencyMetrics] = useState<{
    avgTotalRttMs: number;
    avgHubAgentRttMs: number;
    avgClientHubRttMs: number;
    minRttMs: number;
    maxRttMs: number;
    jitterMs: number;
    samples: number;
  } | null>(null);
  const [downloadMetrics, setDownloadMetrics] = useState<{
    mbps: number;
    mbPerSec: number;
    bytes: number;
    durationMs: number;
  } | null>(null);
  const [uploadMetrics, setUploadMetrics] = useState<{
    mbps: number;
    mbPerSec: number;
    bytes: number;
    durationMs: number;
  } | null>(null);

  const [probeResults, setProbeResults] = useState<TargetProbeResult[]>([]);
  const [isProbing, setIsProbing] = useState<boolean>(false);
  const [customProbeUrl, setCustomProbeUrl] = useState<string>('');

  const speedtestAbortRef = useRef<AbortController | null>(null);
  const probeAbortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    speedtestAbortRef.current?.abort();
    speedtestAbortRef.current = null;
    probeAbortRef.current?.abort();
    probeAbortRef.current = null;

    setIsRunningSpeedtest(false);
    setSpeedtestPhase('idle');
    setIsProbing(false);
    setLatencyMetrics(null);
    setDownloadMetrics(null);
    setUploadMetrics(null);
    setDlProgress(0);
    setUlProgress(0);
    setDlCurrentMbps(0);
    setUlCurrentMbps(0);
    setProbeResults([]);
    setCustomProbeUrl('');

    return () => {
      speedtestAbortRef.current?.abort();
      speedtestAbortRef.current = null;
      probeAbortRef.current?.abort();
      probeAbortRef.current = null;
    };
  }, [hostId]);

  const handleCopySpeedtest = () => {
    const cmd = `gt speedtest ${hostId} --size ${speedtestSizeMb}`;
    onCopy(cmd, cmd, 'speedtest');
  };

  const handleProbeTargets = useCallback(
    async (customUrl?: string) => {
      const requestHostId = activeHostIdRef.current;
      if (!requestHostId) return;

      probeAbortRef.current?.abort();
      const controller = new AbortController();
      probeAbortRef.current = controller;

      setIsProbing(true);
      try {
        const targetToTest = customUrl?.trim() || customProbeUrl.trim();
        const targets = targetToTest ? [targetToTest] : undefined;
        const res = await apiFetch(`/api/proxy/${encodeURIComponent(requestHostId)}/speedtest/probe`, {
          method: 'POST',
          headers: getHeaders(),
          body: JSON.stringify({ targets, timeoutMs: 8000 }),
          signal: controller.signal,
        });
        if (activeHostIdRef.current !== requestHostId || controller.signal.aborted) return;

        if (res.ok) {
          const data = await res.json();
          if (activeHostIdRef.current !== requestHostId || controller.signal.aborted) return;
          if (Array.isArray(data.results)) {
            if (targets) {
              setProbeResults((prev) => {
                const map = new Map(prev.map((p) => [p.url, p]));
                for (const r of data.results) {
                  map.set(r.url, r);
                }
                return Array.from(map.values());
              });
              setCustomProbeUrl('');
            } else {
              setProbeResults(data.results);
            }
          }
        } else {
          const err = await res.json().catch(() => ({}));
          if (activeHostIdRef.current !== requestHostId || controller.signal.aborted) return;
          onToast(err.error || 'Probe failed', 'error');
        }
      } catch (err: any) {
        if (activeHostIdRef.current !== requestHostId || controller.signal.aborted) return;
        onToast(err.message || 'Probe failed', 'error');
      } finally {
        if (activeHostIdRef.current === requestHostId && probeAbortRef.current === controller) {
          probeAbortRef.current = null;
          setIsProbing(false);
        }
      }
    },
    [customProbeUrl, getHeaders, onToast]
  );

  const handleStartSpeedtest = async () => {
    const requestHostId = activeHostIdRef.current;
    if (!requestHostId) return;

    if (isRunningSpeedtest) {
      speedtestAbortRef.current?.abort();
      speedtestAbortRef.current = null;
      setIsRunningSpeedtest(false);
      setSpeedtestPhase('idle');
      return;
    }

    const controller = new AbortController();
    speedtestAbortRef.current = controller;
    setIsRunningSpeedtest(true);
    setSpeedtestPhase('ping');
    setLatencyMetrics(null);
    setDownloadMetrics(null);
    setUploadMetrics(null);
    setDlProgress(0);
    setUlProgress(0);
    setDlCurrentMbps(0);
    setUlCurrentMbps(0);

    try {
      // Phase 1: Ping (5 samples)
      const totalSamples: number[] = [];
      const hubAgentSamples: number[] = [];
      const clientHubSamples: number[] = [];

      for (let i = 0; i < 5; i++) {
        if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;
        const start = performance.now();
        const res = await apiFetch(`/api/proxy/${encodeURIComponent(requestHostId)}/speedtest/ping`, {
          headers: getHeaders(),
          signal: controller.signal,
        });
        const totalRtt = Math.max(0.01, performance.now() - start);
        if (!res.ok) {
          throw new Error(`Ping failed (${res.status})`);
        }
        const data = await res.json();
        if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;
        const hubAgentRtt = typeof data.hubAgentRttMs === 'number' ? data.hubAgentRttMs : 0;
        const clientHubRtt = Math.max(0, totalRtt - hubAgentRtt);
        totalSamples.push(totalRtt);
        hubAgentSamples.push(hubAgentRtt);
        clientHubSamples.push(clientHubRtt);
      }

      if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;

      let jitterSum = 0;
      for (let j = 1; j < totalSamples.length; j++) {
        jitterSum += Math.abs(totalSamples[j] - totalSamples[j - 1]);
      }
      const jitterMs = totalSamples.length > 1 ? jitterSum / (totalSamples.length - 1) : 0;
      setLatencyMetrics({
        avgTotalRttMs: Number((totalSamples.reduce((a, b) => a + b, 0) / totalSamples.length).toFixed(2)),
        avgHubAgentRttMs: Number((hubAgentSamples.reduce((a, b) => a + b, 0) / hubAgentSamples.length).toFixed(2)),
        avgClientHubRttMs: Number((clientHubSamples.reduce((a, b) => a + b, 0) / clientHubSamples.length).toFixed(2)),
        minRttMs: Number(Math.min(...totalSamples).toFixed(2)),
        maxRttMs: Number(Math.max(...totalSamples).toFixed(2)),
        jitterMs: Number(jitterMs.toFixed(2)),
        samples: totalSamples.length,
      });

      // Phase 2: Download (streaming with reader.cancel() on abort)
      if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;
      setSpeedtestPhase('download');
      const sizeBytes = speedtestSizeMb * 1024 * 1024;
      const dlStart = performance.now();
      const dlRes = await fetch(`/api/proxy/${encodeURIComponent(requestHostId)}/speedtest/download?bytes=${sizeBytes}`, {
        headers: getHeaders(),
        signal: controller.signal,
      });
      if (!dlRes.ok || !dlRes.body) {
        throw new Error(`Download failed (${dlRes.status})`);
      }

      const reader = dlRes.body.getReader();
      const onAbortReader = () => {
        reader.cancel().catch(() => {});
      };
      controller.signal.addEventListener('abort', onAbortReader, { once: true });

      let received = 0;
      let lastDlUiUpdateAt = 0;
      try {
        while (true) {
          if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) break;
          const { done, value } = await reader.read();
          if (done) break;
          received += value?.length || 0;
          const now = performance.now();
          if (now - lastDlUiUpdateAt >= 100) {
            if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) break;
            lastDlUiUpdateAt = now;
            const elapsedSec = Math.max(0.001, (now - dlStart) / 1000);
            const mbps = (received * 8) / (elapsedSec * 1_000_000);
            setDlProgress(Math.min(100, Math.round((received / sizeBytes) * 100)));
            setDlCurrentMbps(Number(mbps.toFixed(2)));
          }
        }
      } finally {
        controller.signal.removeEventListener('abort', onAbortReader);
      }

      if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;

      const dlDurationMs = Math.max(1, performance.now() - dlStart);
      const dlSec = dlDurationMs / 1000;
      const finalDlMbps = Number(((received * 8) / (dlSec * 1_000_000)).toFixed(2));
      setDlProgress(100);
      setDlCurrentMbps(finalDlMbps);
      setDownloadMetrics({
        bytes: received,
        durationMs: Math.round(dlDurationMs),
        mbps: finalDlMbps,
        mbPerSec: Number((received / (dlSec * 1024 * 1024)).toFixed(2)),
      });

      // Phase 3: Upload (Concurrent worker pool over <= 512KiB batches)
      if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;
      setSpeedtestPhase('upload');

      const seedChunk = new Uint8Array(32 * 1024);
      if (typeof window !== 'undefined' && window.crypto) {
        window.crypto.getRandomValues(seedChunk);
      }
      const batchMaxBytes = Math.min(512 * 1024, sizeBytes);
      const batchBuf = new Uint8Array(batchMaxBytes);
      for (let offset = 0; offset < batchMaxBytes; offset += seedChunk.byteLength) {
        const copyLen = Math.min(seedChunk.byteLength, batchMaxBytes - offset);
        batchBuf.set(seedChunk.subarray(0, copyLen), offset);
      }

      const ulController = new AbortController();
      const onOuterAbort = () => ulController.abort();
      controller.signal.addEventListener('abort', onOuterAbort, { once: true });

      let nextOffset = 0;
      let uploaded = 0;
      let lastUlUiUpdateAt = 0;
      const ulStart = performance.now();
      const workerCount = Math.min(4, Math.max(1, Math.ceil(sizeBytes / batchMaxBytes)));

      const uploadWorker = async () => {
        while (!ulController.signal.aborted && !controller.signal.aborted && activeHostIdRef.current === requestHostId) {
          const startOffset = nextOffset;
          if (startOffset >= sizeBytes) return;
          const currentBatchSize = Math.min(batchMaxBytes, sizeBytes - startOffset);
          nextOffset += currentBatchSize;

          const payloadSlice =
            currentBatchSize === batchMaxBytes ? batchBuf : batchBuf.subarray(0, currentBatchSize);
          const ulRes = await fetch(`/api/proxy/${encodeURIComponent(requestHostId)}/speedtest/upload`, {
            method: 'POST',
            headers: {
              ...getHeaders(),
              'Content-Type': 'application/octet-stream',
            },
            body: new Blob([payloadSlice]),
            signal: ulController.signal,
          });
          if (!ulRes.ok) {
            ulController.abort();
            throw new Error(`Upload failed (${ulRes.status})`);
          }
          if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;

          uploaded += currentBatchSize;
          const now = performance.now();
          if (now - lastUlUiUpdateAt >= 100 || uploaded >= sizeBytes) {
            lastUlUiUpdateAt = now;
            const elapsedSec = Math.max(0.001, (now - ulStart) / 1000);
            const mbps = (uploaded * 8) / (elapsedSec * 1_000_000);
            setUlProgress(Math.min(100, Math.round((uploaded / sizeBytes) * 100)));
            setUlCurrentMbps(Number(mbps.toFixed(2)));
          }
        }
      };

      try {
        await Promise.all(Array.from({ length: workerCount }, () => uploadWorker()));
      } finally {
        controller.signal.removeEventListener('abort', onOuterAbort);
      }

      if (controller.signal.aborted || activeHostIdRef.current !== requestHostId) return;

      const ulDurationMs = Math.max(1, performance.now() - ulStart);
      const ulSec = ulDurationMs / 1000;
      setUploadMetrics({
        bytes: uploaded,
        durationMs: Math.round(ulDurationMs),
        mbps: Number(((uploaded * 8) / (ulSec * 1_000_000)).toFixed(2)),
        mbPerSec: Number((uploaded / (ulSec * 1024 * 1024)).toFixed(2)),
      });

      setSpeedtestPhase('done');

      if (probeResults.length === 0) {
        handleProbeTargets();
      }
    } catch (err: any) {
      if (!controller.signal.aborted && activeHostIdRef.current === requestHostId) {
        onToast(err.message || 'Speedtest benchmark failed', 'error');
      }
    } finally {
      if (activeHostIdRef.current === requestHostId && speedtestAbortRef.current === controller) {
        speedtestAbortRef.current = null;
        setIsRunningSpeedtest(false);
      }
    }
  };

  return (
    <div className="flex flex-col space-y-3 min-h-0">
      {/* Speedtest Header & Controls */}
      <div className="ui-card p-3 flex flex-col space-y-2.5 shrink-0">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center space-x-1.5 text-xs font-semibold text-[var(--text-primary)]">
            <Gauge className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
            <span>{t('proxy.speedtestMode', 'Tunnel Speedtest')}</span>
          </div>
          <button
            type="button"
            onClick={handleCopySpeedtest}
            className="ui-btn-secondary flex items-center space-x-1 px-2 py-0.5 text-[11px] font-mono cursor-pointer"
            title="Copy gt speedtest CLI command"
          >
            {copiedKey === 'speedtest' ? (
              <Check className="w-3 h-3 text-[var(--status-success-text)]" />
            ) : (
              <Copy className="w-3 h-3 text-[var(--accent-text)]" />
            )}
            <span>gt speedtest</span>
          </button>
        </div>

        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center space-x-2">
            <span className="text-[11px] text-[var(--text-secondary)]">
              {t('proxy.payloadSize', 'Payload Size')}:
            </span>
            <select
              data-testid="speedtest-size-select"
              value={speedtestSizeMb}
              onChange={(e) => setSpeedtestSizeMb(parseInt(e.target.value, 10))}
              disabled={isRunningSpeedtest}
              className="ui-input px-2 py-1 font-mono tabular-nums disabled:opacity-50"
            >
              <option value={1}>1 MB</option>
              <option value={4}>4 MB</option>
              <option value={16}>16 MB</option>
              <option value={32}>32 MB</option>
              <option value={64}>64 MB</option>
            </select>
          </div>

          <button
            type="button"
            data-testid="speedtest-start-btn"
            onClick={handleStartSpeedtest}
            className={
              isRunningSpeedtest
                ? 'ui-btn-danger flex items-center space-x-1.5 px-3.5 py-1.5 cursor-pointer'
                : 'ui-btn-primary flex items-center space-x-1.5 px-3.5 py-1.5 cursor-pointer'
            }
          >
            {isRunningSpeedtest ? (
              <>
                <Loader2 className="w-3.5 h-3.5 animate-spin" />
                <span>
                  {t('proxy.stopSpeedtest', 'Stop')} ({speedtestPhase})
                </span>
              </>
            ) : (
              <>
                <Gauge className="w-3.5 h-3.5" />
                <span>{t('proxy.startSpeedtest', 'Start Speedtest')}</span>
              </>
            )}
          </button>
        </div>
      </div>

      {/* 2x2 Compact Metric Cards */}
      <div className="grid grid-cols-2 gap-2.5 shrink-0">
        {/* Card 1: Total RTT */}
        <div className="ui-card-sub p-2.5 sm:p-3 flex flex-col justify-between space-y-1.5">
          <div className="flex items-center justify-between text-[var(--text-secondary)] text-[11px]">
            <span className="font-medium truncate">{t('proxy.totalRtt', 'Total RTT')}</span>
            <Activity className="w-3.5 h-3.5 text-[var(--status-info-text)] shrink-0" />
          </div>
          <div>
            <div className="text-lg sm:text-xl font-bold font-mono tabular-nums text-[var(--text-primary)]">
              {latencyMetrics ? `${latencyMetrics.avgTotalRttMs} ms` : '--'}
            </div>
            <div className="text-[11px] text-[var(--text-muted)] font-mono tabular-nums mt-0.5 leading-tight">
              {latencyMetrics ? (
                <>
                  <div>Browser↔Hub: {latencyMetrics.avgClientHubRttMs}ms</div>
                  <div>Hub↔Agent: {latencyMetrics.avgHubAgentRttMs}ms</div>
                </>
              ) : (
                <span>Browser↔Hub / Hub↔Agent</span>
              )}
            </div>
          </div>
        </div>

        {/* Card 2: Jitter */}
        <div className="ui-card-sub p-2.5 sm:p-3 flex flex-col justify-between space-y-1.5">
          <div className="flex items-center justify-between text-[var(--text-secondary)] text-[11px]">
            <span className="font-medium truncate">{t('proxy.jitter', 'Network Jitter')}</span>
            <Zap className="w-3.5 h-3.5 text-[var(--status-warning-text)] shrink-0" />
          </div>
          <div>
            <div className="text-lg sm:text-xl font-bold font-mono tabular-nums text-[var(--text-primary)]">
              {latencyMetrics ? `±${latencyMetrics.jitterMs} ms` : '--'}
            </div>
            <div className="text-[11px] text-[var(--text-muted)] font-mono tabular-nums mt-0.5 leading-tight">
              {latencyMetrics ? (
                <>
                  <div>Min: {latencyMetrics.minRttMs}ms</div>
                  <div>Max: {latencyMetrics.maxRttMs}ms</div>
                </>
              ) : (
                <span>Min: -- / Max: --</span>
              )}
            </div>
          </div>
        </div>

        {/* Card 3: Download Speed */}
        <div className="ui-card-sub p-2.5 sm:p-3 flex flex-col justify-between space-y-1.5">
          <div className="flex items-center justify-between text-[var(--text-secondary)] text-[11px]">
            <span className="font-medium truncate">{t('proxy.downloadSpeed', 'Download')}</span>
            <ArrowDown className="w-3.5 h-3.5 text-[var(--status-success-text)] shrink-0" />
          </div>
          <div>
            <div className="text-lg sm:text-xl font-bold font-mono tabular-nums text-[var(--status-success-text)]">
              {downloadMetrics
                ? `${downloadMetrics.mbps} Mbps`
                : dlCurrentMbps > 0
                ? `${dlCurrentMbps} Mbps`
                : '--'}
            </div>
            <div className="text-[11px] text-[var(--text-muted)] font-mono tabular-nums mt-0.5 truncate">
              {downloadMetrics ? `${downloadMetrics.mbPerSec} MB/s` : '-- MB/s'}
            </div>
            <div className="w-full bg-[var(--bg-surface)] h-1 rounded-full overflow-hidden mt-1.5">
              <div
                className="bg-[var(--status-success-text)] h-full transition-all duration-150"
                style={{ width: `${dlProgress}%` }}
              />
            </div>
          </div>
        </div>

        {/* Card 4: Upload Speed */}
        <div className="ui-card-sub p-2.5 sm:p-3 flex flex-col justify-between space-y-1.5">
          <div className="flex items-center justify-between text-[var(--text-secondary)] text-[11px]">
            <span className="font-medium truncate">{t('proxy.uploadSpeed', 'Upload')}</span>
            <ArrowUp className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
          </div>
          <div>
            <div className="text-lg sm:text-xl font-bold font-mono tabular-nums text-[var(--accent-text)]">
              {uploadMetrics
                ? `${uploadMetrics.mbps} Mbps`
                : ulCurrentMbps > 0
                ? `${ulCurrentMbps} Mbps`
                : '--'}
            </div>
            <div className="text-[11px] text-[var(--text-muted)] font-mono tabular-nums mt-0.5 truncate">
              {uploadMetrics ? `${uploadMetrics.mbPerSec} MB/s` : '-- MB/s'}
            </div>
            <div className="w-full bg-[var(--bg-surface)] h-1 rounded-full overflow-hidden mt-1.5">
              <div
                className="bg-[var(--accent-primary)] h-full transition-all duration-150"
                style={{ width: `${ulProgress}%` }}
              />
            </div>
          </div>
        </div>
      </div>

      {/* Outbound Target Connectivity Probes */}
      <div className="ui-card p-3 flex flex-col space-y-2.5 shrink-0">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center space-x-1.5 text-xs font-semibold text-[var(--text-primary)]">
            <Globe className="w-3.5 h-3.5 text-[var(--accent-text)] shrink-0" />
            <span className="truncate">
              {t('proxy.outboundProbe', 'Outbound Connectivity Probes')}
            </span>
          </div>
          <button
            type="button"
            data-testid="speedtest-probe-btn"
            onClick={() => handleProbeTargets()}
            disabled={isProbing}
            className="ui-btn-secondary flex items-center space-x-1 px-2.5 py-1 text-[11px] cursor-pointer shrink-0 disabled:opacity-50"
          >
            {isProbing ? (
              <Loader2 className="w-3 h-3 animate-spin text-[var(--accent-primary)]" />
            ) : (
              <RefreshCw className="w-3 h-3" />
            )}
            <span>
              {isProbing
                ? t('proxy.probing', 'Probing...')
                : t('proxy.probeNow', 'Probe Targets')}
            </span>
          </button>
        </div>

        <div className="flex items-center space-x-1.5">
          <input
            type="text"
            data-testid="speedtest-custom-probe-input"
            value={customProbeUrl}
            onChange={(e) => setCustomProbeUrl(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && customProbeUrl.trim()) {
                handleProbeTargets(customProbeUrl.trim());
              }
            }}
            placeholder={t('proxy.customTargetPlaceholder', 'Enter custom target URL (e.g. https://example.com)')}
            className="ui-input flex-1 min-w-0 px-2.5 py-1 font-mono"
          />
          <button
            type="button"
            onClick={() => handleProbeTargets(customProbeUrl.trim())}
            disabled={isProbing || !customProbeUrl.trim()}
            className="ui-btn-primary px-2.5 py-1 cursor-pointer shrink-0"
          >
            {isZh ? '探测' : 'Probe'}
          </button>
        </div>

        <div className="space-y-1.5">
          {probeResults.length === 0 ? (
            <div className="text-[11px] text-[var(--text-muted)] py-2 text-center font-mono">
              {isProbing
                ? isZh
                  ? '正在从 Agent 节点探测目标...'
                  : 'Probing outbound targets from agent...'
                : isZh
                ? '点击“探测目标”测试 Agent 到常用公网地址的延迟'
                : 'Click "Probe Targets" to test Agent reachability & latency'}
            </div>
          ) : (
            probeResults.map((probe) => (
              <div
                key={probe.url}
                className="flex items-center justify-between px-2.5 py-1.5 rounded-lg bg-[var(--bg-surface-sub)] border border-[var(--border-subtle)] text-xs font-mono"
              >
                <div className="flex items-center space-x-2 truncate pr-2">
                  {probe.ok ? (
                    <CheckCircle2 className="w-3.5 h-3.5 text-[var(--status-success-text)] shrink-0" />
                  ) : (
                    <XCircle className="w-3.5 h-3.5 text-[var(--status-danger-text)] shrink-0" />
                  )}
                  <span className="text-[var(--text-secondary)] truncate text-[11px]">
                    {probe.url}
                  </span>
                </div>

                <div className="flex items-center space-x-2 shrink-0">
                  <span
                    className={`px-1.5 py-0.5 text-[11px] font-semibold font-mono tabular-nums ${
                      probe.ok ? 'ui-badge-success' : 'ui-badge-danger'
                    }`}
                  >
                    {probe.ok ? `${probe.statusCode || 200}` : probe.error || 'ERR'}
                  </span>
                  <span className="text-[var(--text-muted)] text-[11px] font-mono tabular-nums w-14 text-right">
                    {probe.latencyMs} ms
                  </span>
                </div>
              </div>
            ))
          )}
        </div>
      </div>
    </div>
  );
};

export default TunnelDiagnosticsPanel;
