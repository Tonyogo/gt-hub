import http from 'http';
import net from 'net';
import { URL } from 'url';
import config from '../../../config/default';
import { safeCompareSecret } from '../../shared/utils/security';
import { loginRateLimiter } from '../../server/modules/auth/rateLimiter';
import { terminalHostManager } from './terminalHostManager';
import { LocalTcpStreamHandle, terminalProxyBridge } from './terminalProxyBridge';

function stripIpv6Zone(addr: string): string {
  const zoneIdx = addr.indexOf('%');
  return zoneIdx !== -1 ? addr.slice(0, zoneIdx) : addr;
}

function normalizeRemoteAddress(remoteAddress: string | undefined): string {
  if (!remoteAddress || typeof remoteAddress !== 'string') return '';
  let addr = stripIpv6Zone(remoteAddress.trim());
  if (/^::ffff:/i.test(addr)) {
    addr = addr.slice(7);
  }
  return addr.toLowerCase();
}

function parseStrictIpv4Octets(addr: string): [number, number, number, number] | null {
  const parts = addr.split('.');
  if (parts.length !== 4) return null;
  const nums: number[] = [];
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null;
    if (part.length > 1 && part.startsWith('0')) return null;
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) return null;
    nums.push(n);
  }
  return [nums[0], nums[1], nums[2], nums[3]];
}

function parseIpv6Groups(addr: string): number[] | null {
  if (!net.isIPv6(addr)) return null;
  const halves = addr.split('::');
  if (halves.length > 2) return null;

  const parseSide = (side: string): number[] | null => {
    if (!side) return [];
    const tokens = side.split(':');
    const groups: number[] = [];
    for (let i = 0; i < tokens.length; i++) {
      const tok = tokens[i];
      if (tok.includes('.')) {
        // Embedded IPv4 in last token
        if (i !== tokens.length - 1) return null;
        const octets = parseStrictIpv4Octets(tok);
        if (!octets) return null;
        groups.push((octets[0] << 8) | octets[1], (octets[2] << 8) | octets[3]);
      } else {
        if (!/^[0-9a-f]{1,4}$/i.test(tok)) return null;
        groups.push(parseInt(tok, 16));
      }
    }
    return groups;
  };

  const left = parseSide(halves[0]);
  if (!left) return null;

  if (halves.length === 1) {
    return left.length === 8 ? left : null;
  }

  const right = parseSide(halves[1]);
  if (!right) return null;

  const missing = 8 - (left.length + right.length);
  if (missing < 1) return null;

  return [...left, ...new Array(missing).fill(0), ...right];
}

export function isLanClientAddress(remoteAddress: string | undefined): boolean {
  const addr = normalizeRemoteAddress(remoteAddress);
  if (!addr) return false;

  const octets = parseStrictIpv4Octets(addr);
  if (octets) {
    const [a, b] = octets;
    if (a === 127) return true; // 127.0.0.0/8 loopback
    if (a === 10) return true; // 10.0.0.0/8 RFC 1918
    if (a === 172 && b >= 16 && b <= 31) return true; // 172.16.0.0/12 RFC 1918
    if (a === 192 && b === 168) return true; // 192.168.0.0/16 RFC 1918
    if (a === 169 && b === 254) return true; // 169.254.0.0/16 link-local
    if (a === 100 && b >= 64 && b <= 127) return true; // 100.64.0.0/10 CGNAT / Tailscale
    return false;
  }

  const groups = parseIpv6Groups(addr);
  if (!groups) return false;

  // ::1 loopback
  if (
    groups[0] === 0 &&
    groups[1] === 0 &&
    groups[2] === 0 &&
    groups[3] === 0 &&
    groups[4] === 0 &&
    groups[5] === 0 &&
    groups[6] === 0 &&
    groups[7] === 1
  ) {
    return true;
  }

  // fc00::/7 Unique Local Address (first hex group 0xfc00..0xfdff)
  if (groups[0] >= 0xfc00 && groups[0] <= 0xfdff) {
    return true;
  }

  // fe80::/10 Link-Local (first hex group 0xfe80..0xfebf)
  if (groups[0] >= 0xfe80 && groups[0] <= 0xfebf) {
    return true;
  }

  return false;
}

export function parseProxyAuthorization(
  headerValue: string | string[] | undefined
): { username: string; password: string } | null {
  const raw = Array.isArray(headerValue) ? headerValue[0] : headerValue;
  if (typeof raw !== 'string') return null;

  const trimmed = raw.trim();
  const match = /^Basic\s+(\S+)$/i.exec(trimmed);
  if (!match) return null;

  const b64Token = match[1];
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(b64Token) || b64Token.length % 4 === 1) {
    return null;
  }

  let decodedBuf: Buffer;
  try {
    decodedBuf = Buffer.from(b64Token, 'base64');
  } catch {
    return null;
  }

  if (decodedBuf.length === 0) return null;
  const normalizedInput = b64Token.replace(/=+$/, '');
  const reencoded = decodedBuf.toString('base64').replace(/=+$/, '');
  if (normalizedInput !== reencoded) {
    return null;
  }

  const decoded = decodedBuf.toString('utf-8');
  const colonIdx = decoded.indexOf(':');
  const rawUser = colonIdx === -1 ? decoded : decoded.slice(0, colonIdx);
  const password = colonIdx === -1 ? '' : decoded.slice(colonIdx + 1);
  const username = rawUser.trim();

  if (!username) return null;

  return { username, password };
}

export function parseConnectTarget(rawTarget: string | undefined): { host: string; port: number } | null {
  if (typeof rawTarget !== 'string') return null;
  const trimmed = rawTarget.trim();
  if (!trimmed || /\s/.test(trimmed)) return null;

  let host: string;
  let port = 443;

  if (trimmed.startsWith('[')) {
    const bracketMatch = /^\[([^\]]+)\](?::(\d+))?$/.exec(trimmed);
    if (!bracketMatch) return null;
    host = bracketMatch[1].trim();
    if (!host || !net.isIPv6(stripIpv6Zone(host))) return null;
    if (bracketMatch[2] !== undefined) {
      const parsedPort = Number(bracketMatch[2]);
      if (!Number.isInteger(parsedPort) || parsedPort < 1 || parsedPort > 65535) return null;
      port = parsedPort;
    }
    return { host, port };
  }

  const firstColon = trimmed.indexOf(':');
  if (firstColon !== -1) {
    const lastColon = trimmed.lastIndexOf(':');
    if (firstColon !== lastColon) {
      return null;
    }
    host = trimmed.slice(0, firstColon);
    const portStr = trimmed.slice(firstColon + 1);
    if (!/^\d+$/.test(portStr)) return null;
    const parsedPort = Number(portStr);
    if (!Number.isInteger(parsedPort) || parsedPort < 1 || parsedPort > 65535) return null;
    port = parsedPort;
  } else {
    host = trimmed;
  }

  if (!host || /[/?#@[\]:\s]/.test(host)) {
    return null;
  }

  return { host, port };
}

export function isForwardProxyRequest(req: http.IncomingMessage): boolean {
  if (!req || req.method === 'CONNECT') return false;
  return typeof req.url === 'string' && /^https?:\/\//i.test(req.url);
}

export interface ForwardProxyAuthOptions {
  lanNoAuth?: boolean;
  secretKey?: string;
  hostManager?: Pick<typeof terminalHostManager, 'resolveCanonicalHostId' | 'getHost' | 'getSession'>;
  rateLimiter?: typeof loginRateLimiter;
}

export type ForwardProxyAuthResult =
  | { ok: true; canonicalHostId: string; isLan: boolean }
  | {
      ok: false;
      status: 404 | 407 | 429 | 502;
      error: string;
      retryAfterSec?: number;
      sendProxyAuthenticate?: boolean;
    };

export function authenticateForwardProxyRequest(
  req: http.IncomingMessage,
  options: ForwardProxyAuthOptions = {}
): ForwardProxyAuthResult {
  const creds = parseProxyAuthorization(req.headers['proxy-authorization']);
  if (!creds) {
    return {
      ok: false,
      status: 407,
      error: 'Proxy authentication required',
      sendProxyAuthenticate: true,
    };
  }

  const lanNoAuth = options.lanNoAuth ?? config.forwardProxyLanNoAuth;
  const secretKey = options.secretKey ?? String(config.adminSecretKey || '');
  const hostManager = options.hostManager ?? terminalHostManager;
  const rateLimiter = options.rateLimiter ?? loginRateLimiter;

  const remoteAddress = req.socket?.remoteAddress;
  const isLan = isLanClientAddress(remoteAddress);
  const clientIp = normalizeRemoteAddress(remoteAddress) || 'unknown';

  const skipPassword = Boolean(lanNoAuth && isLan);
  if (!skipPassword) {
    const rateStatus = rateLimiter.isRateLimited(clientIp);
    if (rateStatus.limited) {
      return {
        ok: false,
        status: 429,
        error: `Too many failed proxy authentication attempts. Retry after ${rateStatus.retryAfterSec}s.`,
        retryAfterSec: rateStatus.retryAfterSec,
      };
    }

    if (secretKey !== '') {
      const valid = safeCompareSecret(creds.password, secretKey);
      if (!valid) {
        rateLimiter.recordFailure(clientIp);
        return {
          ok: false,
          status: 407,
          error: 'Invalid proxy credentials',
          sendProxyAuthenticate: true,
        };
      }
    }

    rateLimiter.clear(clientIp);
  }

  let canonicalHostId = hostManager.resolveCanonicalHostId(creds.username);
  if (!canonicalHostId) {
    try {
      const decodedUser = decodeURIComponent(creds.username).trim();
      if (decodedUser && decodedUser !== creds.username) {
        canonicalHostId = hostManager.resolveCanonicalHostId(decodedUser);
      }
    } catch {
      // Ignore malformed percent-encoding
    }
  }

  if (!canonicalHostId) {
    return {
      ok: false,
      status: 404,
      error: `Host '${creds.username}' not found`,
    };
  }

  const host = hostManager.getHost(canonicalHostId);
  if (!host) {
    return {
      ok: false,
      status: 404,
      error: `Host '${creds.username}' not found`,
    };
  }

  const session = hostManager.getSession(canonicalHostId);
  const agentWs = session?.getAgentWs();
  if (host.status !== 'online' || !agentWs || agentWs.readyState !== 1) {
    return {
      ok: false,
      status: 502,
      error: `Agent '${creds.username}' is offline`,
    };
  }

  return {
    ok: true,
    canonicalHostId,
    isLan,
  };
}

const CONNECT_HIGH_WATERMARK_RESUME_BYTES = 128 * 1024;
const DEFAULT_CONNECT_TIMEOUT_MS = 15000;

const STATUS_REASON_PHRASES: Record<number, string> = {
  400: 'Bad Request',
  403: 'Forbidden',
  404: 'Not Found',
  405: 'Method Not Allowed',
  407: 'Proxy Authentication Required',
  429: 'Too Many Requests',
  502: 'Bad Gateway',
  504: 'Gateway Timeout',
};

function getReasonPhrase(status: number): string {
  return STATUS_REASON_PHRASES[status] || 'Bad Gateway';
}

function writeRawHttpResponse(
  socket: net.Socket,
  status: number,
  reason: string,
  extraHeaders?: Record<string, string>
): void {
  if (!socket || socket.destroyed || !socket.writable) return;
  const lines = [`HTTP/1.1 ${status} ${reason}`];
  if (extraHeaders) {
    for (const [key, value] of Object.entries(extraHeaders)) {
      lines.push(`${key}: ${value}`);
    }
  }
  lines.push('Connection: close', '', '');
  try {
    socket.end(lines.join('\r\n'));
  } catch {
    try {
      socket.destroy();
    } catch {}
  }
}

export interface HttpForwardProxyOptions {
  enabled?: boolean;
  lanNoAuth?: boolean;
  secretKey?: string;
  connectTimeoutMs?: number;
  proxyBridge?: typeof terminalProxyBridge;
  hostManager?: ForwardProxyAuthOptions['hostManager'];
  rateLimiter?: typeof loginRateLimiter;
}

export class HttpForwardProxy {
  private readonly options: HttpForwardProxyOptions;
  private readonly activeConnectSockets = new Set<net.Socket>();

  constructor(options: HttpForwardProxyOptions = {}) {
    this.options = options;
  }

  public getActiveConnectCount(): number {
    return this.activeConnectSockets.size;
  }

  public closeAll(): void {
    for (const socket of Array.from(this.activeConnectSockets)) {
      try {
        socket.destroy();
      } catch {}
    }
    this.activeConnectSockets.clear();
  }

  public handleConnect(req: http.IncomingMessage, clientSocket: net.Socket, head: Buffer): void {
    const enabled = this.options.enabled ?? config.forwardProxyEnabled;
    if (!enabled) {
      writeRawHttpResponse(clientSocket, 405, getReasonPhrase(405));
      return;
    }

    const target = parseConnectTarget(req.url);
    if (!target) {
      writeRawHttpResponse(clientSocket, 400, getReasonPhrase(400));
      return;
    }

    const auth = authenticateForwardProxyRequest(req, {
      lanNoAuth: this.options.lanNoAuth,
      secretKey: this.options.secretKey,
      hostManager: this.options.hostManager,
      rateLimiter: this.options.rateLimiter,
    });

    if (!auth.ok) {
      const extraHeaders: Record<string, string> = {};
      if (auth.sendProxyAuthenticate) {
        extraHeaders['Proxy-Authenticate'] = 'Basic realm="gt-hub"';
      }
      if (auth.status === 429 && auth.retryAfterSec) {
        extraHeaders['Retry-After'] = String(auth.retryAfterSec);
      }
      writeRawHttpResponse(clientSocket, auth.status, getReasonPhrase(auth.status), extraHeaders);
      return;
    }

    if (typeof clientSocket.setNoDelay === 'function') {
      clientSocket.setNoDelay(true);
    }
    if (typeof clientSocket.setKeepAlive === 'function') {
      clientSocket.setKeepAlive(true, 10000);
    }

    this.activeConnectSockets.add(clientSocket);
    clientSocket.pause();

    let established = false;
    let cleaned = false;
    let handle: LocalTcpStreamHandle | null = null;
    let connectTimer: NodeJS.Timeout | null = null;
    let drainTimer: NodeJS.Timeout | null = null;

    const cleanupTimers = () => {
      if (connectTimer) {
        clearTimeout(connectTimer);
        connectTimer = null;
      }
      if (drainTimer) {
        clearInterval(drainTimer);
        drainTimer = null;
      }
    };

    const cleanupAll = () => {
      if (cleaned) return;
      cleaned = true;
      cleanupTimers();
      this.activeConnectSockets.delete(clientSocket);
      handle?.close();
    };

    const startDrainPoll = () => {
      if (drainTimer || cleaned || clientSocket.destroyed) return;
      clientSocket.pause();
      drainTimer = setInterval(() => {
        if (cleaned || clientSocket.destroyed || !handle) {
          if (drainTimer) {
            clearInterval(drainTimer);
            drainTimer = null;
          }
          return;
        }
        if (handle.getBufferedAmount() < CONNECT_HIGH_WATERMARK_RESUME_BYTES) {
          if (drainTimer) {
            clearInterval(drainTimer);
            drainTimer = null;
          }
          if (!clientSocket.destroyed) {
            clientSocket.resume();
          }
        }
      }, 10);
      if (typeof drainTimer.unref === 'function') {
        drainTimer.unref();
      }
    };

    const proxyBridge = this.options.proxyBridge ?? terminalProxyBridge;
    const openRes = proxyBridge.openLocalTcpStream(auth.canonicalHostId, target.host, target.port, {
      onConnected: () => {
        if (cleaned || established || clientSocket.destroyed) return;
        established = true;
        if (connectTimer) {
          clearTimeout(connectTimer);
          connectTimer = null;
        }
        if (!clientSocket.writable || clientSocket.destroyed) {
          cleanupAll();
          return;
        }
        try {
          clientSocket.write('HTTP/1.1 200 Connection Established\r\n\r\n');
        } catch {
          cleanupAll();
          if (!clientSocket.destroyed) clientSocket.destroy();
          return;
        }
        if (head && head.length > 0 && handle) {
          const ok = handle.write(head);
          if (!ok) {
            startDrainPoll();
            return;
          }
        }
        if (!cleaned && !clientSocket.destroyed) {
          clientSocket.resume();
        }
      },
      onData: (payload: Buffer) => {
        if (cleaned || clientSocket.destroyed || !clientSocket.writable) return;
        try {
          clientSocket.write(payload);
        } catch {}
      },
      onClose: (error?: string, code?: string) => {
        if (cleaned) return;
        cleaned = true;
        cleanupTimers();
        this.activeConnectSockets.delete(clientSocket);
        if (!established) {
          let status = 502;
          if (code === 'ETIMEDOUT') status = 504;
          else if (code === 'EACCES') status = 403;
          writeRawHttpResponse(clientSocket, status, getReasonPhrase(status));
        } else if (!clientSocket.destroyed) {
          if (error || !clientSocket.writable) {
            clientSocket.destroy();
          } else {
            clientSocket.end();
          }
        }
      },
    });

    if (!openRes.ok) {
      cleaned = true;
      this.activeConnectSockets.delete(clientSocket);
      writeRawHttpResponse(clientSocket, openRes.status, getReasonPhrase(openRes.status));
      return;
    }

    handle = openRes.handle;

    const timeoutMs = this.options.connectTimeoutMs ?? DEFAULT_CONNECT_TIMEOUT_MS;
    connectTimer = setTimeout(() => {
      if (established || cleaned) return;
      cleaned = true;
      cleanupTimers();
      this.activeConnectSockets.delete(clientSocket);
      handle?.close();
      writeRawHttpResponse(clientSocket, 504, getReasonPhrase(504));
    }, timeoutMs);
    if (typeof connectTimer.unref === 'function') {
      connectTimer.unref();
    }

    clientSocket.on('data', (chunk: Buffer) => {
      if (!established || cleaned || !handle) return;
      const ok = handle.write(chunk);
      if (!ok) {
        startDrainPoll();
      }
    });

    clientSocket.once('end', () => {
      cleanupAll();
      if (!clientSocket.destroyed) {
        try {
          clientSocket.end();
        } catch {}
      }
    });

    clientSocket.once('close', cleanupAll);
    clientSocket.once('error', () => {
      cleanupAll();
      if (!clientSocket.destroyed) {
        try {
          clientSocket.destroy();
        } catch {}
      }
    });
  }

  public handleHttpRequest(req: http.IncomingMessage, res: http.ServerResponse): void {
    const enabled = this.options.enabled ?? config.forwardProxyEnabled;
    if (!enabled) {
      res.writeHead(400, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ error: 'HTTP forward proxy is disabled' }));
      return;
    }

    let parsedUrl: URL;
    try {
      parsedUrl = new URL(req.url || '');
    } catch {
      res.writeHead(400, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ error: 'Invalid forward proxy target URL' }));
      return;
    }

    if (parsedUrl.protocol !== 'http:' && parsedUrl.protocol !== 'https:') {
      res.writeHead(400, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ error: 'Forward proxy target URL must use http: or https:' }));
      return;
    }

    const auth = authenticateForwardProxyRequest(req, {
      lanNoAuth: this.options.lanNoAuth,
      secretKey: this.options.secretKey,
      hostManager: this.options.hostManager,
      rateLimiter: this.options.rateLimiter,
    });

    if (!auth.ok) {
      const headers: Record<string, string> = { 'Content-Type': 'application/json' };
      if (auth.sendProxyAuthenticate) {
        headers['Proxy-Authenticate'] = 'Basic realm="gt-hub"';
      }
      if (auth.status === 429 && auth.retryAfterSec) {
        headers['Retry-After'] = String(auth.retryAfterSec);
      }
      res.writeHead(auth.status, headers);
      res.end(JSON.stringify({ error: auth.error }));
      return;
    }

    const proxyBridge = this.options.proxyBridge ?? terminalProxyBridge;
    proxyBridge.handleHttpProxyRequest(req, res, {
      hostId: auth.canonicalHostId,
      targetUrl: parsedUrl.toString(),
      preserveCustomHeaders: true,
    });
  }
}

export function createHubHttpRequestHandler(
  appHandler: http.RequestListener,
  forwardProxy: HttpForwardProxy
): http.RequestListener {
  return (req, res) => {
    if (isForwardProxyRequest(req)) {
      forwardProxy.handleHttpRequest(req, res);
      return;
    }
    appHandler(req, res);
  };
}

export function setupHttpForwardProxy(
  server: http.Server,
  forwardProxyOrOptions?: HttpForwardProxy | HttpForwardProxyOptions
): HttpForwardProxy {
  const proxy =
    forwardProxyOrOptions instanceof HttpForwardProxy
      ? forwardProxyOrOptions
      : new HttpForwardProxy(forwardProxyOrOptions);
  server.on('connect', (req, clientSocket, head) => {
    proxy.handleConnect(req, clientSocket as net.Socket, head);
  });
  return proxy;
}
