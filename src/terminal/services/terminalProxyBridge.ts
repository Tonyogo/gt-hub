import http from 'http';
import net from 'net';
import { EventEmitter } from 'events';
import { URL } from 'url';
import { RawData } from 'ws';
import logger from '../../utils/logger';
import { terminalHostManager } from './terminalHostManager';
import {
  BIN_MSG_TYPE,
  DecodedBinaryPacket,
  encodeBinaryPacket,
  decodeBinaryPacket,
  decodeControlJsonPacket,
  isBinaryMessageFrame,
  isValidControlPayload,
  sendControlFrame,
  sendWsSafe,
} from '../../shared/protocol/binaryProtocol';
import { ListeningPortInfo, TargetProbeResult } from '../../agent/handlers/proxyHandler';

export { ListeningPortInfo, TargetProbeResult };

export interface EgressIpInfo {
  ip: string;
  loc?: string;
  colo?: string;
  source: 'cloudflare' | 'ipify';
  checkedAt: number;
}

const EGRESS_CACHE_TTL_MS = 60_000;
const EGRESS_REQUEST_TIMEOUT_MS = 8_000;
const EGRESS_MAX_BODY_BYTES = 16 * 1024;

export function parseCloudflareTrace(text: string): { ip?: string; loc?: string; colo?: string } {
  let ip: string | undefined;
  let loc: string | undefined;
  let colo: string | undefined;
  for (const rawLine of text.split(/\r?\n/)) {
    const eq = rawLine.indexOf('=');
    if (eq === -1) continue;
    const key = rawLine.slice(0, eq).trim();
    const val = rawLine.slice(eq + 1).trim();
    if (!val) continue;
    if (key === 'ip' && net.isIP(val) !== 0) {
      ip = val;
    } else if (key === 'loc') {
      loc = val;
    } else if (key === 'colo') {
      colo = val;
    }
  }
  return { ip, loc, colo };
}

export function parseIpifyJson(text: string): { ip?: string } {
  try {
    const parsed = JSON.parse(text);
    const candidate = typeof parsed?.ip === 'string' ? parsed.ip.trim() : '';
    if (candidate && net.isIP(candidate) !== 0) {
      return { ip: candidate };
    }
  } catch {}
  return { ip: undefined };
}

export function stripProxySessionCookie(cookieHeader: string | string[] | undefined): string | undefined {
  if (!cookieHeader) return undefined;
  const headerStr = Array.isArray(cookieHeader) ? cookieHeader.join('; ') : cookieHeader;
  const parts = headerStr.split(';').map((p) => p.trim()).filter(Boolean);
  const retained = parts.filter((p) => !p.startsWith('gt_proxy_session='));
  if (retained.length === 0) return undefined;
  return retained.join('; ');
}

const MAX_CHUNK_BYTES = 32 * 1024;
const MAX_DATA_CHANNELS_PER_HOST = 16;
const DATA_CHANNEL_HEARTBEAT_INTERVAL_MS = 30000;
const DATA_CHANNEL_HEARTBEAT_TIMEOUT_MS = 75000;

export interface AgentDataChannel {
  ws: any;
  hostId: string;
  sessionId: string;
  channelId: string;
  tcpStreams: Set<string>;
  httpRequests: Set<string>;
  heartbeatTimer?: NodeJS.Timeout;
  disconnected?: boolean;
}

const HOP_BY_HOP_HEADERS = new Set([
  'connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
  'proxy-connection',
]);

function writeJsonResponse(res: http.ServerResponse, statusCode: number, payload: Record<string, unknown>): void {
  if (!res || res.headersSent || res.writableEnded) return;
  try {
    res.writeHead(statusCode, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(payload));
  } catch {}
}

export interface HttpProxyRequestOptions {
  hostId: string;
  targetUrl: string;
  timeoutMs?: number;
  insecure?: boolean;
  preserveCustomHeaders?: boolean;
}

export interface TcpStreamConsumer {
  onConnected?: () => void;
  onData: (payload: Buffer, rawBuf?: Buffer) => void;
  onClose: (error?: string, code?: string) => void;
}

export interface LocalTcpStreamHandle {
  streamId: string;
  write: (chunk: Buffer) => boolean;
  getBufferedAmount: () => number;
  close: () => void;
}

export type OpenLocalTcpStreamResult =
  | { ok: true; handle: LocalTcpStreamHandle }
  | { ok: false; status: number; error: string; code: string };

interface ActiveHttpRequestState {
  reqId: string;
  hostId: string;
  req: http.IncomingMessage;
  res: http.ServerResponse;
  agentWs: any;
  dataChannel?: AgentDataChannel;
  downstreamPaused?: boolean;
  reqPauseTimer?: NodeJS.Timeout;
}

interface ActiveTcpStreamState {
  streamId: string;
  hostId: string;
  consumer: TcpStreamConsumer;
  cliWs?: any;
  agentWs: any;
  dataChannel?: AgentDataChannel;
}

export class TerminalProxyBridge {
  private activeHttpRequests = new Map<string, ActiveHttpRequestState>();
  private hostToHttpRequests = new Map<string, Set<string>>();

  private activeTcpStreams = new Map<string, ActiveTcpStreamState>();
  private hostToTcpStreams = new Map<string, Set<string>>();
  private cliToTcpStreams = new Map<any, Set<string>>();
  private hostProxyDataSession = new Map<string, string>();
  private hostDataChannels = new Map<string, Set<AgentDataChannel>>();
  private egressCache = new Map<string, { info: EgressIpInfo; expiresAt: number }>();

  private pendingPortListRpcs = new Map<
    string,
    {
      hostId: string;
      timer: NodeJS.Timeout;
      resolve: (res: { success: boolean; status?: number; ports?: ListeningPortInfo[]; error?: string }) => void;
    }
  >();

  private pendingPingRpcs = new Map<
    string,
    {
      hostId: string;
      startNs: bigint;
      timer: NodeJS.Timeout;
      resolve: (res: {
        success: boolean;
        status?: number;
        hubAgentRttMs?: number;
        agentTimestamp?: number;
        error?: string;
      }) => void;
    }
  >();

  private pendingProbeRpcs = new Map<
    string,
    {
      hostId: string;
      timer: NodeJS.Timeout;
      resolve: (res: {
        success: boolean;
        status?: number;
        results?: TargetProbeResult[];
        error?: string;
      }) => void;
    }
  >();

  public registerAgentSession(hostId: string, sessionId: string | null): void {
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const channels = this.hostDataChannels.get(canonicalHostId);
    if (channels) {
      for (const ch of Array.from(channels)) {
        if (!sessionId || ch.sessionId !== sessionId) {
          this.handleAgentDataChannelDisconnected(ch);
          try {
            if (ch.ws && (ch.ws.readyState === 1 || ch.ws.readyState === 0)) {
              ch.ws.close(1001, 'Agent session superseded');
            }
          } catch {}
        }
      }
    }

    if (sessionId) {
      this.hostProxyDataSession.set(canonicalHostId, sessionId);
    } else {
      this.hostProxyDataSession.delete(canonicalHostId);
      if (canonicalHostId !== hostId) {
        this.hostProxyDataSession.delete(hostId);
      }
    }
  }

  public getDataChannelCount(hostId: string): number {
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const activeSessionId = this.hostProxyDataSession.get(canonicalHostId);
    const channels = this.hostDataChannels.get(canonicalHostId);
    if (!channels) return 0;
    let count = 0;
    for (const ch of channels) {
      if (!ch.disconnected && ch.ws?.readyState === 1 && (!activeSessionId || ch.sessionId === activeSessionId)) {
        count++;
      }
    }
    return count;
  }

  private selectAgentChannelForProxy(hostId: string): AgentDataChannel | null {
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const activeSessionId = this.hostProxyDataSession.get(canonicalHostId);
    const channels = this.hostDataChannels.get(canonicalHostId);
    if (!channels || channels.size === 0) return null;

    let best: AgentDataChannel | null = null;
    let bestLoad = Infinity;
    let bestBuffered = Infinity;

    for (const ch of channels) {
      if (ch.disconnected || ch.ws?.readyState !== 1) continue;
      if (activeSessionId && ch.sessionId !== activeSessionId) continue;
      const load = ch.tcpStreams.size + ch.httpRequests.size;
      const buffered = typeof ch.ws.bufferedAmount === 'number' ? ch.ws.bufferedAmount : 0;
      if (load < bestLoad || (load === bestLoad && buffered < bestBuffered)) {
        best = ch;
        bestLoad = load;
        bestBuffered = buffered;
      }
    }
    return best;
  }

  public handleAgentDataConnection(ws: any, req: http.IncomingMessage): void {
    if (req.socket && typeof (req.socket as any).setNoDelay === 'function') {
      (req.socket as any).setNoDelay(true);
    }
    if (req.socket && typeof (req.socket as any).setKeepAlive === 'function') {
      (req.socket as any).setKeepAlive(true, 10000);
    }

    const parsedUrl = new URL(req.url || '', `http://${req.headers.host || 'localhost'}`);
    const rawHostId = (parsedUrl.searchParams.get('hostId') || parsedUrl.searchParams.get('id') || '').trim();
    const sessionId = (parsedUrl.searchParams.get('sessionId') || '').trim();
    const channelId = (parsedUrl.searchParams.get('channelId') || '0').trim();
    const canonicalHostId = this.resolveCanonicalHost(rawHostId);

    const existingChannels = canonicalHostId ? this.hostDataChannels.get(canonicalHostId) : undefined;
    if (
      !rawHostId ||
      !canonicalHostId ||
      !terminalHostManager.isAgentOnline(canonicalHostId) ||
      !sessionId ||
      this.hostProxyDataSession.get(canonicalHostId) !== sessionId ||
      (existingChannels && existingChannels.size >= MAX_DATA_CHANNELS_PER_HOST)
    ) {
      try {
        ws.close(1008, 'Invalid, expired, or capped proxy data session');
      } catch {}
      return;
    }

    const binaryControlParam = parsedUrl.searchParams.get('binaryControl');
    if (binaryControlParam === '1' || binaryControlParam === 'true') {
      (ws as any)._binaryControl = true;
    }

    const channel: AgentDataChannel = {
      ws,
      hostId: canonicalHostId,
      sessionId,
      channelId,
      tcpStreams: new Set(),
      httpRequests: new Set(),
    };

    if (!this.hostDataChannels.has(canonicalHostId)) {
      this.hostDataChannels.set(canonicalHostId, new Set());
    }
    this.hostDataChannels.get(canonicalHostId)!.add(channel);

    let lastActivityAt = Date.now();
    channel.heartbeatTimer = setInterval(() => {
      if (channel.disconnected || ws.readyState !== 1) {
        if (channel.heartbeatTimer) {
          clearInterval(channel.heartbeatTimer);
          channel.heartbeatTimer = undefined;
        }
        return;
      }
      const idleMs = Date.now() - lastActivityAt;
      if (idleMs > DATA_CHANNEL_HEARTBEAT_TIMEOUT_MS) {
        logger.warn(
          `[TerminalProxyBridge] Data channel ${channelId} for ${canonicalHostId} timed out (>${Math.round(DATA_CHANNEL_HEARTBEAT_TIMEOUT_MS / 1000)}s idle)`
        );
        try {
          ws.terminate();
        } catch {}
        return;
      }
      if (idleMs >= DATA_CHANNEL_HEARTBEAT_INTERVAL_MS && typeof ws.ping === 'function') {
        try {
          ws.ping();
        } catch {}
      }
    }, DATA_CHANNEL_HEARTBEAT_INTERVAL_MS);
    if (typeof channel.heartbeatTimer.unref === 'function') {
      channel.heartbeatTimer.unref();
    }

    ws.on('ping', () => {
      lastActivityAt = Date.now();
    });

    ws.on('pong', () => {
      lastActivityAt = Date.now();
    });

    ws.on('message', (message: RawData, isBinary: boolean) => {
      try {
        lastActivityAt = Date.now();
        const binaryFrame = isBinaryMessageFrame(message, isBinary);
        if (binaryFrame) {
          const buf = Buffer.isBuffer(message)
            ? message
            : ArrayBuffer.isView(message)
              ? Buffer.from(message.buffer, message.byteOffset, message.byteLength)
              : Buffer.from(message as ArrayBuffer);
          const firstByte = buf.length > 0 ? buf[0] : -1;
          if (firstByte === BIN_MSG_TYPE.CONTROL_JSON) {
            const ctrl = decodeControlJsonPacket(buf);
            if (ctrl) {
              if (ctrl.type === 'ping') {
                sendControlFrame(ws, { type: 'pong' }, canonicalHostId);
              } else {
                this.handleAgentControlMessage(canonicalHostId, ctrl);
              }
            }
            return;
          }
          if (
            firstByte === BIN_MSG_TYPE.PROXY_TCP_DATA ||
            firstByte === BIN_MSG_TYPE.PROXY_HTTP_RES_BODY ||
            firstByte === BIN_MSG_TYPE.PROXY_HTTP_REQ_BODY
          ) {
            const decoded = decodeBinaryPacket(buf);
            if (decoded) {
              this.handleAgentBinaryFrame(canonicalHostId, decoded, buf);
            }
            return;
          }
          return;
        }

        const msgStr = typeof message === 'string' ? message : message.toString('utf-8');
        if (msgStr.startsWith('JSON:')) {
          let ctrl: any = null;
          try {
            ctrl = JSON.parse(msgStr.slice(5));
          } catch {
            return;
          }
          if (isValidControlPayload(ctrl)) {
            if (ctrl.type === 'ping') {
              sendControlFrame(ws, { type: 'pong' }, canonicalHostId);
            } else {
              this.handleAgentControlMessage(canonicalHostId, ctrl);
            }
          }
        }
      } catch (err: any) {
        logger.error(`[TerminalProxyBridge] Data channel message error (${canonicalHostId}/${channelId}): ${err.message}`);
      }
    });

    ws.on('close', () => {
      this.handleAgentDataChannelDisconnected(channel);
    });

    ws.on('error', () => {
      this.handleAgentDataChannelDisconnected(channel);
    });
  }

  private handleAgentDataChannelDisconnected(channel: AgentDataChannel): void {
    if (channel.disconnected) return;
    channel.disconnected = true;

    if (channel.heartbeatTimer) {
      clearInterval(channel.heartbeatTimer);
      channel.heartbeatTimer = undefined;
    }

    const set = this.hostDataChannels.get(channel.hostId);
    if (set) {
      set.delete(channel);
      if (set.size === 0) {
        this.hostDataChannels.delete(channel.hostId);
      }
    }

    for (const streamId of Array.from(channel.tcpStreams)) {
      const state = this.getTcpStream(channel.hostId, streamId);
      if (state && state.dataChannel === channel) {
        this.cleanupTcpStream(state.hostId, streamId);
        try {
          state.consumer.onClose('Proxy data channel disconnected', 'ECONNRESET');
        } catch {}
      }
    }
    channel.tcpStreams.clear();

    for (const reqId of Array.from(channel.httpRequests)) {
      const state = this.activeHttpRequests.get(reqId);
      if (state && state.dataChannel === channel) {
        this.cleanupHttpRequest(reqId, state);
        if (!state.res.headersSent) {
          writeJsonResponse(state.res, 502, {
            error: 'Proxy data channel disconnected unexpectedly',
            code: 'ECONNRESET',
          });
        } else {
          try {
            state.res.destroy();
          } catch {}
        }
      }
    }
    channel.httpRequests.clear();
  }

  private tcpStreamKey(hostId: string, streamId: string): string {
    return `${hostId}\0${streamId}`;
  }

  private resolveCanonicalHost(hostId: string): string {
    return terminalHostManager.resolveCanonicalHostId(hostId) || hostId;
  }

  private getTcpStream(hostId: string, streamId: string): ActiveTcpStreamState | undefined {
    if (!streamId || typeof streamId !== 'string') return undefined;
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const direct = this.activeTcpStreams.get(this.tcpStreamKey(canonicalHostId, streamId));
    if (direct && (direct.hostId === canonicalHostId || direct.hostId === hostId)) {
      return direct;
    }
    if (canonicalHostId !== hostId) {
      const rawMatch = this.activeTcpStreams.get(this.tcpStreamKey(hostId, streamId));
      if (rawMatch && (rawMatch.hostId === hostId || rawMatch.hostId === canonicalHostId)) {
        return rawMatch;
      }
    }
    return undefined;
  }

  private sendChunked(ws: any, msgType: number, id: string, payload: Buffer): void {
    if (payload.length <= MAX_CHUNK_BYTES) {
      sendWsSafe(ws, encodeBinaryPacket(msgType, id, payload), { binary: true, compress: false });
      return;
    }

    let offset = 0;
    while (offset < payload.length) {
      const end = Math.min(offset + MAX_CHUNK_BYTES, payload.length);
      const slice = payload.subarray(offset, end);
      sendWsSafe(ws, encodeBinaryPacket(msgType, id, slice), { binary: true, compress: false });
      offset = end;
    }
  }

  public openLocalTcpStream(
    hostId: string,
    targetHost: string,
    targetPort: number,
    consumer: TcpStreamConsumer
  ): OpenLocalTcpStreamResult {
    const trimmedHost = typeof targetHost === 'string' ? targetHost.trim() : '';
    if (!trimmedHost || !Number.isInteger(targetPort) || targetPort < 1 || targetPort > 65535) {
      return {
        ok: false,
        status: 400,
        error: 'Invalid target host or port',
        code: 'EINVAL',
      };
    }

    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      return {
        ok: false,
        status: 404,
        error: `Host '${hostId}' not found`,
        code: 'ENOENT',
      };
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      return {
        ok: false,
        status: 502,
        error: `Agent '${hostId}' is offline`,
        code: 'EHOSTUNREACH',
      };
    }

    const dataChannel = this.selectAgentChannelForProxy(canonicalHostId);
    const targetAgentWs = dataChannel ? dataChannel.ws : agentWs;

    let streamId = `lpx-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    let streamKey = this.tcpStreamKey(canonicalHostId, streamId);
    while (this.activeTcpStreams.has(streamKey)) {
      streamId = `lpx-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      streamKey = this.tcpStreamKey(canonicalHostId, streamId);
    }

    this.activeTcpStreams.set(streamKey, {
      streamId,
      hostId: canonicalHostId,
      consumer,
      agentWs: targetAgentWs,
      dataChannel: dataChannel ?? undefined,
    });

    if (dataChannel) {
      dataChannel.tcpStreams.add(streamId);
    }

    if (!this.hostToTcpStreams.has(canonicalHostId)) {
      this.hostToTcpStreams.set(canonicalHostId, new Set());
    }
    this.hostToTcpStreams.get(canonicalHostId)!.add(streamId);

    const sent = sendControlFrame(
      targetAgentWs,
      {
        type: 'proxy_tcp_connect',
        streamId,
        host: trimmedHost,
        port: targetPort,
      },
      canonicalHostId
    );

    if (!sent) {
      this.cleanupTcpStream(canonicalHostId, streamId);
      return {
        ok: false,
        status: 502,
        error: `Failed to dispatch proxy connect to agent '${hostId}'`,
        code: 'ECONNRESET',
      };
    }

    let closed = false;
    const handle: LocalTcpStreamHandle = {
      streamId,
      write: (chunk: Buffer): boolean => {
        if (closed || !this.activeTcpStreams.has(streamKey)) {
          return false;
        }
        if (!targetAgentWs || targetAgentWs.readyState !== 1) {
          return false;
        }
        if (chunk && chunk.length > 0) {
          this.sendChunked(targetAgentWs, BIN_MSG_TYPE.PROXY_TCP_DATA, streamId, chunk);
        }
        const buffered = typeof targetAgentWs.bufferedAmount === 'number' ? targetAgentWs.bufferedAmount : 0;
        return buffered < 512 * 1024;
      },
      getBufferedAmount: (): number => {
        return typeof targetAgentWs?.bufferedAmount === 'number' ? targetAgentWs.bufferedAmount : 0;
      },
      close: (): void => {
        if (closed) return;
        closed = true;
        const stillActive = this.activeTcpStreams.has(streamKey);
        this.cleanupTcpStream(canonicalHostId, streamId);
        if (stillActive && targetAgentWs && targetAgentWs.readyState === 1) {
          try {
            sendControlFrame(targetAgentWs, { type: 'proxy_tcp_close', streamId }, canonicalHostId);
          } catch {}
        }
      },
    };

    return { ok: true, handle };
  }

  public handleHttpProxyRequest(
    req: http.IncomingMessage,
    res: http.ServerResponse,
    options: HttpProxyRequestOptions
  ): void {
    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(options.hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      writeJsonResponse(res, 404, { error: `Host '${options.hostId}' not found` });
      return;
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      writeJsonResponse(res, 502, { error: `Agent '${options.hostId}' is offline` });
      return;
    }

    let parsedUrl: URL;
    try {
      parsedUrl = new URL(options.targetUrl);
    } catch (err: any) {
      writeJsonResponse(res, 400, { error: `Invalid target URL: ${err.message}` });
      return;
    }

    const reqId = `hpx-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;

    const outboundHeaders: Record<string, string | string[]> = {};
    for (const [key, value] of Object.entries(req.headers)) {
      const lowerKey = key.toLowerCase();
      if (HOP_BY_HOP_HEADERS.has(lowerKey)) continue;
      if (!options.preserveCustomHeaders && (lowerKey === 'x-admin-key' || lowerKey.startsWith('x-gt-'))) continue;
      if (lowerKey === 'cookie') {
        const sanitized = stripProxySessionCookie(value);
        if (sanitized) {
          outboundHeaders['cookie'] = sanitized;
        }
        continue;
      }
      if (value !== undefined) {
        outboundHeaders[lowerKey] = value;
      }
    }
    outboundHeaders['host'] = parsedUrl.host;

    const isInternalSpeedtest = parsedUrl.hostname === 'internal.speedtest';
    const dataChannel = isInternalSpeedtest ? null : this.selectAgentChannelForProxy(canonicalHostId);
    const targetAgentWs = dataChannel ? dataChannel.ws : agentWs;

    const reqState: ActiveHttpRequestState = {
      reqId,
      hostId: canonicalHostId,
      req,
      res,
      agentWs: targetAgentWs,
      dataChannel: dataChannel ?? undefined,
    };
    this.activeHttpRequests.set(reqId, reqState);
    if (dataChannel) {
      dataChannel.httpRequests.add(reqId);
    }

    if (!this.hostToHttpRequests.has(canonicalHostId)) {
      this.hostToHttpRequests.set(canonicalHostId, new Set());
    }
    this.hostToHttpRequests.get(canonicalHostId)!.add(reqId);

    const cleanup = () => {
      this.cleanupHttpRequest(reqId, reqState);
    };

    const onClientAbort = () => {
      if (!res.writableEnded && this.activeHttpRequests.has(reqId)) {
        cleanup();
        const currentAgentWs = reqState.dataChannel
          ? reqState.agentWs
          : terminalHostManager.getAgentWs(canonicalHostId) || reqState.agentWs;
        if (currentAgentWs && currentAgentWs.readyState === 1) {
          try {
            sendControlFrame(currentAgentWs, { type: 'proxy_http_abort', reqId }, canonicalHostId);
          } catch {}
        }
      }
    };

    res.on('close', () => {
      if (!res.writableEnded) {
        onClientAbort();
      }
    });

    req.on('aborted', onClientAbort);
    req.on('close', () => {
      if (!req.complete && !res.writableEnded) {
        onClientAbort();
      }
    });

    const method = (req.method || 'GET').toUpperCase();
    const isBodyless =
      method === 'GET' ||
      method === 'HEAD' ||
      (req.headers['content-length'] === '0' && !req.headers['transfer-encoding']);

    try {
      sendControlFrame(
        targetAgentWs,
        {
          type: 'proxy_http_start',
          reqId,
          method: req.method || 'GET',
          url: options.targetUrl,
          headers: outboundHeaders,
          timeoutMs: options.timeoutMs,
          bodyEnd: isBodyless,
          insecure: options.insecure,
        },
        canonicalHostId
      );
    } catch (err: any) {
      cleanup();
      writeJsonResponse(res, 502, { error: `Failed to dispatch proxy request to agent: ${err.message}` });
      return;
    }

    if (!isBodyless) {
      req.on('data', (chunk: Buffer) => {
        if (!this.activeHttpRequests.has(reqId)) return;
        const currentAgentWs = reqState.dataChannel
          ? reqState.agentWs
          : terminalHostManager.getAgentWs(canonicalHostId) || reqState.agentWs;
        if (currentAgentWs && currentAgentWs.readyState === 1) {
          try {
            this.sendChunked(currentAgentWs, BIN_MSG_TYPE.PROXY_HTTP_REQ_BODY, reqId, chunk);
            const isStreamEnded = req.readableEnded || Boolean((req as any)._readableState?.ended);
            if (
              !isStreamEnded &&
              typeof currentAgentWs.bufferedAmount === 'number' &&
              currentAgentWs.bufferedAmount >= 512 * 1024
            ) {
              if (!reqState.reqPauseTimer) {
                req.pause();
                reqState.reqPauseTimer = setInterval(() => {
                  const activeWs = reqState.dataChannel
                    ? reqState.agentWs
                    : terminalHostManager.getAgentWs(canonicalHostId) || currentAgentWs;
                  if (!this.activeHttpRequests.has(reqId) || !activeWs || activeWs.readyState !== 1) {
                    if (reqState.reqPauseTimer) {
                      clearInterval(reqState.reqPauseTimer);
                      reqState.reqPauseTimer = undefined;
                    }
                    return;
                  }
                  if (typeof activeWs.bufferedAmount !== 'number' || activeWs.bufferedAmount < 128 * 1024) {
                    if (reqState.reqPauseTimer) {
                      clearInterval(reqState.reqPauseTimer);
                      reqState.reqPauseTimer = undefined;
                    }
                    req.resume();
                  }
                }, 10);
                if (typeof reqState.reqPauseTimer.unref === 'function') {
                  reqState.reqPauseTimer.unref();
                }
              }
            }
          } catch {}
        }
      });

      req.on('end', () => {
        if (!this.activeHttpRequests.has(reqId)) return;
        const currentAgentWs = reqState.dataChannel
          ? reqState.agentWs
          : terminalHostManager.getAgentWs(canonicalHostId) || reqState.agentWs;
        if (currentAgentWs && currentAgentWs.readyState === 1) {
          try {
            sendControlFrame(currentAgentWs, { type: 'proxy_http_req_end', reqId }, canonicalHostId);
          } catch {}
        }
      });
    }
  }

  private cleanupHttpRequest(reqId: string, state: ActiveHttpRequestState): void {
    if (state.reqPauseTimer) {
      clearInterval(state.reqPauseTimer);
      state.reqPauseTimer = undefined;
    }
    if (state.dataChannel) {
      state.dataChannel.httpRequests.delete(reqId);
    }
    this.activeHttpRequests.delete(reqId);
    const set = this.hostToHttpRequests.get(state.hostId);
    if (set) {
      set.delete(reqId);
      if (set.size === 0) this.hostToHttpRequests.delete(state.hostId);
    }
  }

  public handleAgentBinaryFrame(hostId: string, decoded: DecodedBinaryPacket, rawBuf?: Buffer): boolean {
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const matchesHost = (entryHostId: string) => entryHostId === hostId || entryHostId === canonicalHostId;

    if (decoded.msgType === BIN_MSG_TYPE.PROXY_HTTP_RES_BODY) {
      const state = this.activeHttpRequests.get(decoded.id);
      if (state && matchesHost(state.hostId) && !state.res.writableEnded) {
        const canContinue = state.res.write(decoded.payload);
        if (!canContinue || state.res.writableLength >= 256 * 1024) {
          if (!state.downstreamPaused) {
            state.downstreamPaused = true;
            const agentWs = state.dataChannel
              ? state.agentWs
              : terminalHostManager.getSession(state.hostId)?.getAgentWs();
            if (agentWs && agentWs.readyState === 1) {
              try {
                sendControlFrame(agentWs, { type: 'proxy_http_pause', reqId: state.reqId }, state.hostId);
              } catch {}
            }
            state.res.once('drain', () => {
              state.downstreamPaused = false;
              if (!this.activeHttpRequests.has(state.reqId)) return;
              const ws = state.dataChannel
                ? state.agentWs
                : terminalHostManager.getSession(state.hostId)?.getAgentWs();
              if (ws && ws.readyState === 1) {
                try {
                  sendControlFrame(ws, { type: 'proxy_http_resume', reqId: state.reqId }, state.hostId);
                } catch {}
              }
            });
          }
        }
      }
      return true;
    }

    if (decoded.msgType === BIN_MSG_TYPE.PROXY_TCP_DATA) {
      const state = this.getTcpStream(canonicalHostId, decoded.id);
      if (state && matchesHost(state.hostId)) {
        try {
          state.consumer.onData(decoded.payload, rawBuf);
        } catch {}
      }
      return true;
    }

    if (decoded.msgType === BIN_MSG_TYPE.PROXY_HTTP_REQ_BODY) {
      return true;
    }

    return false;
  }

  public handleAgentControlMessage(hostId: string, control: any): boolean {
    if (!control || typeof control !== 'object' || typeof control.type !== 'string') {
      return false;
    }
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    const matchesHost = (entryHostId: string) => entryHostId === hostId || entryHostId === canonicalHostId;

    if (control.type === 'proxy_http_headers') {
      const state = typeof control.reqId === 'string' ? this.activeHttpRequests.get(control.reqId) : undefined;
      if (state && matchesHost(state.hostId)) {
        const { res } = state;
        if (!res.headersSent) {
          if (control.headers && typeof control.headers === 'object') {
            for (const [k, v] of Object.entries(control.headers)) {
              const lower = k.toLowerCase();
              if (HOP_BY_HOP_HEADERS.has(lower)) continue;
              if (v !== undefined) {
                if (lower === 'set-cookie') {
                  const existing = res.getHeader('set-cookie');
                  if (existing) {
                    const existingArr = Array.isArray(existing) ? existing : [String(existing)];
                    const newArr = Array.isArray(v) ? v : [String(v)];
                    res.setHeader('Set-Cookie', [...existingArr, ...newArr]);
                    continue;
                  }
                }
                res.setHeader(k, v as any);
              }
            }
          }
          res.statusCode = control.statusCode || 200;
          if (control.statusMessage) {
            res.statusMessage = control.statusMessage;
          }
          res.flushHeaders();
        }
      }
      return true;
    }

    if (control.type === 'proxy_http_end') {
      const state = typeof control.reqId === 'string' ? this.activeHttpRequests.get(control.reqId) : undefined;
      if (state && matchesHost(state.hostId)) {
        const { res } = state;
        this.cleanupHttpRequest(control.reqId, state);

        if (control.error) {
          if (!res.headersSent) {
            let status = 502;
            if (control.code === 'ETIMEDOUT') status = 504;
            else if (control.code === 'EACCES') status = 403;
            writeJsonResponse(res, status, { error: control.error, code: control.code });
          } else {
            res.destroy();
          }
        } else {
          res.end();
        }
      }
      return true;
    }

    if (control.type === 'proxy_tcp_connected') {
      const state = typeof control.streamId === 'string' ? this.getTcpStream(canonicalHostId, control.streamId) : undefined;
      if (state && matchesHost(state.hostId)) {
        try {
          state.consumer.onConnected?.();
        } catch {}
      }
      return true;
    }

    if (control.type === 'proxy_tcp_close') {
      const state = typeof control.streamId === 'string' ? this.getTcpStream(canonicalHostId, control.streamId) : undefined;
      if (state && matchesHost(state.hostId)) {
        this.cleanupTcpStream(state.hostId, control.streamId);
        try {
          state.consumer.onClose(control.error, control.code);
        } catch {}
      }
      return true;
    }

    if (control.type === 'proxy_list_ports_res') {
      const pending = typeof control.reqId === 'string' ? this.pendingPortListRpcs.get(control.reqId) : undefined;
      if (pending && matchesHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingPortListRpcs.delete(control.reqId);
        if (control.success !== false) {
          pending.resolve({
            success: true,
            status: 200,
            ports: control.ports || [],
          });
        } else {
          pending.resolve({
            success: false,
            status: control.error && /disabled/i.test(control.error) ? 403 : 500,
            ports: [],
            error: control.error || 'Failed to list ports',
          });
        }
      }
      return true;
    }

    if (control.type === 'proxy_net_ping_res') {
      const pending = typeof control.reqId === 'string' ? this.pendingPingRpcs.get(control.reqId) : undefined;
      if (pending && matchesHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingPingRpcs.delete(control.reqId);
        const endNs = process.hrtime.bigint();
        const elapsedMs = Number(endNs - pending.startNs) / 1e6;
        pending.resolve({
          success: true,
          status: 200,
          hubAgentRttMs: Number(elapsedMs.toFixed(2)),
          agentTimestamp: control.agentTimestamp,
        });
      }
      return true;
    }

    if (control.type === 'proxy_net_probe_res') {
      const pending = typeof control.reqId === 'string' ? this.pendingProbeRpcs.get(control.reqId) : undefined;
      if (pending && matchesHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingProbeRpcs.delete(control.reqId);
        if (control.success !== false) {
          pending.resolve({
            success: true,
            status: 200,
            results: control.results || [],
          });
        } else {
          pending.resolve({
            success: false,
            status: control.error && /disabled/i.test(control.error) ? 403 : 500,
            error: control.error || 'Failed to probe targets',
            results: [],
          });
        }
      }
      return true;
    }

    return false;
  }

  public handleCliConnection(ws: any, req: http.IncomingMessage): void {
    const parsedUrl = new URL(req.url || '', `http://${req.headers.host || 'localhost'}`);
    const rawHostId = (parsedUrl.searchParams.get('hostId') || parsedUrl.searchParams.get('id') || '').trim();
    const binaryControlParam = parsedUrl.searchParams.get('binaryControl');
    if (binaryControlParam === '1' || binaryControlParam === 'true') {
      (ws as any)._binaryControl = true;
    }

    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(rawHostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const initialAgentWs = session?.getAgentWs();

    if (!canonicalHostId || !host || host.status !== 'online' || !initialAgentWs || initialAgentWs.readyState !== 1) {
      try {
        sendControlFrame(
          ws,
          {
            type: 'proxy_tcp_close',
            streamId: '',
            error: 'Host is offline or unavailable',
            code: 'EHOSTUNREACH',
          },
          canonicalHostId || rawHostId
        );
        ws.close(1008, 'Host is offline or unavailable');
      } catch {}
      return;
    }

    this.cliToTcpStreams.set(ws, new Set());

    ws.on('message', (message: RawData, isBinary: boolean) => {
      try {
        const binaryFrame = isBinaryMessageFrame(message, isBinary);
        let control: any = null;

        if (binaryFrame) {
          const buf = Buffer.isBuffer(message) ? message : Buffer.from(message as any);
          const firstByte = buf.length > 0 ? buf[0] : -1;
          const decoded =
            firstByte === BIN_MSG_TYPE.CONTROL_JSON || firstByte === BIN_MSG_TYPE.PROXY_TCP_DATA
              ? decodeBinaryPacket(buf)
              : null;
          if (decoded && decoded.msgType === BIN_MSG_TYPE.CONTROL_JSON) {
            control = decodeControlJsonPacket(buf);
          } else if (decoded && decoded.msgType === BIN_MSG_TYPE.PROXY_TCP_DATA) {
            const streamState = this.getTcpStream(canonicalHostId, decoded.id);
            if (!streamState || streamState.cliWs !== ws || streamState.hostId !== canonicalHostId) {
              return;
            }
            const targetAgentWs = streamState.agentWs;
            if (targetAgentWs && targetAgentWs.readyState === 1) {
              sendWsSafe(targetAgentWs, buf, { binary: true, compress: false });
            }
            return;
          } else if (isBinary === true) {
            return;
          }
        }

        if (!control && isBinary !== true) {
          const msgStr = typeof message === 'string' ? message : message.toString('utf-8');
          if (msgStr.startsWith('JSON:')) {
            try {
              control = JSON.parse(msgStr.slice(5));
            } catch {
              return;
            }
          }
        }

        if (!control || typeof control !== 'object' || typeof control.type !== 'string') {
          return;
        }

        if (control.type === 'ping') {
          sendControlFrame(ws, { type: 'pong' }, canonicalHostId);
          return;
        }

        const currentAgentWs = terminalHostManager.getAgentWs(canonicalHostId);

        if (control.type === 'proxy_tcp_connect') {
          const { streamId, host: targetHost = '127.0.0.1', port } = control;
          const validStreamId =
            typeof streamId === 'string' &&
            streamId.length > 0 &&
            !streamId.includes('\0') &&
            Buffer.byteLength(streamId, 'ascii') <= 255;
          const parsedPort = Number(port);
          const validPort = Number.isInteger(parsedPort) && parsedPort >= 1 && parsedPort <= 65535;
          const validHost = typeof targetHost === 'string' && targetHost.trim().length > 0;

          if (!validStreamId || !validPort || !validHost) {
            sendControlFrame(
              ws,
              {
                type: 'proxy_tcp_close',
                streamId: typeof streamId === 'string' ? streamId : '',
                error: 'Invalid proxy_tcp_connect parameters',
                code: 'EINVAL',
              },
              canonicalHostId
            );
            return;
          }

          if (!currentAgentWs || currentAgentWs.readyState !== 1) {
            sendControlFrame(
              ws,
              {
                type: 'proxy_tcp_close',
                streamId,
                error: 'Agent is offline or unavailable',
                code: 'EHOSTUNREACH',
              },
              canonicalHostId
            );
            return;
          }

          const streamKey = this.tcpStreamKey(canonicalHostId, streamId);
          if (this.activeTcpStreams.has(streamKey)) {
            sendControlFrame(
              ws,
              {
                type: 'proxy_tcp_close',
                streamId,
                error: 'Duplicate streamId already active',
                code: 'EEXIST',
              },
              canonicalHostId
            );
            return;
          }

          const dataChannel = this.selectAgentChannelForProxy(canonicalHostId);
          const targetAgentWs = dataChannel ? dataChannel.ws : currentAgentWs;

          const consumer: TcpStreamConsumer = {
            onConnected: () => {
              if (ws.readyState === 1) {
                try {
                  sendControlFrame(ws, { type: 'proxy_tcp_connected', streamId }, canonicalHostId);
                } catch {}
              }
            },
            onData: (payload: Buffer, rawBuf?: Buffer) => {
              if (ws.readyState === 1) {
                try {
                  sendWsSafe(
                    ws,
                    rawBuf ?? encodeBinaryPacket(BIN_MSG_TYPE.PROXY_TCP_DATA, streamId, payload),
                    {
                      binary: true,
                      compress: false,
                    }
                  );
                } catch {}
              }
            },
            onClose: (error?: string, code?: string) => {
              if (ws.readyState === 1) {
                const payload: Record<string, any> = {
                  type: 'proxy_tcp_close',
                  streamId,
                };
                if (error !== undefined) payload.error = error;
                if (code !== undefined) payload.code = code;
                try {
                  sendControlFrame(ws, payload, canonicalHostId);
                } catch {}
              }
            },
          };

          this.activeTcpStreams.set(streamKey, {
            streamId,
            hostId: canonicalHostId,
            consumer,
            cliWs: ws,
            agentWs: targetAgentWs,
            dataChannel: dataChannel ?? undefined,
          });

          if (dataChannel) {
            dataChannel.tcpStreams.add(streamId);
          }

          if (!this.hostToTcpStreams.has(canonicalHostId)) {
            this.hostToTcpStreams.set(canonicalHostId, new Set());
          }
          this.hostToTcpStreams.get(canonicalHostId)!.add(streamId);
          this.cliToTcpStreams.get(ws)?.add(streamId);

          sendControlFrame(targetAgentWs, control, canonicalHostId);
          return;
        }

        if (control.type === 'proxy_tcp_close') {
          const { streamId } = control;
          const streamState = typeof streamId === 'string' ? this.getTcpStream(canonicalHostId, streamId) : undefined;
          if (!streamState || streamState.cliWs !== ws || streamState.hostId !== canonicalHostId) {
            return;
          }
          const targetAgentWs = streamState.agentWs;
          if (targetAgentWs && targetAgentWs.readyState === 1) {
            sendControlFrame(targetAgentWs, control, canonicalHostId);
          }
          this.cleanupTcpStream(canonicalHostId, streamId);
          return;
        }
      } catch (err: any) {
        logger.error(`[TerminalProxyBridge] Error handling CLI WS message: ${err.message}`);
      }
    });

    const cleanupCli = () => {
      const streams = this.cliToTcpStreams.get(ws);
      if (streams) {
        for (const streamId of Array.from(streams)) {
          const streamState = this.getTcpStream(canonicalHostId, streamId);
          const targetAgentWs = streamState?.agentWs || terminalHostManager.getAgentWs(canonicalHostId);
          if (targetAgentWs && targetAgentWs.readyState === 1) {
            try {
              sendControlFrame(targetAgentWs, { type: 'proxy_tcp_close', streamId }, canonicalHostId);
            } catch {}
          }
          this.cleanupTcpStream(canonicalHostId, streamId);
        }
        this.cliToTcpStreams.delete(ws);
      }
    };

    ws.on('close', cleanupCli);
    ws.on('error', cleanupCli);
  }

  private cleanupTcpStream(hostId: string, streamId: string): void {
    const key = this.tcpStreamKey(hostId, streamId);
    const state = this.activeTcpStreams.get(key);
    if (!state) return;

    this.activeTcpStreams.delete(key);

    if (state.dataChannel) {
      state.dataChannel.tcpStreams.delete(streamId);
    }

    const hostSet = this.hostToTcpStreams.get(state.hostId);
    if (hostSet) {
      hostSet.delete(streamId);
      if (hostSet.size === 0) this.hostToTcpStreams.delete(state.hostId);
    }

    if (state.cliWs) {
      const cliSet = this.cliToTcpStreams.get(state.cliWs);
      if (cliSet) {
        cliSet.delete(streamId);
      }
    }
  }

  public handleAgentDisconnected(hostId: string): void {
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    this.hostProxyDataSession.delete(hostId);
    this.hostProxyDataSession.delete(canonicalHostId);
    this.egressCache.delete(hostId);
    this.egressCache.delete(canonicalHostId);
    const hostKeys = canonicalHostId !== hostId ? [hostId, canonicalHostId] : [hostId];

    for (const targetHostId of hostKeys) {
      const channels = this.hostDataChannels.get(targetHostId);
      if (channels) {
        for (const ch of Array.from(channels)) {
          ch.disconnected = true;
          if (ch.heartbeatTimer) {
            clearInterval(ch.heartbeatTimer);
            ch.heartbeatTimer = undefined;
          }
          ch.tcpStreams.clear();
          ch.httpRequests.clear();
          try {
            if (ch.ws && (ch.ws.readyState === 1 || ch.ws.readyState === 0)) {
              ch.ws.close(1001, 'Control connection closed');
            }
          } catch {}
        }
        this.hostDataChannels.delete(targetHostId);
      }
    }

    for (const targetHostId of hostKeys) {
      const reqIds = this.hostToHttpRequests.get(targetHostId);
      if (reqIds) {
        for (const reqId of Array.from(reqIds)) {
          const state = this.activeHttpRequests.get(reqId);
          if (state) {
            if (state.reqPauseTimer) {
              clearInterval(state.reqPauseTimer);
              state.reqPauseTimer = undefined;
            }
            if (!state.res.headersSent) {
              writeJsonResponse(state.res, 502, {
                error: 'Agent disconnected unexpectedly',
                code: 'ECONNRESET',
              });
            } else {
              state.res.destroy();
            }
            this.activeHttpRequests.delete(reqId);
          }
        }
        this.hostToHttpRequests.delete(targetHostId);
      }

      const streamIds = this.hostToTcpStreams.get(targetHostId);
      if (streamIds) {
        for (const streamId of Array.from(streamIds)) {
          const state = this.getTcpStream(targetHostId, streamId);
          if (state) {
            this.cleanupTcpStream(state.hostId, streamId);
            try {
              state.consumer.onClose('Agent disconnected', 'ECONNRESET');
            } catch {}
          }
        }
        this.hostToTcpStreams.delete(targetHostId);
      }
    }

    const matchesDisconnectedHost = (entryHostId: string) =>
      entryHostId === hostId || entryHostId === canonicalHostId;

    for (const [reqId, pending] of Array.from(this.pendingPortListRpcs.entries())) {
      if (matchesDisconnectedHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingPortListRpcs.delete(reqId);
        pending.resolve({
          success: false,
          status: 502,
          error: 'Agent disconnected',
        });
      }
    }

    for (const [reqId, pending] of Array.from(this.pendingPingRpcs.entries())) {
      if (matchesDisconnectedHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingPingRpcs.delete(reqId);
        pending.resolve({
          success: false,
          status: 502,
          error: 'Agent disconnected',
        });
      }
    }

    for (const [reqId, pending] of Array.from(this.pendingProbeRpcs.entries())) {
      if (matchesDisconnectedHost(pending.hostId)) {
        clearTimeout(pending.timer);
        this.pendingProbeRpcs.delete(reqId);
        pending.resolve({
          success: false,
          status: 502,
          error: 'Agent disconnected',
        });
      }
    }
  }

  public pingAgent(
    hostId: string,
    timeoutMs: number = 10000
  ): Promise<{ success: boolean; status?: number; hubAgentRttMs?: number; agentTimestamp?: number; error?: string }> {
    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      return Promise.resolve({
        success: false,
        status: 404,
        error: `Host '${hostId}' not found`,
      });
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      return Promise.resolve({
        success: false,
        status: 502,
        error: `Agent '${hostId}' is offline`,
      });
    }

    return new Promise((resolve) => {
      const reqId = `ping-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const startNs = process.hrtime.bigint();
      const timer = setTimeout(() => {
        this.pendingPingRpcs.delete(reqId);
        resolve({
          success: false,
          status: 504,
          error: 'Timeout waiting for ping response from agent',
        });
      }, timeoutMs);

      this.pendingPingRpcs.set(reqId, {
        hostId: canonicalHostId,
        startNs,
        timer,
        resolve,
      });

      try {
        sendControlFrame(agentWs, { type: 'proxy_net_ping', reqId }, canonicalHostId);
      } catch (err: any) {
        clearTimeout(timer);
        this.pendingPingRpcs.delete(reqId);
        resolve({
          success: false,
          status: 502,
          error: `Failed to send ping request: ${err.message}`,
        });
      }
    });
  }

  public probeTargets(
    hostId: string,
    targets?: string[],
    timeoutMs: number = 10000
  ): Promise<{ success: boolean; status?: number; results?: TargetProbeResult[]; error?: string }> {
    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      return Promise.resolve({
        success: false,
        status: 404,
        error: `Host '${hostId}' not found`,
      });
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      return Promise.resolve({
        success: false,
        status: 502,
        error: `Agent '${hostId}' is offline`,
      });
    }

    return new Promise((resolve) => {
      const reqId = `probe-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const timer = setTimeout(() => {
        this.pendingProbeRpcs.delete(reqId);
        resolve({
          success: false,
          status: 504,
          error: 'Timeout waiting for probe response from agent',
        });
      }, timeoutMs);

      this.pendingProbeRpcs.set(reqId, {
        hostId: canonicalHostId,
        timer,
        resolve,
      });

      try {
        sendControlFrame(
          agentWs,
          {
            type: 'proxy_net_probe',
            reqId,
            targets,
            timeoutMs: Math.max(1000, timeoutMs - 1000),
          },
          canonicalHostId
        );
      } catch (err: any) {
        clearTimeout(timer);
        this.pendingProbeRpcs.delete(reqId);
        resolve({
          success: false,
          status: 502,
          error: `Failed to send probe request: ${err.message}`,
        });
      }
    });
  }

  public listListeningPorts(
    hostId: string,
    timeoutMs: number = 10000
  ): Promise<{ success: boolean; status?: number; ports?: ListeningPortInfo[]; error?: string }> {
    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      return Promise.resolve({
        success: false,
        status: 404,
        error: `Host '${hostId}' not found`,
      });
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      return Promise.resolve({
        success: false,
        status: 502,
        error: `Agent '${hostId}' is offline`,
      });
    }

    return new Promise((resolve) => {
      const reqId = `ports-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const timer = setTimeout(() => {
        this.pendingPortListRpcs.delete(reqId);
        resolve({
          success: false,
          status: 504,
          error: 'Timeout waiting for port scan from agent',
        });
      }, timeoutMs);

      this.pendingPortListRpcs.set(reqId, {
        hostId: canonicalHostId,
        timer,
        resolve,
      });

      try {
        sendControlFrame(agentWs, { type: 'proxy_list_ports', reqId }, canonicalHostId);
      } catch (err: any) {
        clearTimeout(timer);
        this.pendingPortListRpcs.delete(reqId);
        resolve({
          success: false,
          status: 502,
          error: `Failed to send port list request: ${err.message}`,
        });
      }
    });
  }

  public clearEgressCache(hostId?: string): void {
    if (!hostId) {
      this.egressCache.clear();
      return;
    }
    const canonicalHostId = this.resolveCanonicalHost(hostId);
    this.egressCache.delete(hostId);
    this.egressCache.delete(canonicalHostId);
  }

  private fetchViaAgent(
    hostId: string,
    targetUrl: string,
    timeoutMs: number
  ): Promise<{ ok: boolean; statusCode: number; body: string; error?: string; status?: number }> {
    return new Promise((resolve) => {
      let settled = false;
      let totalBytes = 0;
      const chunks: Buffer[] = [];
      let timer: NodeJS.Timeout | null = null;

      const req = Object.assign(new EventEmitter(), {
        method: 'GET',
        headers: { accept: 'text/plain, application/json, */*' },
        complete: true,
        readableEnded: true,
      }) as unknown as http.IncomingMessage;

      const res: any = Object.assign(new EventEmitter(), {
        headersSent: false,
        writableEnded: false,
        writableLength: 0,
        statusCode: 200,
        statusMessage: 'OK',
        _headers: {} as Record<string, string | string[]>,
      });

      const finish = (result: { ok: boolean; statusCode: number; body: string; error?: string; status?: number }) => {
        if (settled) return;
        settled = true;
        if (timer) {
          clearTimeout(timer);
          timer = null;
        }
        resolve(result);
      };

      res.setHeader = (k: string, v: any) => {
        res._headers[k.toLowerCase()] = v;
        return res;
      };
      res.getHeader = (k: string) => res._headers[k.toLowerCase()];
      res.writeHead = (statusCode: number) => {
        res.statusCode = statusCode;
        res.headersSent = true;
        return res;
      };
      res.flushHeaders = () => {
        res.headersSent = true;
      };
      res.write = (chunk: any) => {
        if (chunk !== undefined && chunk !== null && !settled) {
          const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
          if (totalBytes < EGRESS_MAX_BODY_BYTES) {
            const slice = totalBytes + buf.length > EGRESS_MAX_BODY_BYTES
              ? buf.subarray(0, EGRESS_MAX_BODY_BYTES - totalBytes)
              : buf;
            chunks.push(slice);
            totalBytes += slice.length;
          }
        }
        return true;
      };
      res.end = (chunk?: any) => {
        if (chunk !== undefined && chunk !== null) {
          res.write(chunk);
        }
        res.writableEnded = true;
        res.emit('close');
        const body = Buffer.concat(chunks).toString('utf-8');
        finish({
          ok: res.statusCode >= 200 && res.statusCode < 300,
          statusCode: res.statusCode,
          body,
          status: res.statusCode >= 400 ? res.statusCode : undefined,
        });
        return res;
      };
      res.destroy = () => {
        res.writableEnded = true;
        res.emit('close');
        finish({
          ok: false,
          statusCode: 502,
          body: '',
          status: 502,
          error: 'Upstream egress probe stream aborted',
        });
        return res;
      };

      timer = setTimeout(() => {
        res.writableEnded = true;
        res.emit('close');
        finish({
          ok: false,
          statusCode: 504,
          body: '',
          status: 504,
          error: 'Timed out waiting for agent egress IP response',
        });
      }, timeoutMs);
      if (typeof timer.unref === 'function') {
        timer.unref();
      }

      this.handleHttpProxyRequest(req, res, {
        hostId,
        targetUrl,
        timeoutMs: Math.max(1000, timeoutMs - 500),
      });
    });
  }

  public async getEgressIp(
    hostId: string,
    options: { refresh?: boolean; timeoutMs?: number } = {}
  ): Promise<{ success: boolean; status?: number; info?: EgressIpInfo; error?: string }> {
    const canonicalHostId = terminalHostManager.resolveCanonicalHostId(hostId);
    const host = canonicalHostId ? terminalHostManager.getHost(canonicalHostId) : null;
    const session = canonicalHostId ? terminalHostManager.getSession(canonicalHostId) : null;
    const agentWs = session?.getAgentWs();

    if (!canonicalHostId || !host) {
      return {
        success: false,
        status: 404,
        error: `Host '${hostId}' not found`,
      };
    }

    if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
      return {
        success: false,
        status: 502,
        error: `Agent '${hostId}' is offline`,
      };
    }

    const now = Date.now();
    if (!options.refresh) {
      const cached = this.egressCache.get(canonicalHostId);
      if (cached && cached.expiresAt > now) {
        return { success: true, status: 200, info: cached.info };
      }
    }

    const timeoutMs = options.timeoutMs ?? EGRESS_REQUEST_TIMEOUT_MS;

    // 1. Primary: Cloudflare trace (returns IP, country code, and POP)
    const cfRes = await this.fetchViaAgent(canonicalHostId, 'https://1.1.1.1/cdn-cgi/trace', timeoutMs);
    if (cfRes.ok && cfRes.body) {
      const parsed = parseCloudflareTrace(cfRes.body);
      if (parsed.ip) {
        const info: EgressIpInfo = {
          ip: parsed.ip,
          loc: parsed.loc,
          colo: parsed.colo,
          source: 'cloudflare',
          checkedAt: Date.now(),
        };
        this.egressCache.set(canonicalHostId, { info, expiresAt: Date.now() + EGRESS_CACHE_TTL_MS });
        return { success: true, status: 200, info };
      }
    }

    // 2. Fallback: ipify JSON
    const ipifyRes = await this.fetchViaAgent(canonicalHostId, 'https://api.ipify.org?format=json', timeoutMs);
    if (ipifyRes.ok && ipifyRes.body) {
      const parsed = parseIpifyJson(ipifyRes.body);
      if (parsed.ip) {
        const info: EgressIpInfo = {
          ip: parsed.ip,
          source: 'ipify',
          checkedAt: Date.now(),
        };
        this.egressCache.set(canonicalHostId, { info, expiresAt: Date.now() + EGRESS_CACHE_TTL_MS });
        return { success: true, status: 200, info };
      }
    }

    const status = cfRes.statusCode === 504 && ipifyRes.statusCode === 504 ? 504 : 502;
    return {
      success: false,
      status,
      error: 'Failed to resolve agent egress IP',
    };
  }
}

export const terminalProxyBridge = new TerminalProxyBridge();
export default terminalProxyBridge;
