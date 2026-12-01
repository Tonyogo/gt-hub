import crypto from 'crypto';
import fs from 'fs';
import path from 'path';

export const SUPPORTED_RELEASE_PLATFORMS = [
  'linux-x64',
  'linux-arm64',
  'darwin-arm64',
  'darwin-x64',
  'win32-x64',
] as const;

export const DEFAULT_CLIENT_REPO = 'Tonyogo/gt-client';
export const MAX_ASSET_BYTES = 100 * 1024 * 1024; // 100 MiB
export const UPSTREAM_TIMEOUT_MS = 60_000;
export const DEFAULT_MANIFEST_TIMEOUT_MS = 8_000;
export const MAX_REDIRECTS = 5;
export const DEFAULT_MANIFEST_TTL_MS = 300_000;

const REPO_REGEX = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
const VERSION_TAG_REGEX = /^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$/;
const ASSET_REGEX =
  /^gt-(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)-(linux-x64|linux-arm64|darwin-arm64|darwin-x64|win32-x64)\.(tar\.gz|zip)$/;

export interface GtReleaseManifest {
  repo: string;
  tag: string;
  version: string;
  platforms: readonly string[];
  cached: string[];
}

export interface GtReleaseServiceOptions {
  repo?: string;
  pinnedVersion?: string;
  cacheDir?: string;
  manifestTtlMs?: number;
  manifestTimeoutMs?: number;
  githubToken?: string;
  fetchImpl?: typeof fetch;
}

export interface EnsureReleaseAssetResult {
  filePath: string;
  tag: string;
  asset: string;
  contentType: string;
  immutable: boolean;
}

export class GtReleaseError extends Error {
  readonly statusCode: number;

  constructor(message: string, statusCode = 500) {
    super(message);
    this.name = 'GtReleaseError';
    this.statusCode = statusCode;
  }
}

export function validateClientRepo(raw?: string): string {
  const trimmed = (raw || '').trim();
  if (!trimmed) {
    return DEFAULT_CLIENT_REPO;
  }
  if (!REPO_REGEX.test(trimmed)) {
    throw new GtReleaseError('Invalid client repository specification', 400);
  }
  const [owner, repo] = trimmed.split('/');
  if (!owner || !repo || owner === '.' || owner === '..' || repo === '.' || repo === '..' || trimmed.includes('..')) {
    throw new GtReleaseError('Invalid client repository specification', 400);
  }
  return trimmed;
}

export function validateReleaseVersion(raw: string): string {
  const trimmed = (raw || '').trim();
  if (trimmed === 'latest') {
    return 'latest';
  }
  if (!trimmed || trimmed.includes('..') || !VERSION_TAG_REGEX.test(trimmed)) {
    throw new GtReleaseError('Invalid release version tag', 400);
  }
  return trimmed;
}

export function validateReleaseAsset(raw: string, expectedTag?: string): string {
  const trimmed = (raw || '').trim();
  if (trimmed === 'SHA256SUMS.txt') {
    return 'SHA256SUMS.txt';
  }
  if (!trimmed || trimmed.includes('..') || trimmed.includes('/') || trimmed.includes('\\')) {
    throw new GtReleaseError('Invalid release asset filename', 400);
  }
  const match = trimmed.match(ASSET_REGEX);
  if (!match) {
    throw new GtReleaseError('Unsupported release asset filename', 400);
  }
  if (expectedTag && expectedTag !== 'latest') {
    const expectedVersion = expectedTag.replace(/^v/, '');
    if (match[1] !== expectedVersion) {
      throw new GtReleaseError('Release asset version does not match tag', 400);
    }
  }
  return trimmed;
}

export function isAllowedUpstreamUrl(rawUrl: string): boolean {
  try {
    const parsed = new URL(rawUrl);
    if (parsed.protocol !== 'https:') {
      return false;
    }
    if (parsed.username || parsed.password) {
      return false;
    }
    const host = parsed.hostname.toLowerCase();
    if (host === 'github.com' || host === 'api.github.com') {
      return true;
    }
    const suffix = '.githubusercontent.com';
    return host.length > suffix.length && host.endsWith(suffix);
  } catch {
    return false;
  }
}

export function parseChecksumForAsset(sumsContent: string, asset: string): string | null {
  const lines = sumsContent.split(/\r?\n/);
  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (!line || line.startsWith('#')) {
      continue;
    }
    const match = line.match(/^([a-fA-F0-9]{64})\s+[*]?(.+)$/);
    if (!match) {
      continue;
    }
    const digest = match[1].toLowerCase();
    const target = match[2].trim().replace(/^\.\//, '');
    if (target === asset || path.posix.basename(target) === asset) {
      return digest;
    }
  }
  return null;
}

function compareSemverDesc(a: string, b: string): number {
  const ma = a.match(VERSION_TAG_REGEX);
  const mb = b.match(VERSION_TAG_REGEX);
  if (!ma || !mb) {
    return b.localeCompare(a);
  }
  for (let i = 1; i <= 3; i++) {
    const diff = parseInt(mb[i], 10) - parseInt(ma[i], 10);
    if (diff !== 0) {
      return diff;
    }
  }
  const preA = ma[4] || '';
  const preB = mb[4] || '';
  if (!preA && preB) return -1;
  if (preA && !preB) return 1;
  return preB.localeCompare(preA);
}

function getContentTypeForAsset(asset: string): string {
  if (asset === 'SHA256SUMS.txt') {
    return 'text/plain; charset=utf-8';
  }
  if (asset.endsWith('.zip')) {
    return 'application/zip';
  }
  return 'application/gzip';
}

function isRedirectStatus(status: number): boolean {
  return status === 301 || status === 302 || status === 303 || status === 307 || status === 308;
}

export class GtReleaseService {
  private readonly repo: string;
  private readonly configuredVersion: string;
  private readonly cacheDir: string;
  private readonly manifestTtlMs: number;
  private readonly manifestTimeoutMs: number;
  private readonly githubToken?: string;
  private readonly fetchImpl: typeof fetch;

  private latestCache: { tag: string; expiresAt: number } | null = null;
  private inFlightManifest: Promise<string> | null = null;
  private readonly inFlightDownloads = new Map<string, Promise<string>>();

  constructor(options: GtReleaseServiceOptions = {}) {
    if (options.repo !== undefined) {
      this.repo = validateClientRepo(options.repo);
    } else {
      try {
        this.repo = validateClientRepo(process.env.GT_CLIENT_REPO);
      } catch {
        this.repo = DEFAULT_CLIENT_REPO;
      }
    }

    if (options.pinnedVersion !== undefined) {
      this.configuredVersion = validateReleaseVersion(options.pinnedVersion);
    } else {
      try {
        this.configuredVersion = validateReleaseVersion(process.env.GT_CLIENT_VERSION || 'latest');
      } catch {
        this.configuredVersion = 'latest';
      }
    }

    this.cacheDir = path.resolve(
      options.cacheDir || process.env.GT_CLIENT_CACHE_DIR?.trim() || path.join(process.cwd(), 'data', 'gt-releases')
    );

    const envTtl = Number(process.env.GT_CLIENT_MANIFEST_TTL_MS);
    this.manifestTtlMs =
      options.manifestTtlMs !== undefined
        ? options.manifestTtlMs
        : Number.isFinite(envTtl) && envTtl >= 0
          ? envTtl
          : DEFAULT_MANIFEST_TTL_MS;

    const envManifestTimeout = Number(process.env.GT_CLIENT_MANIFEST_TIMEOUT_MS);
    this.manifestTimeoutMs =
      options.manifestTimeoutMs !== undefined
        ? options.manifestTimeoutMs
        : Number.isFinite(envManifestTimeout) && envManifestTimeout > 0
          ? envManifestTimeout
          : DEFAULT_MANIFEST_TIMEOUT_MS;

    const rawToken = options.githubToken !== undefined ? options.githubToken : process.env.GT_GITHUB_TOKEN;
    this.githubToken = rawToken && rawToken.trim() ? rawToken.trim() : undefined;
    this.fetchImpl = options.fetchImpl || globalThis.fetch.bind(globalThis);
  }

  getRepo(): string {
    return this.repo;
  }

  getConfiguredVersion(): string {
    return this.configuredVersion;
  }

  clearMemoryCache(): void {
    this.latestCache = null;
    this.inFlightManifest = null;
  }

  private buildSafeCachePath(tag: string, asset: string): string {
    const cacheRoot = path.resolve(this.cacheDir);
    const tagDir = path.resolve(cacheRoot, tag);
    const filePath = path.resolve(tagDir, asset);
    if (!tagDir.startsWith(cacheRoot + path.sep) || !filePath.startsWith(tagDir + path.sep)) {
      throw new GtReleaseError('Invalid cache path', 400);
    }
    return filePath;
  }

  private listCachedAssets(tag: string): string[] {
    try {
      const tagDir = path.resolve(this.cacheDir, tag);
      if (!tagDir.startsWith(path.resolve(this.cacheDir) + path.sep)) {
        return [];
      }
      if (!fs.existsSync(tagDir)) {
        return [];
      }
      const entries = fs.readdirSync(tagDir, { withFileTypes: true });
      const valid: string[] = [];
      for (const entry of entries) {
        if (!entry.isFile() || entry.name.startsWith('.') || entry.name.endsWith('.tmp')) {
          continue;
        }
        try {
          validateReleaseAsset(entry.name, tag);
          valid.push(entry.name);
        } catch {
          // Ignore unrecognized files
        }
      }
      return valid.sort();
    } catch {
      return [];
    }
  }

  private findHighestCachedTag(): string | null {
    try {
      if (!fs.existsSync(this.cacheDir)) {
        return null;
      }
      const entries = fs.readdirSync(this.cacheDir, { withFileTypes: true });
      const candidateTags: string[] = [];
      for (const entry of entries) {
        if (!entry.isDirectory()) {
          continue;
        }
        try {
          const tag = validateReleaseVersion(entry.name);
          if (tag === 'latest') {
            continue;
          }
          const cached = this.listCachedAssets(tag);
          const hasArchive = cached.some((name) => name !== 'SHA256SUMS.txt');
          if (hasArchive) {
            candidateTags.push(tag);
          }
        } catch {
          // Ignore non-tag directories
        }
      }
      if (candidateTags.length === 0) {
        return null;
      }
      candidateTags.sort(compareSemverDesc);
      return candidateTags[0];
    } catch {
      return null;
    }
  }

  private buildHeadersForUrl(rawUrl: string, extraHeaders: Record<string, string> = {}): Record<string, string> {
    const headers: Record<string, string> = {
      'User-Agent': 'gt-hub',
      ...extraHeaders,
    };
    if (this.githubToken) {
      try {
        const host = new URL(rawUrl).hostname.toLowerCase();
        if (host === 'github.com' || host === 'api.github.com') {
          headers['Authorization'] = `Bearer ${this.githubToken}`;
        }
      } catch {
        // Ignore invalid URL here; caller validates
      }
    }
    return headers;
  }

  private async fetchWithTimeout(
    rawUrl: string,
    init: RequestInit,
    timeoutMs: number = UPSTREAM_TIMEOUT_MS
  ): Promise<Response> {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeoutMs);
    try {
      return await this.fetchImpl(rawUrl, {
        ...init,
        signal: controller.signal,
      });
    } finally {
      clearTimeout(timer);
    }
  }

  private async fetchFollowingSafeRedirects(initialUrl: string, acceptHeader?: string): Promise<Response> {
    let currentUrl = initialUrl;

    for (let hop = 0; hop <= MAX_REDIRECTS; hop++) {
      if (!isAllowedUpstreamUrl(currentUrl)) {
        throw new GtReleaseError(`Disallowed upstream URL: ${currentUrl}`, 502);
      }

      const headers = this.buildHeadersForUrl(
        currentUrl,
        acceptHeader ? { Accept: acceptHeader } : {}
      );

      let res: Response;
      try {
        res = await this.fetchWithTimeout(currentUrl, {
          method: 'GET',
          redirect: 'manual',
          headers,
        });
      } catch (err: any) {
        if (err instanceof GtReleaseError) {
          throw err;
        }
        throw new GtReleaseError(`Upstream fetch failed: ${err?.message || 'network error'}`, 502);
      }

      if (isRedirectStatus(res.status)) {
        try {
          await res.body?.cancel?.();
        } catch {
          // Ignore cancel error
        }
        const location = res.headers.get('location');
        if (!location) {
          throw new GtReleaseError('Upstream redirect missing Location header', 502);
        }
        let nextUrl: string;
        try {
          nextUrl = new URL(location, currentUrl).toString();
        } catch {
          throw new GtReleaseError('Invalid upstream redirect URL', 502);
        }
        if (!isAllowedUpstreamUrl(nextUrl)) {
          throw new GtReleaseError('Upstream redirected to disallowed host', 502);
        }
        currentUrl = nextUrl;
        continue;
      }

      return res;
    }

    throw new GtReleaseError('Too many upstream redirects', 502);
  }

  private async resolveLatestTagFromUpstream(): Promise<string> {
    // Strategy 1: GitHub /releases/latest 302 Location header (no API rate limit consumed)
    const releaseLatestUrl = `https://github.com/${this.repo}/releases/latest`;
    if (isAllowedUpstreamUrl(releaseLatestUrl)) {
      try {
        const res = await this.fetchWithTimeout(
          releaseLatestUrl,
          {
            method: 'GET',
            redirect: 'manual',
            headers: this.buildHeadersForUrl(releaseLatestUrl),
          },
          this.manifestTimeoutMs
        );
        try {
          await res.body?.cancel?.();
        } catch {
          // Ignore
        }
        if (isRedirectStatus(res.status)) {
          const location = res.headers.get('location') || '';
          const match = location.match(/\/releases\/tag\/(v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?:[?#]|$)/);
          if (match) {
            return validateReleaseVersion(match[1]);
          }
        }
      } catch {
        // Fall through to REST API
      }
    }

    // Strategy 2: GitHub REST API /repos/:repo/releases/latest
    const apiUrl = `https://api.github.com/repos/${this.repo}/releases/latest`;
    try {
      const res = await this.fetchWithTimeout(
        apiUrl,
        {
          method: 'GET',
          redirect: 'manual',
          headers: this.buildHeadersForUrl(apiUrl, { Accept: 'application/vnd.github+json' }),
        },
        this.manifestTimeoutMs
      );
      if (res.ok) {
        const data = (await res.json()) as { tag_name?: unknown };
        if (typeof data?.tag_name === 'string') {
          return validateReleaseVersion(data.tag_name);
        }
      }
    } catch {
      // Fall through to offline fallback
    }

    // Strategy 3: Offline local cache directory scan (highest semver with valid archive)
    const offlineTag = this.findHighestCachedTag();
    if (offlineTag) {
      return offlineTag;
    }

    // Strategy 4: Stale in-memory cache fallback if any
    if (this.latestCache) {
      return this.latestCache.tag;
    }

    throw new GtReleaseError('Unable to resolve latest gt-client release', 502);
  }

  async resolveLatestManifest(): Promise<GtReleaseManifest> {
    let tag: string;

    if (this.configuredVersion !== 'latest') {
      tag = this.configuredVersion;
    } else if (this.latestCache && Date.now() < this.latestCache.expiresAt) {
      tag = this.latestCache.tag;
    } else {
      if (!this.inFlightManifest) {
        this.inFlightManifest = this.resolveLatestTagFromUpstream()
          .then((resolvedTag) => {
            this.latestCache = {
              tag: resolvedTag,
              expiresAt: Date.now() + this.manifestTtlMs,
            };
            return resolvedTag;
          })
          .finally(() => {
            this.inFlightManifest = null;
          });
      }
      tag = await this.inFlightManifest;
    }

    return {
      repo: this.repo,
      tag,
      version: tag.replace(/^v/, ''),
      platforms: SUPPORTED_RELEASE_PLATFORMS,
      cached: this.listCachedAssets(tag),
    };
  }

  private async downloadAndVerifyAsset(
    tag: string,
    asset: string,
    filePath: string,
    expectedSha256: string | null
  ): Promise<string> {
    const tagDir = path.dirname(filePath);
    await fs.promises.mkdir(tagDir, { recursive: true });

    const downloadUrl = `https://github.com/${this.repo}/releases/download/${tag}/${asset}`;
    const res = await this.fetchFollowingSafeRedirects(downloadUrl);

    if (!res.ok) {
      try {
        await res.body?.cancel?.();
      } catch {
        // Ignore
      }
      throw new GtReleaseError(`Upstream returned HTTP ${res.status} for ${tag}/${asset}`, 502);
    }

    const contentLengthHeader = res.headers.get('content-length');
    if (contentLengthHeader) {
      const declaredSize = Number(contentLengthHeader);
      if (Number.isFinite(declaredSize) && declaredSize > MAX_ASSET_BYTES) {
        try {
          await res.body?.cancel?.();
        } catch {
          // Ignore
        }
        throw new GtReleaseError(`Upstream asset exceeds max size (${MAX_ASSET_BYTES} bytes)`, 502);
      }
    }

    const tmpPath = path.join(tagDir, `.${asset}.${process.pid}.${Math.random().toString(36).slice(2, 10)}.tmp`);
    const hash = crypto.createHash('sha256');
    let totalBytes = 0;

    const writeStream = fs.createWriteStream(tmpPath, { flags: 'wx', mode: 0o644 });

    const writeChunk = (chunk: Uint8Array): Promise<void> => {
      totalBytes += chunk.byteLength;
      if (totalBytes > MAX_ASSET_BYTES) {
        return Promise.reject(new GtReleaseError(`Upstream asset exceeds max size (${MAX_ASSET_BYTES} bytes)`, 502));
      }
      hash.update(chunk);
      if (writeStream.write(chunk)) {
        return Promise.resolve();
      }
      return new Promise<void>((resolve, reject) => {
        const onDrain = () => {
          writeStream.off('error', onError);
          resolve();
        };
        const onError = (err: Error) => {
          writeStream.off('drain', onDrain);
          reject(err);
        };
        writeStream.once('drain', onDrain);
        writeStream.once('error', onError);
      });
    };

    try {
      if (res.body && typeof (res.body as ReadableStream<Uint8Array>).getReader === 'function') {
        const reader = (res.body as ReadableStream<Uint8Array>).getReader();
        while (true) {
          const { done, value } = await reader.read();
          if (done) {
            break;
          }
          if (value && value.byteLength > 0) {
            await writeChunk(value);
          }
        }
      } else {
        const buf = Buffer.from(await res.arrayBuffer());
        if (buf.byteLength > 0) {
          await writeChunk(buf);
        }
      }

      await new Promise<void>((resolve, reject) => {
        writeStream.once('error', reject);
        writeStream.end(() => resolve());
      });

      if (totalBytes === 0) {
        throw new GtReleaseError(`Upstream returned empty asset for ${tag}/${asset}`, 502);
      }

      if (expectedSha256) {
        const actualSha256 = hash.digest('hex').toLowerCase();
        if (actualSha256 !== expectedSha256.toLowerCase()) {
          throw new GtReleaseError(
            `SHA-256 checksum mismatch for ${tag}/${asset}: expected ${expectedSha256}, got ${actualSha256}`,
            502
          );
        }
      }

      await fs.promises.rename(tmpPath, filePath);
      return filePath;
    } catch (err: any) {
      writeStream.destroy();
      await fs.promises.unlink(tmpPath).catch(() => {});
      if (err instanceof GtReleaseError) {
        throw err;
      }
      throw new GtReleaseError(`Failed to cache release asset ${tag}/${asset}: ${err?.message || 'unknown error'}`, 502);
    }
  }

  async ensureReleaseAsset(versionParam: string, assetParam: string): Promise<EnsureReleaseAssetResult> {
    const validatedVersion = validateReleaseVersion(versionParam);
    let tag: string;
    if (validatedVersion === 'latest') {
      if (this.configuredVersion !== 'latest') {
        tag = this.configuredVersion;
      } else {
        const manifest = await this.resolveLatestManifest();
        tag = manifest.tag;
      }
    } else {
      tag = validatedVersion;
    }

    const asset = validateReleaseAsset(assetParam, tag);
    const filePath = this.buildSafeCachePath(tag, asset);
    const contentType = getContentTypeForAsset(asset);
    const immutable = validatedVersion !== 'latest' && asset !== 'SHA256SUMS.txt';

    try {
      const stat = await fs.promises.stat(filePath);
      if (stat.isFile() && stat.size > 0) {
        return { filePath, tag, asset, contentType, immutable };
      }
    } catch {
      // Cache miss; proceed to fetch
    }

    let expectedSha256: string | null = null;
    if (asset !== 'SHA256SUMS.txt') {
      const sumsResult = await this.ensureReleaseAsset(tag, 'SHA256SUMS.txt');
      const sumsContent = await fs.promises.readFile(sumsResult.filePath, 'utf8');
      expectedSha256 = parseChecksumForAsset(sumsContent, asset);
      if (!expectedSha256) {
        throw new GtReleaseError(`Missing SHA-256 checksum entry for ${asset} in ${tag}/SHA256SUMS.txt`, 502);
      }
    }

    const flightKey = `${tag}/${asset}`;
    let flight = this.inFlightDownloads.get(flightKey);
    if (!flight) {
      flight = this.downloadAndVerifyAsset(tag, asset, filePath, expectedSha256).finally(() => {
        this.inFlightDownloads.delete(flightKey);
      });
      this.inFlightDownloads.set(flightKey, flight);
    }

    await flight;
    return { filePath, tag, asset, contentType, immutable };
  }
}

export const gtReleaseService = new GtReleaseService();
