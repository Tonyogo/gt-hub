import http from 'http';
import net from 'net';
import { AddressInfo } from 'net';
import WebSocket from 'ws';
import app from '../src/server/app';
import { setupTerminalWebSocket } from '../src/terminal/routes/terminalWs';
import { terminalHostManager } from '../src/terminal/services/terminalHostManager';
import {
  terminalProxyBridge,
  parseCloudflareTrace,
  parseIpifyJson,
} from '../src/terminal/services/terminalProxyBridge';
import {
  BIN_MSG_TYPE,
  decodeControlJsonPacket,
  encodeBinaryPacket,
  encodeControlJsonPacket,
} from '../src/shared/protocol/binaryProtocol';
import config from '../config/default';

describe('Agent Egress IP & Hub Port Exposure', () => {
  const originalKey = config.adminSecretKey;
  const adminSecret = 'test-secret-egress';

  describe('parsers', () => {
    it('parseCloudflareTrace extracts valid IPv4/IPv6, loc, and colo', () => {
      const trace = [
        'fl=12f34',
        'h=1.1.1.1',
        'ip=203.0.113.8',
        'ts=1700000000.000',
        'loc=US',
        'colo=LAX',
        '',
      ].join('\n');
      expect(parseCloudflareTrace(trace)).toEqual({
        ip: '203.0.113.8',
        loc: 'US',
        colo: 'LAX',
      });

      const ipv6Trace = 'ip=2001:db8::1\nloc=JP\ncolo=NRT\n';
      expect(parseCloudflareTrace(ipv6Trace)).toEqual({
        ip: '2001:db8::1',
        loc: 'JP',
        colo: 'NRT',
      });

      expect(parseCloudflareTrace('ip=not-an-ip\nloc=US\n')).toEqual({
        ip: undefined,
        loc: 'US',
        colo: undefined,
      });
    });

    it('parseIpifyJson extracts valid IP and rejects invalid payloads', () => {
      expect(parseIpifyJson('{"ip":"198.51.100.42"}')).toEqual({ ip: '198.51.100.42' });
      expect(parseIpifyJson('{"ip":"bad"}')).toEqual({ ip: undefined });
      expect(parseIpifyJson('not json')).toEqual({ ip: undefined });
    });
  });

  describe('HTTP endpoints', () => {
    let hubServer: http.Server;
    let hubPort: number;
    let hubWss: any;
    let agentWs: WebSocket | null = null;
    const testHostId = 'egress-test-host-id';
    const testHostName = 'mac-studio';
    let proxyRequests: Array<{ reqId: string; url: string }> = [];
    let responderMode: 'cloudflare' | 'fallback-ipify' | 'fail-all' = 'cloudflare';
    let currentCloudflareIp = '203.0.113.8';

    const httpGetJson = (path: string): Promise<{ status: number; body: any }> =>
      new Promise((resolve, reject) => {
        const req = http.request(
          {
            hostname: '127.0.0.1',
            port: hubPort,
            path,
            method: 'GET',
            headers: { 'x-admin-key': adminSecret },
          },
          (res) => {
            const chunks: Buffer[] = [];
            res.on('data', (c) => chunks.push(Buffer.isBuffer(c) ? c : Buffer.from(c)));
            res.on('end', () => {
              const raw = Buffer.concat(chunks).toString('utf-8');
              resolve({ status: res.statusCode || 0, body: JSON.parse(raw) });
            });
          }
        );
        req.on('error', reject);
        req.end();
      });

    beforeAll(async () => {
      config.adminSecretKey = adminSecret;
      hubServer = http.createServer(app);
      hubWss = setupTerminalWebSocket(hubServer);
      await new Promise<void>((resolve) => hubServer.listen(0, '127.0.0.1', resolve));
      hubPort = (hubServer.address() as AddressInfo).port;

      const wsUrl = `ws://127.0.0.1:${hubPort}/api/terminal/agent-ws?hostId=${testHostId}&name=${testHostName}&key=${adminSecret}`;
      agentWs = new WebSocket(wsUrl);
      await new Promise<void>((resolve, reject) => {
        agentWs!.once('open', () => resolve());
        agentWs!.once('error', reject);
      });

      agentWs.on('message', (data, isBinary) => {
        let ctrl: any = null;
        if (isBinary) {
          const buf = Buffer.isBuffer(data) ? data : Buffer.from(data as any);
          if (buf[0] === BIN_MSG_TYPE.CONTROL_JSON) {
            ctrl = decodeControlJsonPacket(buf);
          }
        } else {
          const str = data.toString();
          if (str.startsWith('JSON:')) {
            ctrl = JSON.parse(str.slice(5));
          }
        }

        if (!ctrl || ctrl.type !== 'proxy_http_start') return;
        proxyRequests.push({ reqId: ctrl.reqId, url: ctrl.url });

        const sendCtrl = (payload: any) => {
          agentWs!.send(encodeControlJsonPacket(payload));
        };

        if (responderMode === 'fail-all') {
          sendCtrl({ type: 'proxy_http_end', reqId: ctrl.reqId, error: 'Network unreachable', code: 'ENETUNREACH' });
          return;
        }

        if (ctrl.url.includes('1.1.1.1/cdn-cgi/trace')) {
          if (responderMode === 'fallback-ipify') {
            sendCtrl({ type: 'proxy_http_headers', reqId: ctrl.reqId, statusCode: 503, headers: { 'content-type': 'text/plain' } });
            sendCtrl({ type: 'proxy_http_end', reqId: ctrl.reqId });
            return;
          }
          const body = Buffer.from(`ip=${currentCloudflareIp}\nloc=US\ncolo=LAX\n`, 'utf-8');
          sendCtrl({ type: 'proxy_http_headers', reqId: ctrl.reqId, statusCode: 200, headers: { 'content-type': 'text/plain' } });
          agentWs!.send(encodeBinaryPacket(BIN_MSG_TYPE.PROXY_HTTP_RES_BODY, ctrl.reqId, body));
          sendCtrl({ type: 'proxy_http_end', reqId: ctrl.reqId });
          return;
        }

        if (ctrl.url.includes('api.ipify.org')) {
          const body = Buffer.from(JSON.stringify({ ip: '198.51.100.77' }), 'utf-8');
          sendCtrl({ type: 'proxy_http_headers', reqId: ctrl.reqId, statusCode: 200, headers: { 'content-type': 'application/json' } });
          agentWs!.send(encodeBinaryPacket(BIN_MSG_TYPE.PROXY_HTTP_RES_BODY, ctrl.reqId, body));
          sendCtrl({ type: 'proxy_http_end', reqId: ctrl.reqId });
        }
      });

      // Wait briefly for host registration
      for (let i = 0; i < 20; i++) {
        if (terminalHostManager.isAgentOnline(testHostId)) break;
        await new Promise((r) => setTimeout(r, 25));
      }
    });

    beforeEach(() => {
      proxyRequests = [];
      responderMode = 'cloudflare';
      currentCloudflareIp = '203.0.113.8';
      terminalProxyBridge.clearEgressCache(testHostId);
    });

    afterAll(async () => {
      config.adminSecretKey = originalKey;
      if (agentWs && agentWs.readyState === WebSocket.OPEN) {
        agentWs.close();
      }
      hubWss?.closeAllClients?.();
      await new Promise<void>((resolve) => hubServer.close(() => resolve()));
      terminalHostManager.unregisterAgent(testHostId);
      terminalProxyBridge.clearEgressCache(testHostId);
    });

    it('GET /api/terminal/hosts includes hubPort', async () => {
      const res = await httpGetJson('/api/terminal/hosts');
      expect(res.status).toBe(200);
      expect(res.body.success).toBe(true);
      expect(typeof res.body.hubPort).toBe('number');
      expect(res.body.hubPort).toBeGreaterThan(0);
    });

    it('GET /api/proxy/:hostId/egress resolves via Cloudflare trace, caches result, and supports refresh=1', async () => {
      const first = await httpGetJson(`/api/proxy/${testHostName}/egress`);
      expect(first.status).toBe(200);
      expect(first.body.success).toBe(true);
      expect(first.body.ip).toBe('203.0.113.8');
      expect(first.body.loc).toBe('US');
      expect(first.body.colo).toBe('LAX');
      expect(first.body.source).toBe('cloudflare');
      expect(typeof first.body.checkedAt).toBe('number');
      expect(proxyRequests.length).toBe(1);

      // Cached hit does not dispatch another proxy request
      currentCloudflareIp = '203.0.113.99';
      const cached = await httpGetJson(`/api/proxy/${testHostId}/egress`);
      expect(cached.status).toBe(200);
      expect(cached.body.ip).toBe('203.0.113.8');
      expect(proxyRequests.length).toBe(1);

      // refresh=1 bypasses cache
      const refreshed = await httpGetJson(`/api/proxy/${testHostName}/egress?refresh=1`);
      expect(refreshed.status).toBe(200);
      expect(refreshed.body.ip).toBe('203.0.113.99');
      expect(proxyRequests.length).toBe(2);
    });

    it('GET /api/proxy/:hostId/egress falls back to ipify when Cloudflare trace fails', async () => {
      responderMode = 'fallback-ipify';
      const res = await httpGetJson(`/api/proxy/${testHostId}/egress?refresh=1`);
      expect(res.status).toBe(200);
      expect(res.body.success).toBe(true);
      expect(res.body.ip).toBe('198.51.100.77');
      expect(res.body.source).toBe('ipify');
      expect(proxyRequests.map((r) => r.url)).toEqual([
        'https://1.1.1.1/cdn-cgi/trace',
        'https://api.ipify.org?format=json',
      ]);
    });

    it('GET /api/proxy/:hostId/egress returns 404 for unknown host and 502 when all probes fail', async () => {
      const unknown = await httpGetJson('/api/proxy/non-existent-node/egress');
      expect(unknown.status).toBe(404);

      responderMode = 'fail-all';
      const failed = await httpGetJson(`/api/proxy/${testHostId}/egress?refresh=1`);
      expect(failed.status).toBe(502);
      expect(failed.body.success).toBe(false);
    });

    it('validate net.isIP is used cleanly (sanity)', () => {
      expect(net.isIP('203.0.113.8')).toBe(4);
    });
  });
});
