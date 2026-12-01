import { Request, Response } from 'express';
import path from 'path';
import fs from 'fs';
import { GtReleaseError, GtReleaseService, gtReleaseService } from './gtReleaseService';

const scriptPathCache = new Map<string, string>();

function defaultResolveScriptFile(filename: string): string | null {
  const cached = scriptPathCache.get(filename);
  if (cached && fs.existsSync(cached)) {
    return cached;
  }

  const candidates = [
    path.join(__dirname, '../../../../dist', filename),
    path.join(__dirname, '../../../dist', filename),
    path.join(__dirname, '../../dist', filename),
    path.join(process.cwd(), 'dist', filename),
    path.join(__dirname, '../../../../scripts', filename),
    path.join(__dirname, '../../../scripts', filename),
    path.join(__dirname, '../../scripts', filename),
    path.join(process.cwd(), 'scripts', filename),
  ];
  const found = candidates.find((p) => fs.existsSync(p)) || null;
  if (found) {
    scriptPathCache.set(filename, found);
  }
  return found;
}

function defaultResolveGtBundlePath(): string | null {
  const candidates = [
    path.join(__dirname, '../../../../dist/gt.js'),
    path.join(__dirname, '../../../dist/gt.js'),
    path.join(__dirname, '../../dist/gt.js'),
    path.join(process.cwd(), 'dist/gt.js'),
  ];
  return candidates.find((p) => fs.existsSync(p)) || null;
}

function sanitizeProto(raw?: string): string {
  const cleaned = (raw || '').trim().toLowerCase();
  if (cleaned === 'https' || cleaned === 'http') {
    return cleaned;
  }
  return 'http';
}

function sanitizeHost(raw?: string): string {
  const cleaned = (raw || '').trim().replace(/\/+$/, '');
  if (!cleaned) {
    return 'localhost';
  }

  // IPv6 bracketed host: ^\[[0-9a-fA-F:]+\](?::\d{1,5})?$
  const ipv6Match = cleaned.match(/^\[([0-9a-fA-F:]+)\](?::(\d{1,5}))?$/);
  if (ipv6Match) {
    const port = ipv6Match[2] ? parseInt(ipv6Match[2], 10) : undefined;
    if (port !== undefined && (port < 1 || port > 65535)) {
      return 'localhost';
    }
    return cleaned;
  }

  // Standard hostname / IPv4: ^[a-zA-Z0-9._-]+(?::\d{1,5})?$
  const hostMatch = cleaned.match(/^([a-zA-Z0-9._-]+)(?::(\d{1,5}))?$/);
  if (hostMatch) {
    const port = hostMatch[2] ? parseInt(hostMatch[2], 10) : undefined;
    if (port !== undefined && (port < 1 || port > 65535)) {
      return 'localhost';
    }
    return cleaned;
  }

  return 'localhost';
}

export function sanitizePrefix(raw?: string): string {
  const first = (raw || '').split(',')[0].trim();
  const cleaned = first.replace(/\/+$/, '');
  if (!cleaned || cleaned === '/') {
    return '';
  }
  if (cleaned.includes('..') || !/^[a-zA-Z0-9._~/-]+$/.test(cleaned)) {
    return '';
  }
  const normalized = cleaned.startsWith('/') ? cleaned : `/${cleaned}`;
  if (normalized.includes('//')) {
    return '';
  }
  return normalized;
}

export function resolveHubPublicUrl(req: Request): { hubUrl: string; isPinned: boolean } {
  const publicUrlEnv = process.env.GT_PUBLIC_URL ? process.env.GT_PUBLIC_URL.trim() : '';
  if (publicUrlEnv && !/["'`\\$\s]/.test(publicUrlEnv)) {
    try {
      const parsed = new URL(publicUrlEnv);
      if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
        return {
          hubUrl: publicUrlEnv.replace(/\/+$/, ''),
          isPinned: true,
        };
      }
    } catch {
      // Ignore invalid URL and fall through
    }
  }

  const protoHeader = req.headers['x-forwarded-proto'];
  const rawProto = Array.isArray(protoHeader) ? protoHeader[0] : protoHeader;
  const proto = sanitizeProto(rawProto?.split(',')[0]?.trim() || req.protocol || 'http');

  const hostHeader = req.headers['x-forwarded-host'];
  const rawHost = Array.isArray(hostHeader) ? hostHeader[0] : hostHeader;
  const fallbackHost = Array.isArray(req.headers.host) ? req.headers.host[0] : req.headers.host;
  const host = sanitizeHost(rawHost?.split(',')[0]?.trim() || fallbackHost?.split(',')[0]?.trim() || 'localhost');

  const prefixHeader = req.headers['x-forwarded-prefix'];
  const rawPrefix = Array.isArray(prefixHeader) ? prefixHeader[0] : prefixHeader;
  const prefix = sanitizePrefix(rawPrefix);

  return {
    hubUrl: `${proto}://${host}${prefix}`,
    isPinned: false,
  };
}

function escapePowerShellSingleQuoted(val: string): string {
  return val.replace(/[\r\n]/g, '').replace(/'/g, "''");
}

function sanitizeShellDoubleQuoted(val: string, fallback: string): string {
  if (/["'`\\$\r\n\s]/.test(val)) {
    return fallback;
  }
  return val;
}

export interface DownloadControllerDeps {
  releaseService?: GtReleaseService;
  resolveScriptPath?: (filename: string) => string | null;
  resolveGtBundlePath?: () => string | null;
}

export function createDownloadController(deps: DownloadControllerDeps = {}) {
  const releaseService = deps.releaseService || gtReleaseService;
  const resolveScriptPath = deps.resolveScriptPath || defaultResolveScriptFile;
  const resolveGtBundlePath = deps.resolveGtBundlePath || defaultResolveGtBundlePath;

  return {
    getInstallScript(req: Request, res: Response): void {
      const scriptPath = resolveScriptPath('install-gt.sh');
      if (!scriptPath) {
        res.status(404).send('Installer script not found.');
        return;
      }

      try {
        const content = fs.readFileSync(scriptPath, 'utf8');
        const { hubUrl, isPinned } = resolveHubPublicUrl(req);
        if (!isPinned) {
          res.setHeader('Cache-Control', 'no-store');
        }

        const safeHubUrl = sanitizeShellDoubleQuoted(hubUrl, 'http://localhost');
        const safeRepo = sanitizeShellDoubleQuoted(releaseService.getRepo(), 'Tonyogo/gt-client');
        const safeVersion = sanitizeShellDoubleQuoted(releaseService.getConfiguredVersion(), 'latest');

        const injectedContent = content
          .replace(/^INJECTED_HUB_URL=.*$/m, () => `INJECTED_HUB_URL="${safeHubUrl}"`)
          .replace(/^INJECTED_GT_REPO=.*$/m, () => `INJECTED_GT_REPO="${safeRepo}"`)
          .replace(/^INJECTED_GT_VERSION=.*$/m, () => `INJECTED_GT_VERSION="${safeVersion}"`);

        res.setHeader('Content-Type', 'text/x-shellscript; charset=utf-8');
        res.send(injectedContent);
      } catch {
        res.status(500).send('Failed to read installer script.');
      }
    },

    getInstallPowerShellScript(req: Request, res: Response): void {
      const scriptPath = resolveScriptPath('install-gt.ps1');
      if (!scriptPath) {
        res.status(404).send('PowerShell installer script not found.');
        return;
      }

      try {
        const content = fs.readFileSync(scriptPath, 'utf8');
        const { hubUrl, isPinned } = resolveHubPublicUrl(req);
        if (!isPinned) {
          res.setHeader('Cache-Control', 'no-store');
        }

        const repo = releaseService.getRepo();
        const version = releaseService.getConfiguredVersion();

        const injectedContent = content
          .replace(/^\$InjectedHubUrl\s*=.*$/m, () => `$InjectedHubUrl = '${escapePowerShellSingleQuoted(hubUrl)}'`)
          .replace(/^\$InjectedGtRepo\s*=.*$/m, () => `$InjectedGtRepo = '${escapePowerShellSingleQuoted(repo)}'`)
          .replace(/^\$InjectedGtVersion\s*=.*$/m, () => `$InjectedGtVersion = '${escapePowerShellSingleQuoted(version)}'`);

        res.setHeader('Content-Type', 'text/plain; charset=utf-8');
        res.send(injectedContent);
      } catch {
        res.status(500).send('Failed to read PowerShell installer script.');
      }
    },

    async getLatestManifest(_req: Request, res: Response): Promise<void> {
      res.setHeader('Cache-Control', 'no-store');
      try {
        const manifest = await releaseService.resolveLatestManifest();
        res.status(200).json(manifest);
      } catch (err: any) {
        const status = err instanceof GtReleaseError ? err.statusCode : 502;
        res.status(status).json({ error: err?.message || 'Failed to resolve latest release' });
      }
    },

    async getReleaseAsset(req: Request, res: Response): Promise<void> {
      try {
        const version = String(req.params.version || '');
        const asset = String(req.params.asset || '');
        const result = await releaseService.ensureReleaseAsset(version, asset);

        res.setHeader('Content-Type', result.contentType);
        res.setHeader(
          'Cache-Control',
          result.immutable ? 'public, max-age=31536000, immutable' : 'no-cache'
        );
        res.sendFile(result.filePath);
      } catch (err: any) {
        const status = err instanceof GtReleaseError ? err.statusCode : 502;
        res.status(status).json({ error: err?.message || 'Failed to retrieve release asset' });
      }
    },

    getGtBundle(_req: Request, res: Response): void {
      const bundlePath = resolveGtBundlePath();
      if (bundlePath) {
        res.sendFile(bundlePath);
      } else {
        res
          .status(503)
          .send('gt.js bundle is not built yet. Run npm run build:gt or use /install.sh for native binaries.');
      }
    },
  };
}

export const DownloadController = createDownloadController();
