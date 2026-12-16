import http from 'http';
import net from 'net';
import config from '../../../config/default';
import { safeCompareSecret } from '../../shared/utils/security';
import { loginRateLimiter } from '../../server/modules/auth/rateLimiter';
import { terminalHostManager } from './terminalHostManager';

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
