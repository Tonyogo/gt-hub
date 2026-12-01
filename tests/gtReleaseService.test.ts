import fs from 'fs';
import os from 'os';
import path from 'path';
import crypto from 'crypto';
import {
  GtReleaseService,
  GtReleaseError,
  SUPPORTED_RELEASE_PLATFORMS,
  validateClientRepo,
  validateReleaseVersion,
  validateReleaseAsset,
  isAllowedUpstreamUrl,
  parseChecksumForAsset,
} from '../src/server/modules/download/gtReleaseService';

function sha256(buf: Buffer | string): string {
  return crypto.createHash('sha256').update(buf).digest('hex');
}

function makeMockResponse(
  status: number,
  body: Buffer | string | null,
  headers: Record<string, string> = {}
): Response {
  const headerMap = new Map<string, string>();
  for (const [k, v] of Object.entries(headers)) {
    headerMap.set(k.toLowerCase(), v);
  }
  const buf = body === null ? null : Buffer.isBuffer(body) ? body : Buffer.from(body, 'utf8');

  return {
    ok: status >= 200 && status < 300,
    status,
    headers: {
      get: (name: string) => headerMap.get(name.toLowerCase()) ?? null,
    },
    body: buf
      ? new ReadableStream({
          start(controller) {
            controller.enqueue(new Uint8Array(buf));
            controller.close();
          },
        })
      : null,
    arrayBuffer: async () => (buf ? buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength) : new ArrayBuffer(0)),
    text: async () => (buf ? buf.toString('utf8') : ''),
    json: async () => JSON.parse(buf ? buf.toString('utf8') : '{}'),
  } as unknown as Response;
}

describe('GtReleaseService unit tests', () => {
  let tempDir: string;

  beforeEach(() => {
    tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'gt-release-test-'));
  });

  afterEach(() => {
    fs.rmSync(tempDir, { recursive: true, force: true });
  });

  describe('validators & helpers', () => {
    it('validateClientRepo accepts valid owner/repo and defaults/rejects malformed specs', () => {
      expect(validateClientRepo()).toBe('Tonyogo/gt-client');
      expect(validateClientRepo('')).toBe('Tonyogo/gt-client');
      expect(validateClientRepo('Tonyogo/gt-client')).toBe('Tonyogo/gt-client');
      expect(validateClientRepo('my-org.1/gt_client-rs')).toBe('my-org.1/gt_client-rs');

      expect(() => validateClientRepo('../evil')).toThrow(GtReleaseError);
      expect(() => validateClientRepo('owner/..')).toThrow(GtReleaseError);
      expect(() => validateClientRepo('has space/repo')).toThrow(GtReleaseError);
      expect(() => validateClientRepo('noslash')).toThrow(GtReleaseError);
      expect(() => validateClientRepo('a/b/c')).toThrow(GtReleaseError);
    });

    it('validateReleaseVersion accepts latest and semver tags and rejects traversal/invalid tags', () => {
      expect(validateReleaseVersion('latest')).toBe('latest');
      expect(validateReleaseVersion('v0.1.0')).toBe('v0.1.0');
      expect(validateReleaseVersion('v1.2.3-rc.1')).toBe('v1.2.3-rc.1');

      expect(() => validateReleaseVersion('../etc')).toThrow(GtReleaseError);
      expect(() => validateReleaseVersion('v1.0.0/../../x')).toThrow(GtReleaseError);
      expect(() => validateReleaseVersion('main')).toThrow(GtReleaseError);
      expect(() => validateReleaseVersion('0.1.0')).toThrow(GtReleaseError);
      expect(() => validateReleaseVersion('')).toThrow(GtReleaseError);
    });

    it('validateReleaseAsset enforces strict naming and tag-version alignment', () => {
      expect(validateReleaseAsset('SHA256SUMS.txt')).toBe('SHA256SUMS.txt');
      expect(validateReleaseAsset('SHA256SUMS.txt', 'v0.1.0')).toBe('SHA256SUMS.txt');
      expect(validateReleaseAsset('gt-0.1.0-linux-x64.tar.gz')).toBe('gt-0.1.0-linux-x64.tar.gz');
      expect(validateReleaseAsset('gt-0.1.0-linux-x64.tar.gz', 'v0.1.0')).toBe('gt-0.1.0-linux-x64.tar.gz');
      expect(validateReleaseAsset('gt-0.1.0-win32-x64.zip', 'v0.1.0')).toBe('gt-0.1.0-win32-x64.zip');
      expect(validateReleaseAsset('gt-1.0.0-beta.1-darwin-arm64.tar.gz', 'v1.0.0-beta.1')).toBe(
        'gt-1.0.0-beta.1-darwin-arm64.tar.gz'
      );

      expect(() => validateReleaseAsset('../passwd')).toThrow(GtReleaseError);
      expect(() => validateReleaseAsset('gt-0.1.0-linux-x64.tar.gz?x=1')).toThrow(GtReleaseError);
      expect(() => validateReleaseAsset('gt-0.2.0-linux-x64.tar.gz', 'v0.1.0')).toThrow(GtReleaseError);
      expect(() => validateReleaseAsset('gt-0.1.0-freebsd-x64.tar.gz')).toThrow(GtReleaseError);
      expect(() => validateReleaseAsset('gt-0.1.0-linux-x64.exe')).toThrow(GtReleaseError);
    });

    it('isAllowedUpstreamUrl allows only HTTPS GitHub & GitHubusercontent hosts', () => {
      expect(isAllowedUpstreamUrl('https://github.com/Tonyogo/gt-client/releases/latest')).toBe(true);
      expect(isAllowedUpstreamUrl('https://api.github.com/repos/Tonyogo/gt-client/releases/latest')).toBe(true);
      expect(isAllowedUpstreamUrl('https://objects.githubusercontent.com/github-production-release-asset/123')).toBe(
        true
      );
      expect(isAllowedUpstreamUrl('https://release-assets.githubusercontent.com/some/path')).toBe(true);

      expect(isAllowedUpstreamUrl('http://github.com/Tonyogo/gt-client')).toBe(false);
      expect(isAllowedUpstreamUrl('https://evil.com/gt.tar.gz')).toBe(false);
      expect(isAllowedUpstreamUrl('http://169.254.169.254/latest/meta-data/')).toBe(false);
      expect(isAllowedUpstreamUrl('https://github.com.evil.com/asset')).toBe(false);
      expect(isAllowedUpstreamUrl('https://user:pass@github.com/asset')).toBe(false);
      expect(isAllowedUpstreamUrl('not-a-url')).toBe(false);
    });

    it('parseChecksumForAsset extracts matching sha256 digest', () => {
      const hash1 = 'a'.repeat(64);
      const hash2 = 'b'.repeat(64);
      const sums = [
        `${hash1}  gt-0.1.0-linux-x64.tar.gz`,
        `${hash2}  ./gt-0.1.0-win32-x64.zip`,
        '',
      ].join('\n');

      expect(parseChecksumForAsset(sums, 'gt-0.1.0-linux-x64.tar.gz')).toBe(hash1);
      expect(parseChecksumForAsset(sums, 'gt-0.1.0-win32-x64.zip')).toBe(hash2);
      expect(parseChecksumForAsset(sums, 'gt-0.1.0-darwin-arm64.tar.gz')).toBeNull();
    });
  });

  describe('resolveLatestManifest', () => {
    it('returns pinned version immediately without calling fetch', async () => {
      const fetchMock = jest.fn();
      const service = new GtReleaseService({
        repo: 'Tonyogo/gt-client',
        pinnedVersion: 'v0.1.0',
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const manifest = await service.resolveLatestManifest();
      expect(manifest).toEqual({
        repo: 'Tonyogo/gt-client',
        tag: 'v0.1.0',
        version: '0.1.0',
        platforms: SUPPORTED_RELEASE_PLATFORMS,
        cached: [],
      });
      expect(fetchMock).not.toHaveBeenCalled();
    });

    it('parses GitHub 302 Location header and caches within manifestTtlMs', async () => {
      const fetchMock = jest.fn().mockResolvedValue(
        makeMockResponse(302, null, {
          location: 'https://github.com/Tonyogo/gt-client/releases/tag/v0.2.0',
        })
      );

      const service = new GtReleaseService({
        cacheDir: tempDir,
        manifestTtlMs: 60000,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const first = await service.resolveLatestManifest();
      const second = await service.resolveLatestManifest();

      expect(first.tag).toBe('v0.2.0');
      expect(first.version).toBe('0.2.0');
      expect(second.tag).toBe('v0.2.0');
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    it('falls back to GitHub REST API json.tag_name when redirect fails', async () => {
      const fetchMock = jest
        .fn()
        .mockResolvedValueOnce(makeMockResponse(200, 'not a redirect'))
        .mockResolvedValueOnce(makeMockResponse(200, JSON.stringify({ tag_name: 'v0.3.1' })));

      const service = new GtReleaseService({
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const manifest = await service.resolveLatestManifest();
      expect(manifest.tag).toBe('v0.3.1');
      expect(manifest.version).toBe('0.3.1');
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });

    it('falls back to highest semver cached tag in cacheDir when upstream is unreachable (offline mode)', async () => {
      fs.mkdirSync(path.join(tempDir, 'v0.1.0'), { recursive: true });
      fs.writeFileSync(path.join(tempDir, 'v0.1.0', 'gt-0.1.0-linux-x64.tar.gz'), 'archive-010');

      fs.mkdirSync(path.join(tempDir, 'v0.1.5'), { recursive: true });
      fs.writeFileSync(path.join(tempDir, 'v0.1.5', 'gt-0.1.5-linux-x64.tar.gz'), 'archive-015');

      // Tag directory without any valid archive must be ignored
      fs.mkdirSync(path.join(tempDir, 'v0.9.9'), { recursive: true });
      fs.writeFileSync(path.join(tempDir, 'v0.9.9', 'SHA256SUMS.txt'), 'only sums');

      const fetchMock = jest.fn().mockRejectedValue(new Error('ENOTFOUND github.com'));

      const service = new GtReleaseService({
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const manifest = await service.resolveLatestManifest();
      expect(manifest.tag).toBe('v0.1.5');
      expect(manifest.version).toBe('0.1.5');
      expect(manifest.cached).toEqual(['gt-0.1.5-linux-x64.tar.gz']);
    });
  });

  describe('ensureReleaseAsset', () => {
    it('serves pre-populated cache file directly without calling fetch', async () => {
      const tagDir = path.join(tempDir, 'v0.1.0');
      fs.mkdirSync(tagDir, { recursive: true });
      const assetPath = path.join(tagDir, 'gt-0.1.0-linux-x64.tar.gz');
      fs.writeFileSync(assetPath, Buffer.from('pre-cached-tarball'));

      const fetchMock = jest.fn();
      const service = new GtReleaseService({
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const result = await service.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-linux-x64.tar.gz');
      expect(result.filePath).toBe(assetPath);
      expect(result.tag).toBe('v0.1.0');
      expect(result.immutable).toBe(true);
      expect(fetchMock).not.toHaveBeenCalled();
    });

    it('deduplicates 5 concurrent requests via single-flight and verifies SHA-256 atomically', async () => {
      const payload = Buffer.from('binary-tarball-content-v0.1.0');
      const digest = sha256(payload);
      const sumsBody = `${digest}  gt-0.1.0-linux-x64.tar.gz\n`;

      const fetchMock = jest.fn(async (url: string) => {
        if (url.endsWith('/SHA256SUMS.txt')) {
          return makeMockResponse(200, sumsBody);
        }
        if (url.endsWith('/gt-0.1.0-linux-x64.tar.gz')) {
          await new Promise((r) => setTimeout(r, 20));
          return makeMockResponse(200, payload);
        }
        return makeMockResponse(404, 'not found');
      });

      const service = new GtReleaseService({
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      const results = await Promise.all(
        Array.from({ length: 5 }, () => service.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-linux-x64.tar.gz'))
      );

      for (const r of results) {
        expect(fs.readFileSync(r.filePath)).toEqual(payload);
      }

      const calls = fetchMock.mock.calls.map((c) => c[0]);
      expect(calls.filter((u) => String(u).endsWith('/SHA256SUMS.txt'))).toHaveLength(1);
      expect(calls.filter((u) => String(u).endsWith('/gt-0.1.0-linux-x64.tar.gz'))).toHaveLength(1);

      const files = fs.readdirSync(path.join(tempDir, 'v0.1.0'));
      expect(files.sort()).toEqual(['SHA256SUMS.txt', 'gt-0.1.0-linux-x64.tar.gz']);
    });

    it('strips Authorization header on redirect to CDN and rejects disallowed redirect targets', async () => {
      const payload = Buffer.from('cdn-asset-bytes');
      const digest = sha256(payload);
      const sumsBody = `${digest}  gt-0.1.0-linux-x64.tar.gz\n`;

      const seenHeaders: Array<{ url: string; auth: string | undefined }> = [];
      const fetchMock = jest.fn(async (url: string, init?: RequestInit) => {
        const hdrs = (init?.headers || {}) as Record<string, string>;
        seenHeaders.push({ url, auth: hdrs['Authorization'] || hdrs['authorization'] });

        if (url === 'https://github.com/Tonyogo/gt-client/releases/download/v0.1.0/SHA256SUMS.txt') {
          return makeMockResponse(200, sumsBody);
        }
        if (url === 'https://github.com/Tonyogo/gt-client/releases/download/v0.1.0/gt-0.1.0-linux-x64.tar.gz') {
          return makeMockResponse(302, null, {
            location: 'https://objects.githubusercontent.com/github-production-release-asset/999',
          });
        }
        if (url === 'https://objects.githubusercontent.com/github-production-release-asset/999') {
          return makeMockResponse(200, payload);
        }
        return makeMockResponse(404, 'not found');
      });

      const service = new GtReleaseService({
        cacheDir: tempDir,
        githubToken: 'ghp_secret_token_123',
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      await service.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-linux-x64.tar.gz');

      const githubReq = seenHeaders.find((h) => h.url.startsWith('https://github.com/'));
      const cdnReq = seenHeaders.find((h) => h.url.startsWith('https://objects.githubusercontent.com/'));
      expect(githubReq?.auth).toBe('Bearer ghp_secret_token_123');
      expect(cdnReq?.auth).toBeUndefined();

      // Now test disallowed redirect target -> 502
      const evilFetch = jest.fn(async (url: string) => {
        if (url.endsWith('/SHA256SUMS.txt')) {
          return makeMockResponse(200, sumsBody);
        }
        return makeMockResponse(302, null, {
          location: 'https://evil.com/malicious.tar.gz',
        });
      });

      const tempDir2 = fs.mkdtempSync(path.join(os.tmpdir(), 'gt-release-evil-'));
      try {
        const evilService = new GtReleaseService({
          cacheDir: tempDir2,
          githubToken: 'ghp_secret_token_123',
          fetchImpl: evilFetch as unknown as typeof fetch,
        });
        await expect(evilService.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-linux-x64.tar.gz')).rejects.toMatchObject({
          statusCode: 502,
        });
      } finally {
        fs.rmSync(tempDir2, { recursive: true, force: true });
      }
    });

    it('rejects corrupted archive or missing SHA256SUMS entry with 502 and leaves zero cached or .tmp files', async () => {
      const payload = Buffer.from('corrupted-payload');
      const wrongDigest = '0'.repeat(64);
      const sumsBody = `${wrongDigest}  gt-0.1.0-linux-x64.tar.gz\n`;

      const fetchMock = jest.fn(async (url: string) => {
        if (url.endsWith('/SHA256SUMS.txt')) {
          return makeMockResponse(200, sumsBody);
        }
        return makeMockResponse(200, payload);
      });

      const service = new GtReleaseService({
        cacheDir: tempDir,
        fetchImpl: fetchMock as unknown as typeof fetch,
      });

      await expect(service.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-linux-x64.tar.gz')).rejects.toMatchObject({
        statusCode: 502,
      });

      const remaining = fs.readdirSync(path.join(tempDir, 'v0.1.0'));
      expect(remaining).toEqual(['SHA256SUMS.txt']);

      // Missing entry in SHA256SUMS.txt
      await expect(service.ensureReleaseAsset('v0.1.0', 'gt-0.1.0-darwin-arm64.tar.gz')).rejects.toMatchObject({
        statusCode: 502,
      });
      const remainingAfterMissing = fs.readdirSync(path.join(tempDir, 'v0.1.0'));
      expect(remainingAfterMissing).toEqual(['SHA256SUMS.txt']);
    });
  });
});
