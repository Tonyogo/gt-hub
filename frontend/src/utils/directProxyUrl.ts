function stripBracketsAndZone(hostname: string): string {
  let normalized = hostname.trim().toLowerCase();
  if (normalized.startsWith('[') && normalized.endsWith(']')) {
    normalized = normalized.slice(1, -1);
  }
  const zoneIdx = normalized.indexOf('%');
  if (zoneIdx !== -1) {
    normalized = normalized.slice(0, zoneIdx);
  }
  if (normalized.startsWith('::ffff:')) {
    normalized = normalized.slice(7);
  }
  return normalized;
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

export function isLanHostname(hostname: string): boolean {
  if (!hostname || typeof hostname !== 'string') return false;
  const normalized = stripBracketsAndZone(hostname);
  if (!normalized) return false;

  if (normalized === 'localhost' || normalized === '::1') {
    return true;
  }

  const octets = parseStrictIpv4Octets(normalized);
  if (octets) {
    const [a, b] = octets;
    if (a === 127) return true; // 127.0.0.0/8
    if (a === 10) return true; // 10.0.0.0/8
    if (a === 172 && b >= 16 && b <= 31) return true; // 172.16.0.0/12
    if (a === 192 && b === 168) return true; // 192.168.0.0/16
    if (a === 169 && b === 254) return true; // 169.254.0.0/16
    if (a === 100 && b >= 64 && b <= 127) return true; // 100.64.0.0/10
    return false;
  }

  // IPv6 ULA (fc00::/7) and Link-Local (fe80::/10)
  if (normalized.includes(':')) {
    const firstGroup = normalized.split(':')[0];
    if (/^[0-9a-f]{1,4}$/.test(firstGroup)) {
      const val = parseInt(firstGroup, 16);
      if ((val >= 0xfc00 && val <= 0xfdff) || (val >= 0xfe80 && val <= 0xfebf)) {
        return true;
      }
    }
  }

  return false;
}

export function buildDirectProxyUrl(options: {
  hostId: string;
  host: string;
  hostname: string;
  adminKey?: string;
}): { url: string; displayUrl: string; isLan: boolean } {
  const isLan = isLanHostname(options.hostname);
  const encodedUser = encodeURIComponent(options.hostId);
  const key = options.adminKey;

  if (isLan || !key) {
    const url = `http://${encodedUser}@${options.host}`;
    return { url, displayUrl: url, isLan };
  }

  const url = `http://${encodedUser}:${encodeURIComponent(key)}@${options.host}`;
  const displayUrl = `http://${encodedUser}:***@${options.host}`;
  return { url, displayUrl, isLan };
}

export function buildDirectProxyExportCommand(options: {
  hostId: string;
  host: string;
  hostname: string;
  adminKey?: string;
}): { command: string; displayCommand: string; isLan: boolean } {
  const { url, displayUrl, isLan } = buildDirectProxyUrl(options);
  return {
    command: `export http_proxy="${url}" https_proxy="${url}"`,
    displayCommand: `export http_proxy="${displayUrl}" https_proxy="${displayUrl}"`,
    isLan,
  };
}
