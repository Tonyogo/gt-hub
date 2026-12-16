import http from 'http';
import net, { AddressInfo } from 'net';
import { EventEmitter } from 'events';
import WebSocket from 'ws';
import app from '../src/server/app';
import { TerminalProxyBridge } from '../src/terminal/services/terminalProxyBridge';
import { terminalHostManager } from '../src/terminal/services/terminalHostManager';
import { setupTerminalWebSocket } from '../src/terminal/routes/terminalWs';
import { ProxyHandler } from '../src/agent/handlers/proxyHandler';
import {
  BIN_MSG_TYPE,
  decodeBinaryPacket,
  decodeControlJsonPacket,
  encodeBinaryPacket,
  encodeControlJsonPacket,
} from '../src/shared/protocol/binaryProtocol';
import config from '../config/default';
import { AuthRateLimiter } from '../src/server/modules/auth/rateLimiter';
import {
  isLanClientAddress,
  parseProxyAuthorization,
  parseConnectTarget,
  isForwardProxyRequest,
  authenticateForwardProxyRequest,
  HttpForwardProxy,
  createHubHttpRequestHandler,
  setupHttpForwardProxy,
} from '../src/terminal/services/httpForwardProxy';

class MockWs extends EventEmitter {
  public readyState = 1;
  public bufferedAmount = 0;
  public _binaryControl = true;
  public sent: Array<{ data: any; opts?: any }> = [];

  send(data: any, opts?: any): void {
    this.sent.push({ data, opts });
  }

  close(): void {
    this.readyState = 3;
    this.emit('close');
  }

  terminate(): void {
    this.readyState = 3;
    this.emit('close');
  }
}

function createPlainResponseRecorder(): {
  res: http.ServerResponse;
  getStatus: () => number;
  getHeaders: () => Record<string, any>;
  getBody: () => string;
} {
  const emitter = new EventEmitter() as any;
  let statusCode = 200;
  let headersSent = false;
  let writableEnded = false;
  const headers: Record<string, any> = {};
  const chunks: Buffer[] = [];

  emitter.headersSent = false;
  emitter.writableEnded = false;
  emitter.writableLength = 0;
  emitter.statusCode = 200;
  emitter.setHeader = (k: string, v: any) => {
    headers[k.toLowerCase()] = v;
  };
  emitter.getHeader = (k: string) => headers[k.toLowerCase()];
  emitter.writeHead = (code: number, hdrs?: Record<string, any>) => {
    statusCode = code;
    emitter.statusCode = code;
    if (hdrs) {
      for (const [k, v] of Object.entries(hdrs)) {
        headers[k.toLowerCase()] = v;
      }
    }
    headersSent = true;
    emitter.headersSent = true;
    return emitter;
  };
  emitter.flushHeaders = () => {
    headersSent = true;
    emitter.headersSent = true;
  };
  emitter.write = (chunk: Buffer | string) => {
    headersSent = true;
    emitter.headersSent = true;
    chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
    return true;
  };
  emitter.end = (chunk?: Buffer | string) => {
    if (chunk !== undefined) {
      chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
    }
    headersSent = true;
    writableEnded = true;
    emitter.headersSent = true;
    emitter.writableEnded = true;
    emitter.emit('finish');
    emitter.emit('close');
  };
  emitter.destroy = () => {
    writableEnded = true;
    emitter.writableEnded = true;
    emitter.emit('close');
  };

  return {
    res: emitter as http.ServerResponse,
    getStatus: () => statusCode,
    getHeaders: () => headers,
    getBody: () => Buffer.concat(chunks).toString('utf-8'),
  };
}

function parseSentControl(entry: { data: any }): Record<string, any> | null {
  if (Buffer.isBuffer(entry.data)) {
    return decodeControlJsonPacket(entry.data);
  }
  if (typeof entry.data === 'string' && entry.data.startsWith('JSON:')) {
    return JSON.parse(entry.data.slice(5));
  }
  return null;
}

describe('Task 1: TerminalProxyBridge openLocalTcpStream & Express-free HTTP responses', () => {
  const hostId = 'task1-test-host-1';
  const offlineHostId = 'task1-offline-host';
  let bridge: TerminalProxyBridge;
  let controlWs: MockWs;

  beforeEach(() => {
    bridge = new TerminalProxyBridge();
    controlWs = new MockWs();
    terminalHostManager.registerAgent({
      hostId,
      name: 'task1-node',
      agentWs: controlWs,
    });
    terminalHostManager.registerAgent({
      hostId: offlineHostId,
      name: 'task1-offline-node',
      agentWs: new MockWs(),
    });
    terminalHostManager.unregisterAgent(offlineHostId);
  });

  afterEach(() => {
    bridge.handleAgentDisconnected(hostId);
    terminalHostManager.unregisterAgent(hostId, controlWs);
    terminalHostManager.pruneOfflineHosts(0);
  });

  it('openLocalTcpStream validates host existence, online state, host string, and port range', () => {
    const noopConsumer = {
      onData: () => {},
      onClose: () => {},
    };

    const unknownRes = bridge.openLocalTcpStream('no-such-host', '127.0.0.1', 80, noopConsumer);
    expect(unknownRes.ok).toBe(false);
    if (!unknownRes.ok) {
      expect(unknownRes.status).toBe(404);
    }

    const offlineRes = bridge.openLocalTcpStream(offlineHostId, '127.0.0.1', 80, noopConsumer);
    expect(offlineRes.ok).toBe(false);
    if (!offlineRes.ok) {
      expect(offlineRes.status).toBe(502);
    }

    for (const badPort of [0, 70000, NaN, -1, 1.5]) {
      const badPortRes = bridge.openLocalTcpStream(hostId, '127.0.0.1', badPort, noopConsumer);
      expect(badPortRes.ok).toBe(false);
      if (!badPortRes.ok) {
        expect(badPortRes.status).toBe(400);
      }
    }

    const emptyHostRes = bridge.openLocalTcpStream(hostId, '   ', 80, noopConsumer);
    expect(emptyHostRes.ok).toBe(false);
    if (!emptyHostRes.ok) {
      expect(emptyHostRes.status).toBe(400);
    }
  });

  it('openLocalTcpStream falls back to control WS, handles events, chunks >32KiB, signals backpressure, and closes idempotently', () => {
    let connectedCount = 0;
    const received: Buffer[] = [];
    const closedEvents: Array<{ error?: string; code?: string }> = [];

    const result = bridge.openLocalTcpStream('task1-node', 'example.com', 443, {
      onConnected: () => {
        connectedCount += 1;
      },
      onData: (payload) => {
        received.push(Buffer.from(payload));
      },
      onClose: (error, code) => {
        closedEvents.push({ error, code });
      },
    });

    expect(result.ok).toBe(true);
    if (!result.ok) return;

    const { handle } = result;
    expect(handle.streamId).toMatch(/^lpx-/);
    expect(controlWs.sent.length).toBe(1);
    const connectCtrl = parseSentControl(controlWs.sent[0]);
    expect(connectCtrl).toEqual({
      type: 'proxy_tcp_connect',
      streamId: handle.streamId,
      host: 'example.com',
      port: 443,
    });

    // Simulate agent connected
    bridge.handleAgentControlMessage(hostId, {
      type: 'proxy_tcp_connected',
      streamId: handle.streamId,
    });
    expect(connectedCount).toBe(1);

    // Simulate incoming binary data
    bridge.handleAgentBinaryFrame(hostId, {
      msgType: BIN_MSG_TYPE.PROXY_TCP_DATA,
      id: handle.streamId,
      payload: Buffer.from('hello-stream'),
    });
    expect(Buffer.concat(received).toString()).toBe('hello-stream');

    // Chunking >32 KiB
    controlWs.sent = [];
    const bigPayload = Buffer.alloc(70 * 1024, 0x61);
    const writeOk = handle.write(bigPayload);
    expect(writeOk).toBe(true);
    expect(controlWs.sent.length).toBe(3);
    const decodedChunks = controlWs.sent.map((entry) => decodeBinaryPacket(entry.data)!);
    expect(decodedChunks.map((d) => d.payload.length)).toEqual([32 * 1024, 32 * 1024, 6 * 1024]);
    expect(Buffer.concat(decodedChunks.map((d) => d.payload)).equals(bigPayload)).toBe(true);

    // Backpressure at >= 512 KiB
    controlWs.bufferedAmount = 512 * 1024;
    expect(handle.getBufferedAmount()).toBe(512 * 1024);
    expect(handle.write(Buffer.from('bp'))).toBe(false);

    // Idempotent close sends proxy_tcp_close once
    controlWs.sent = [];
    handle.close();
    handle.close();
    expect(controlWs.sent.length).toBe(1);
    const closeCtrl = parseSentControl(controlWs.sent[0]);
    expect(closeCtrl).toEqual({
      type: 'proxy_tcp_close',
      streamId: handle.streamId,
    });

    // Subsequent agent close after local close should not fire duplicate consumer.onClose
    expect(closedEvents.length).toBe(0);
  });

  it('openLocalTcpStream selects open agent-data-ws channel and notifies consumer.onClose when channel or agent disconnects', async () => {
    const originalKey = config.adminSecretKey;
    config.adminSecretKey = 'task1-dc-secret';
    const srv = http.createServer((_req, res) => {
      res.writeHead(404);
      res.end();
    });
    const wss: any = setupTerminalWebSocket(srv);
    await new Promise<void>((resolve) => srv.listen(0, '127.0.0.1', resolve));
    const port = (srv.address() as AddressInfo).port;

    let regCtrl: any = null;
    const realAgentWs = new WebSocket(
      `ws://127.0.0.1:${port}/api/terminal/agent-ws?hostId=task1-dc-host&name=task1-dc-node&protocolVersion=2&binaryControl=1&proxyDataChannels=1`,
      { headers: { 'x-admin-key': 'task1-dc-secret' } }
    );
    realAgentWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const ctrl = decodeControlJsonPacket(data);
      if (ctrl?.type === 'registered') regCtrl = ctrl;
    });
    await new Promise<void>((resolve) => {
      const t = setInterval(() => {
        if (regCtrl) {
          clearInterval(t);
          resolve();
        }
      }, 10);
    });

    const dataWs = new WebSocket(
      `ws://127.0.0.1:${port}/api/terminal/agent-data-ws?hostId=task1-dc-host&sessionId=${regCtrl.proxyDataSessionId}&channelId=0&binaryControl=1`,
      { headers: { 'x-admin-key': 'task1-dc-secret' } }
    );
    const dataChannelMsgs: any[] = [];
    dataWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const ctrl = decodeControlJsonPacket(data);
      if (ctrl) dataChannelMsgs.push(ctrl);
    });
    await new Promise<void>((resolve) => dataWs.once('open', resolve));

    // Register data channel onto our local bridge instance directly
    const localBridge = new TerminalProxyBridge();
    localBridge.registerAgentSession('task1-dc-host', 'sess-1');
    const dcWs = new MockWs();
    localBridge.handleAgentDataConnection(dcWs, {
      url: '/api/terminal/agent-data-ws?hostId=task1-dc-host&sessionId=sess-1&channelId=0&binaryControl=1',
      headers: { host: '127.0.0.1' },
      socket: {},
    } as any);

    const closed1: Array<{ error?: string; code?: string }> = [];
    const s1 = localBridge.openLocalTcpStream('task1-dc-host', '1.2.3.4', 80, {
      onData: () => {},
      onClose: (error, code) => closed1.push({ error, code }),
    });
    expect(s1.ok).toBe(true);
    expect(dcWs.sent.length).toBe(1);
    expect(parseSentControl(dcWs.sent[0])?.type).toBe('proxy_tcp_connect');

    // Disconnecting data channel triggers consumer.onClose
    dcWs.close();
    expect(closed1.length).toBe(1);
    expect(closed1[0].code).toBe('ECONNRESET');

    // Disconnecting agent triggers consumer.onClose for fallback stream
    const closed2: Array<{ error?: string; code?: string }> = [];
    const s2 = localBridge.openLocalTcpStream('task1-dc-host', '1.2.3.4', 80, {
      onData: () => {},
      onClose: (error, code) => closed2.push({ error, code }),
    });
    expect(s2.ok).toBe(true);
    localBridge.handleAgentDisconnected('task1-dc-host');
    expect(closed2.length).toBe(1);
    expect(closed2[0].code).toBe('ECONNRESET');

    dataWs.close();
    realAgentWs.close();
    await new Promise<void>((resolve) => {
      const t = setInterval(() => {
        if (realAgentWs.readyState === WebSocket.CLOSED && dataWs.readyState === WebSocket.CLOSED) {
          clearInterval(t);
          resolve();
        }
      }, 10);
    });
    terminalHostManager.unregisterAgent('task1-dc-host', realAgentWs);
    try {
      wss?.closeAllClients?.(1001, 'test');
      wss?.close?.();
    } catch {}
    await new Promise<void>((resolve) => srv.close(() => resolve()));
    config.adminSecretKey = originalKey;
  });

  it('handleHttpProxyRequest works with plain http.ServerResponse and respects preserveCustomHeaders', () => {
    // 1. 404 unknown host with plain ServerResponse (no .status/.json)
    const rec404 = createPlainResponseRecorder();
    const req404 = new EventEmitter() as any;
    req404.headers = {};
    req404.method = 'GET';
    bridge.handleHttpProxyRequest(req404, rec404.res, {
      hostId: 'missing-host',
      targetUrl: 'http://example.com/',
    });
    expect(rec404.getStatus()).toBe(404);
    expect(JSON.parse(rec404.getBody()).error).toContain('not found');

    // 2. 502 offline host with plain ServerResponse
    const rec502 = createPlainResponseRecorder();
    const req502 = new EventEmitter() as any;
    req502.headers = {};
    req502.method = 'GET';
    bridge.handleHttpProxyRequest(req502, rec502.res, {
      hostId: offlineHostId,
      targetUrl: 'http://example.com/',
    });
    expect(rec502.getStatus()).toBe(502);
    expect(JSON.parse(rec502.getBody()).error).toContain('offline');

    // 3. 504 timeout via proxy_http_end with ETIMEDOUT and plain ServerResponse
    const rec504 = createPlainResponseRecorder();
    const req504 = new EventEmitter() as any;
    req504.headers = {
      'proxy-authorization': 'Basic Zm9vOmJhcg==',
      'proxy-connection': 'keep-alive',
      'x-custom-foo': 'bar',
      'x-gt-custom': 'keep-me',
      'x-admin-key': 'should-pass-in-forward-mode',
      cookie: 'gt_proxy_session=secret; session=123',
    };
    req504.method = 'GET';
    controlWs.sent = [];
    bridge.handleHttpProxyRequest(req504, rec504.res, {
      hostId,
      targetUrl: 'http://example.com/test',
      preserveCustomHeaders: true,
    });
    expect(controlWs.sent.length).toBe(1);
    const startCtrl = parseSentControl(controlWs.sent[0])!;
    expect(startCtrl.type).toBe('proxy_http_start');
    expect(startCtrl.headers['proxy-authorization']).toBeUndefined();
    expect(startCtrl.headers['proxy-connection']).toBeUndefined();
    expect(startCtrl.headers['x-custom-foo']).toBe('bar');
    expect(startCtrl.headers['x-gt-custom']).toBe('keep-me');
    expect(startCtrl.headers['x-admin-key']).toBe('should-pass-in-forward-mode');
    expect(startCtrl.headers['cookie']).toBe('session=123');

    bridge.handleAgentControlMessage(hostId, {
      type: 'proxy_http_end',
      reqId: startCtrl.reqId,
      error: 'Upstream timed out',
      code: 'ETIMEDOUT',
    });
    expect(rec504.getStatus()).toBe(504);
    expect(JSON.parse(rec504.getBody())).toEqual({
      error: 'Upstream timed out',
      code: 'ETIMEDOUT',
    });
  });
});

describe('Task 2: Config Flags, LAN Detection, Parsers & Auth Routing', () => {
  it('config exposes forwardProxyEnabled and forwardProxyLanNoAuth defaulting to true', () => {
    expect(typeof config.forwardProxyEnabled).toBe('boolean');
    expect(typeof config.forwardProxyLanNoAuth).toBe('boolean');
    expect(config.forwardProxyEnabled).toBe(true);
    expect(config.forwardProxyLanNoAuth).toBe(true);
  });

  it('isLanClientAddress accurately classifies IPv4/IPv6 LAN vs public addresses', () => {
    const lanAddresses = [
      '127.0.0.1',
      '127.255.255.254',
      '10.0.0.1',
      '172.16.0.1',
      '172.31.255.254',
      '192.168.0.1',
      '169.254.1.1',
      '100.64.0.1',
      '100.127.255.254',
      '::1',
      '::ffff:127.0.0.1',
      '::FFFF:192.168.1.5',
      'fc00::1',
      'fd12:3456::1',
      'fe80::1%en0',
    ];
    for (const addr of lanAddresses) {
      expect(isLanClientAddress(addr)).toBe(true);
    }

    const nonLanAddresses = [
      undefined,
      '',
      '172.15.255.255',
      '172.32.0.1',
      '100.63.255.255',
      '100.128.0.1',
      '8.8.8.8',
      '203.0.113.10',
      '::ffff:203.0.113.10',
      '2001:4860:4860::8888',
      'not-an-ip',
    ];
    for (const addr of nonLanAddresses) {
      expect(isLanClientAddress(addr)).toBe(false);
    }
  });

  it('parseProxyAuthorization parses Basic credentials and rejects invalid/empty-username headers', () => {
    const b64 = (s: string) => Buffer.from(s, 'utf-8').toString('base64');

    expect(parseProxyAuthorization(`Basic ${b64('node-a:')}`)).toEqual({
      username: 'node-a',
      password: '',
    });
    expect(parseProxyAuthorization(`basic ${b64('node-a:pass:with:colon')}`)).toEqual({
      username: 'node-a',
      password: 'pass:with:colon',
    });
    expect(parseProxyAuthorization(`Basic ${b64('node-a')}`)).toEqual({
      username: 'node-a',
      password: '',
    });

    expect(parseProxyAuthorization(undefined)).toBeNull();
    expect(parseProxyAuthorization('Bearer xxx')).toBeNull();
    expect(parseProxyAuthorization('Basic !!!not-base64!!!')).toBeNull();
    expect(parseProxyAuthorization(`Basic ${b64(':secret')}`)).toBeNull();
    expect(parseProxyAuthorization(`Basic ${b64('   :secret')}`)).toBeNull();
  });

  it('parseConnectTarget parses domain, IPv4, bracketed IPv6, and rejects malformed targets', () => {
    expect(parseConnectTarget('example.com:443')).toEqual({ host: 'example.com', port: 443 });
    expect(parseConnectTarget('example.com')).toEqual({ host: 'example.com', port: 443 });
    expect(parseConnectTarget('[::1]:8443')).toEqual({ host: '::1', port: 8443 });
    expect(parseConnectTarget('[2001:db8::1]')).toEqual({ host: '2001:db8::1', port: 443 });

    for (const bad of ['', ':443', 'example.com:0', 'example.com:70000', 'example.com:abc', 'bad host:443']) {
      expect(parseConnectTarget(bad)).toBeNull();
    }
  });

  it('isForwardProxyRequest matches only non-CONNECT absolute http/https URIs', () => {
    expect(isForwardProxyRequest({ method: 'GET', url: 'http://example.com/a' } as any)).toBe(true);
    expect(isForwardProxyRequest({ method: 'POST', url: 'https://example.com/b' } as any)).toBe(true);
    expect(isForwardProxyRequest({ method: 'GET', url: '/api/health' } as any)).toBe(false);
    expect(isForwardProxyRequest({ method: 'GET', url: '/' } as any)).toBe(false);
    expect(isForwardProxyRequest({ method: 'CONNECT', url: 'example.com:443' } as any)).toBe(false);
  });

  it('authenticateForwardProxyRequest enforces LAN/WAN auth, XFF anti-spoofing, and rate limiting', () => {
    const b64 = (s: string) => Buffer.from(s, 'utf-8').toString('base64');
    const hosts = new Map<string, { status: string; wsReady: number }>([
      ['host-1', { status: 'online', wsReady: 1 }],
      ['host-2', { status: 'online', wsReady: 1 }],
      ['host-offline', { status: 'offline', wsReady: 3 }],
    ]);
    const nameToId = new Map<string, string>([
      ['node-a', 'host-1'],
      ['my node', 'host-2'],
      ['offline-node', 'host-offline'],
    ]);
    const mockHostManager = {
      resolveCanonicalHostId: (input?: string) => {
        if (!input) return null;
        if (hosts.has(input)) return input;
        return nameToId.get(input) || null;
      },
      getHost: (id: string) => {
        const entry = hosts.get(id);
        return entry ? ({ id, status: entry.status } as any) : null;
      },
      getSession: (id: string) => {
        const entry = hosts.get(id);
        return entry ? ({ getAgentWs: () => ({ readyState: entry.wsReady }) } as any) : null;
      },
    };
    const rateLimiter = new AuthRateLimiter({ windowMs: 60000, maxFailures: 3 });

    const makeReq = (remoteAddress: string | undefined, auth?: string, extraHeaders?: Record<string, string>) =>
      ({
        headers: {
          ...(auth !== undefined ? { 'proxy-authorization': auth } : {}),
          ...extraHeaders,
        },
        socket: { remoteAddress },
      }) as any;

    // 1. LAN 127.0.0.1 with node-a: succeeds passwordlessly
    expect(
      authenticateForwardProxyRequest(makeReq('127.0.0.1', `Basic ${b64('node-a:')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toEqual({ ok: true, canonicalHostId: 'host-1', isLan: true });

    // 2. URL-encoded username resolves 'my node'
    expect(
      authenticateForwardProxyRequest(makeReq('127.0.0.1', `Basic ${b64('my%20node:')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toEqual({ ok: true, canonicalHostId: 'host-2', isLan: true });

    // 3. Repeated missing Proxy-Authorization or empty username from public IP returns 407 without triggering rateLimiter (Review Focus #2)
    for (let i = 0; i < 20; i++) {
      const missingRes = authenticateForwardProxyRequest(makeReq('203.0.113.10'), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      });
      expect(missingRes).toMatchObject({ ok: false, status: 407, sendProxyAuthenticate: true });

      const emptyUserRes = authenticateForwardProxyRequest(makeReq('203.0.113.10', `Basic ${b64(':super-secret')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      });
      expect(emptyUserRes).toMatchObject({ ok: false, status: 407, sendProxyAuthenticate: true });
    }
    expect(rateLimiter.isRateLimited('203.0.113.10').limited).toBe(false);

    // 4. Spoofed X-Forwarded-For: 127.0.0.1 from public socket IP still requires password (Review Focus #1)
    const spoofRes = authenticateForwardProxyRequest(
      makeReq('203.0.113.10', `Basic ${b64('node-a:')}`, { 'x-forwarded-for': '127.0.0.1' }),
      {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      }
    );
    expect(spoofRes).toMatchObject({ ok: false, status: 407, sendProxyAuthenticate: true });

    // 5. Wrong password triggers rateLimiter -> 429 after maxFailures; valid password clears failures
    rateLimiter.clear('203.0.113.10');
    for (let i = 0; i < 3; i++) {
      const badPassRes = authenticateForwardProxyRequest(
        makeReq('203.0.113.10', `Basic ${b64('node-a:wrong')}`),
        { secretKey: 'super-secret', hostManager: mockHostManager, rateLimiter }
      );
      expect(badPassRes).toMatchObject({ ok: false, status: 407, sendProxyAuthenticate: true });
    }
    const limitedRes = authenticateForwardProxyRequest(
      makeReq('203.0.113.10', `Basic ${b64('node-a:super-secret')}`),
      { secretKey: 'super-secret', hostManager: mockHostManager, rateLimiter }
    );
    expect(limitedRes).toMatchObject({ ok: false, status: 429 });
    if (!limitedRes.ok) {
      expect(limitedRes.retryAfterSec).toBeGreaterThanOrEqual(1);
    }

    // Valid password on a fresh public IP clears previous failures
    expect(
      authenticateForwardProxyRequest(makeReq('203.0.113.11', `Basic ${b64('node-a:wrong')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toMatchObject({ ok: false, status: 407 });
    expect(
      authenticateForwardProxyRequest(makeReq('203.0.113.11', `Basic ${b64('node-a:super-secret')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toEqual({ ok: true, canonicalHostId: 'host-1', isLan: false });
    expect(rateLimiter.isRateLimited('203.0.113.11').limited).toBe(false);

    // 6. lanNoAuth: false enforces password on 127.0.0.1
    expect(
      authenticateForwardProxyRequest(makeReq('127.0.0.1', `Basic ${b64('node-a:')}`), {
        lanNoAuth: false,
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toMatchObject({ ok: false, status: 407, sendProxyAuthenticate: true });

    // 7. Unknown node -> 404, offline node -> 502
    expect(
      authenticateForwardProxyRequest(makeReq('127.0.0.1', `Basic ${b64('unknown-node:')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toMatchObject({ ok: false, status: 404 });

    expect(
      authenticateForwardProxyRequest(makeReq('127.0.0.1', `Basic ${b64('offline-node:')}`), {
        secretKey: 'super-secret',
        hostManager: mockHostManager,
        rateLimiter,
      })
    ).toMatchObject({ ok: false, status: 502 });
  });
});

function waitForCondition(predicate: () => boolean, timeoutMs = 4000): Promise<void> {
  return new Promise((resolve, reject) => {
    const start = Date.now();
    const timer = setInterval(() => {
      if (predicate()) {
        clearInterval(timer);
        resolve();
        return;
      }
      if (Date.now() - start > timeoutMs) {
        clearInterval(timer);
        reject(new Error(`Timed out after ${timeoutMs}ms waiting for condition`));
      }
    }, 15);
  });
}

function connectRawTcp(port: number): Promise<net.Socket> {
  return new Promise((resolve, reject) => {
    const sock = net.createConnection({ host: '127.0.0.1', port }, () => resolve(sock));
    sock.once('error', reject);
  });
}

function readUntilHeaderEnd(socket: net.Socket): Promise<{ headerText: string; rest: Buffer }> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    const onData = (chunk: Buffer) => {
      chunks.push(chunk);
      const buf = Buffer.concat(chunks);
      const idx = buf.indexOf('\r\n\r\n');
      if (idx !== -1) {
        cleanup();
        resolve({
          headerText: buf.subarray(0, idx).toString('utf-8'),
          rest: buf.subarray(idx + 4),
        });
      }
    };
    const onError = (err: Error) => {
      cleanup();
      reject(err);
    };
    const onClose = () => {
      cleanup();
      resolve({
        headerText: Buffer.concat(chunks).toString('utf-8'),
        rest: Buffer.alloc(0),
      });
    };
    const cleanup = () => {
      socket.off('data', onData);
      socket.off('error', onError);
      socket.off('close', onClose);
    };
    socket.on('data', onData);
    socket.once('error', onError);
    socket.once('close', onClose);
  });
}

describe('Task 3: HttpForwardProxy Runtime End-to-End (CONNECT + Plain HTTP)', () => {
  const originalKey = config.adminSecretKey;
  const adminSecret = 'task3-forward-proxy-secret';
  const hostId = 'task3-agent-host';
  const nodeName = 'node-a';

  let targetHttpServer: http.Server;
  let targetHttpPort: number;
  let lastTargetHeaders: http.IncomingHttpHeaders = {};
  let lastTargetUrl = '';

  let targetTcpServer: net.Server;
  let targetTcpPort: number;

  let hubServer: http.Server;
  let hubPort: number;
  let hubWss: any;
  let forwardProxy: HttpForwardProxy;

  let agentWs: WebSocket;
  let dataWs: WebSocket;
  let dataProxyHandler: ProxyHandler;
  let controlConnectFrames: any[] = [];

  beforeAll(async () => {
    config.adminSecretKey = adminSecret;

    targetHttpServer = http.createServer((req, res) => {
      lastTargetHeaders = req.headers;
      lastTargetUrl = req.url || '';
      if (req.url?.startsWith('/hello')) {
        res.writeHead(200, { 'Content-Type': 'text/plain', 'X-Upstream-Header': 'ok' });
        res.end(`hello:${req.url}`);
      } else if (req.url === '/echo') {
        const chunks: Buffer[] = [];
        req.on('data', (c) => chunks.push(c));
        req.on('end', () => {
          res.writeHead(200, { 'Content-Type': 'application/octet-stream' });
          res.end(Buffer.concat(chunks));
        });
      } else {
        res.writeHead(404);
        res.end('not found');
      }
    });
    await new Promise<void>((resolve) => {
      targetHttpServer.listen(0, '127.0.0.1', () => {
        targetHttpPort = (targetHttpServer.address() as AddressInfo).port;
        resolve();
      });
    });

    targetTcpServer = net.createServer((socket) => {
      socket.on('data', (data) => socket.write(data));
    });
    await new Promise<void>((resolve) => {
      targetTcpServer.listen(0, '127.0.0.1', () => {
        targetTcpPort = (targetTcpServer.address() as AddressInfo).port;
        resolve();
      });
    });

    forwardProxy = new HttpForwardProxy({
      enabled: true,
      lanNoAuth: true,
      secretKey: adminSecret,
      connectTimeoutMs: 5000,
    });
    hubServer = http.createServer(createHubHttpRequestHandler(app, forwardProxy));
    setupHttpForwardProxy(hubServer, forwardProxy);
    hubWss = setupTerminalWebSocket(hubServer);

    await new Promise<void>((resolve) => {
      hubServer.listen(0, '127.0.0.1', () => {
        hubPort = (hubServer.address() as AddressInfo).port;
        resolve();
      });
    });

    let registeredCtrl: any = null;
    agentWs = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-ws?hostId=${hostId}&name=${nodeName}&protocolVersion=2&binaryControl=1&proxyDataChannels=1`,
      { headers: { 'x-admin-key': adminSecret } }
    );
    agentWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const ctrl = decodeControlJsonPacket(data);
      if (ctrl?.type === 'registered') {
        registeredCtrl = ctrl;
      } else if (ctrl?.type === 'proxy_tcp_connect') {
        controlConnectFrames.push(ctrl);
      }
    });
    await waitForCondition(() => registeredCtrl !== null);

    dataWs = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-data-ws?hostId=${hostId}&sessionId=${registeredCtrl.proxyDataSessionId}&channelId=0&binaryControl=1`,
      { headers: { 'x-admin-key': adminSecret } }
    );
    dataWs.on('open', () => {
      dataProxyHandler = new ProxyHandler({
        send: (msg: string | Buffer) => {
          if (dataWs.readyState === WebSocket.OPEN) {
            dataWs.send(msg);
          }
        },
        allowProxy: true,
      });
    });
    dataWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const decoded = decodeBinaryPacket(data);
      if (!decoded) return;
      if (decoded.msgType === BIN_MSG_TYPE.CONTROL_JSON) {
        const ctrl = decodeControlJsonPacket(data);
        if (ctrl) dataProxyHandler.handleControlMessage(ctrl);
      } else {
        dataProxyHandler.handleBinaryFrame(decoded);
      }
    });
    await waitForCondition(() => dataWs.readyState === WebSocket.OPEN);
    await waitForCondition(() => Boolean(terminalHostManager.getHost(hostId)));
    // Wait until Hub registers the data channel
    await waitForCondition(() => {
      const bridge = require('../src/terminal/services/terminalProxyBridge').terminalProxyBridge;
      return bridge.getDataChannelCount(hostId) === 1;
    });
  });

  afterAll(async () => {
    config.adminSecretKey = originalKey;
    forwardProxy?.closeAll();
    dataProxyHandler?.destroyAll();
    try { dataWs?.close(); } catch {}
    try { agentWs?.close(); } catch {}
    await waitForCondition(() => agentWs.readyState === WebSocket.CLOSED).catch(() => {});
    terminalHostManager.unregisterAgent(hostId, agentWs);
    try {
      hubWss?.closeAllClients?.(1001, 'test teardown');
      hubWss?.close?.();
    } catch {}
    if (typeof (hubServer as any).closeAllConnections === 'function') {
      (hubServer as any).closeAllConnections();
    }
    await new Promise<void>((resolve) => hubServer.close(() => resolve()));
    await new Promise<void>((resolve) => targetHttpServer.close(() => resolve()));
    await new Promise<void>((resolve) => targetTcpServer.close(() => resolve()));
  });

  it('CONNECT happy path relays initial head bytes and bidirectional data over agent-data-ws and cleans up', async () => {
    controlConnectFrames = [];
    const auth = Buffer.from(`${nodeName}:`).toString('base64');
    const client = await connectRawTcp(hubPort);

    const headBytes = Buffer.from('HEAD-PAYLOAD-');
    const reqBuf = Buffer.concat([
      Buffer.from(`CONNECT 127.0.0.1:${targetTcpPort} HTTP/1.1\r\nHost: 127.0.0.1:${targetTcpPort}\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`),
      headBytes,
    ]);
    client.write(reqBuf);

    const { headerText, rest } = await readUntilHeaderEnd(client);
    expect(headerText).toContain('HTTP/1.1 200 Connection Established');
    expect(controlConnectFrames.length).toBe(0);
    expect(forwardProxy.getActiveConnectCount()).toBe(1);

    const received: Buffer[] = rest.length > 0 ? [rest] : [];
    client.on('data', (chunk: Buffer) => received.push(chunk));

    await waitForCondition(() => Buffer.concat(received).toString('utf-8').includes('HEAD-PAYLOAD-'));
    client.write('SECOND-CHUNK');
    await waitForCondition(() => Buffer.concat(received).toString('utf-8') === 'HEAD-PAYLOAD-SECOND-CHUNK');

    client.end();
    await new Promise<void>((resolve) => client.once('close', () => resolve()));
    await waitForCondition(() => forwardProxy.getActiveConnectCount() === 0);
  });

  it('Plain HTTP forward proxy strips proxy headers, preserves custom headers, avoids Express security headers, streams POST, and leaves /health intact', async () => {
    const auth = Buffer.from(`${nodeName}:`).toString('base64');

    // 1. GET with custom headers
    const getResult = await new Promise<{ status: number; headers: http.IncomingHttpHeaders; body: string }>((resolve, reject) => {
      const req = http.request(
        {
          host: '127.0.0.1',
          port: hubPort,
          method: 'GET',
          path: `http://127.0.0.1:${targetHttpPort}/hello?a=1`,
          headers: {
            'Proxy-Authorization': `Basic ${auth}`,
            'Proxy-Connection': 'keep-alive',
            'X-Custom-Token': 'abc',
            'X-GT-Custom': 'keep-me',
          },
        },
        (res) => {
          const chunks: Buffer[] = [];
          res.on('data', (c) => chunks.push(c));
          res.on('end', () => {
            resolve({
              status: res.statusCode || 0,
              headers: res.headers,
              body: Buffer.concat(chunks).toString('utf-8'),
            });
          });
        }
      );
      req.on('error', reject);
      req.end();
    });

    expect(getResult.status).toBe(200);
    expect(getResult.body).toBe('hello:/hello?a=1');
    expect(lastTargetUrl).toBe('/hello?a=1');
    expect(lastTargetHeaders['x-custom-token']).toBe('abc');
    expect(lastTargetHeaders['x-gt-custom']).toBe('keep-me');
    expect(lastTargetHeaders['proxy-authorization']).toBeUndefined();
    expect(lastTargetHeaders['proxy-connection']).toBeUndefined();
    // Express security headers must NOT be injected on forward proxy responses
    expect(getResult.headers['x-content-type-options']).toBeUndefined();
    expect(getResult.headers['content-security-policy']).toBeUndefined();

    // 2. Streaming POST /echo
    const postPayload = Buffer.alloc(64 * 1024, 0x5a);
    const postResult = await new Promise<{ status: number; body: Buffer }>((resolve, reject) => {
      const req = http.request(
        {
          host: '127.0.0.1',
          port: hubPort,
          method: 'POST',
          path: `http://127.0.0.1:${targetHttpPort}/echo`,
          headers: {
            'Proxy-Authorization': `Basic ${auth}`,
            'Content-Length': String(postPayload.length),
          },
        },
        (res) => {
          const chunks: Buffer[] = [];
          res.on('data', (c) => chunks.push(c));
          res.on('end', () => {
            resolve({ status: res.statusCode || 0, body: Buffer.concat(chunks) });
          });
        }
      );
      req.on('error', reject);
      req.write(postPayload.subarray(0, 32 * 1024));
      req.write(postPayload.subarray(32 * 1024));
      req.end();
    });
    expect(postResult.status).toBe(200);
    expect(postResult.body.equals(postPayload)).toBe(true);

    // 3. Regular /health still goes to Express app
    const healthRes = await fetch(`http://127.0.0.1:${hubPort}/health`);
    expect(healthRes.status).toBe(200);
    const healthJson: any = await healthRes.json();
    expect(healthJson.status).toBe('ok');
    expect(healthRes.headers.get('x-content-type-options')).toBe('nosniff');
  });

  it('handles CONNECT backpressure (including head bytes), early disconnect, timeouts, error codes, data channel drop, disabled mode, and closeAll()', async () => {
    const mockBridge = new TerminalProxyBridge();
    const mockHostId = 'task3-mock-host';
    const mockControlWs = new EventEmitter() as any;
    mockControlWs.readyState = 1;
    mockControlWs._binaryControl = true;
    mockControlWs.bufferedAmount = 0;
    const controlSent: any[] = [];
    mockControlWs.send = (data: any) => controlSent.push(data);

    terminalHostManager.registerAgent({
      hostId: mockHostId,
      name: 'mock-node',
      agentWs: mockControlWs,
    });
    mockBridge.registerAgentSession(mockHostId, 'mock-sess');

    const mockDataWs = new EventEmitter() as any;
    mockDataWs.readyState = 1;
    mockDataWs._binaryControl = true;
    mockDataWs.bufferedAmount = 0;
    const dataSent: any[] = [];
    mockDataWs.send = (data: any) => dataSent.push(data);

    mockBridge.handleAgentDataConnection(mockDataWs, {
      url: `/api/terminal/agent-data-ws?hostId=${mockHostId}&sessionId=mock-sess&channelId=0&binaryControl=1`,
      headers: { host: '127.0.0.1' },
      socket: {},
    } as any);

    const localProxy = new HttpForwardProxy({
      enabled: true,
      lanNoAuth: true,
      secretKey: adminSecret,
      connectTimeoutMs: 60,
      proxyBridge: mockBridge,
    });
    const expressMock = (_req: http.IncomingMessage, res: http.ServerResponse) => {
      res.writeHead(200);
      res.end('express');
    };
    const localServer = http.createServer(createHubHttpRequestHandler(expressMock, localProxy));
    setupHttpForwardProxy(localServer, localProxy);
    await new Promise<void>((resolve) => localServer.listen(0, '127.0.0.1', resolve));
    const localPort = (localServer.address() as AddressInfo).port;
    const auth = Buffer.from('mock-node:').toString('base64');

    try {
      // 1. Invalid target -> 400
      {
        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT bad:99999 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`);
        const { headerText } = await readUntilHeaderEnd(sock);
        expect(headerText).toContain('400 Bad Request');
        sock.destroy();
      }

      // 2. Missing auth -> 407 with Proxy-Authenticate: Basic realm="gt-hub"
      {
        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT example.com:443 HTTP/1.1\r\n\r\n`);
        const { headerText } = await readUntilHeaderEnd(sock);
        expect(headerText).toContain('407 Proxy Authentication Required');
        expect(headerText).toContain('Proxy-Authenticate: Basic realm="gt-hub"');
        sock.destroy();
      }

      // 3. Connect timeout -> 504 + proxy_tcp_close sent to Agent
      {
        dataSent.length = 0;
        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT slow.example:443 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`);
        const { headerText } = await readUntilHeaderEnd(sock);
        expect(headerText).toContain('504 Gateway Timeout');
        await waitForCondition(() => dataSent.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_close'));
        sock.destroy();
      }

      // 4. Early client disconnect before proxy_tcp_connected -> Hub sends proxy_tcp_close and clears stream (Review Focus #4)
      {
        dataSent.length = 0;
        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT early.example:443 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`);
        await waitForCondition(() => dataSent.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_connect'));
        sock.destroy();
        await waitForCondition(() => dataSent.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_close'));
        await waitForCondition(() => localProxy.getActiveConnectCount() === 0);
      }

      // 5. Agent connect error mappings: ECONNREFUSED -> 502, EACCES -> 403, ETIMEDOUT -> 504
      for (const [code, expectedStatus] of [
        ['ECONNREFUSED', '502'],
        ['EACCES', '403'],
        ['ETIMEDOUT', '504'],
      ] as const) {
        dataSent.length = 0;
        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT err.example:443 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`);
        await waitForCondition(() => dataSent.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_connect'));
        const connectCtrl = decodeControlJsonPacket(dataSent[0])!;
        mockBridge.handleAgentControlMessage(mockHostId, {
          type: 'proxy_tcp_close',
          streamId: connectCtrl.streamId,
          error: `Connect failed: ${code}`,
          code,
        });
        const { headerText } = await readUntilHeaderEnd(sock);
        expect(headerText).toContain(expectedStatus);
        sock.destroy();
      }

      // 6. Backpressure on initial head bytes + subsequent data chunks (Review Focus #3)
      {
        dataSent.length = 0;
        mockDataWs.bufferedAmount = 600 * 1024;
        const sock = await connectRawTcp(localPort);
        sock.write(
          Buffer.concat([
            Buffer.from(`CONNECT bp.example:443 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`),
            Buffer.from('INITIAL-HEAD'),
          ])
        );
        await waitForCondition(() => dataSent.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_connect'));
        const connectCtrl = decodeControlJsonPacket(dataSent[0])!;
        mockBridge.handleAgentControlMessage(mockHostId, {
          type: 'proxy_tcp_connected',
          streamId: connectCtrl.streamId,
        });

        const { headerText } = await readUntilHeaderEnd(sock);
        expect(headerText).toContain('200 Connection Established');

        // Send more data while bufferedAmount >= 512 KiB -> socket should pause until bufferedAmount < 128 KiB
        sock.write(Buffer.alloc(32 * 1024, 0x78));
        await new Promise((r) => setTimeout(r, 40));
        mockDataWs.bufferedAmount = 0;
        await waitForCondition(() => {
          const dataFrames = dataSent
            .map((d) => decodeBinaryPacket(d))
            .filter((p) => p && p.msgType === BIN_MSG_TYPE.PROXY_TCP_DATA);
          const totalBytes = dataFrames.reduce((sum, p) => sum + p!.payload.length, 0);
          return totalBytes >= 'INITIAL-HEAD'.length + 32 * 1024;
        });

        // Data channel disconnect mid-tunnel closes client socket cleanly
        mockDataWs.emit('close');
        await new Promise<void>((resolve) => sock.once('close', () => resolve()));
        await waitForCondition(() => localProxy.getActiveConnectCount() === 0);
      }

      // 7. closeAll() destroys active CONNECT sockets
      {
        // Re-register data channel
        const mockDataWs2 = new EventEmitter() as any;
        mockDataWs2.readyState = 1;
        mockDataWs2._binaryControl = true;
        mockDataWs2.bufferedAmount = 0;
        const dataSent2: any[] = [];
        mockDataWs2.send = (d: any) => dataSent2.push(d);
        mockBridge.handleAgentDataConnection(mockDataWs2, {
          url: `/api/terminal/agent-data-ws?hostId=${mockHostId}&sessionId=mock-sess&channelId=1&binaryControl=1`,
          headers: { host: '127.0.0.1' },
          socket: {},
        } as any);

        const sock = await connectRawTcp(localPort);
        sock.write(`CONNECT shutdown.example:443 HTTP/1.1\r\nProxy-Authorization: Basic ${auth}\r\n\r\n`);
        await waitForCondition(() => dataSent2.some((d) => decodeControlJsonPacket(d)?.type === 'proxy_tcp_connect'));
        const connectCtrl = decodeControlJsonPacket(dataSent2[0])!;
        mockBridge.handleAgentControlMessage(mockHostId, {
          type: 'proxy_tcp_connected',
          streamId: connectCtrl.streamId,
        });
        await readUntilHeaderEnd(sock);
        expect(localProxy.getActiveConnectCount()).toBe(1);

        const closedPromise = new Promise<void>((resolve) => sock.once('close', () => resolve()));
        localProxy.closeAll();
        await closedPromise;
        expect(localProxy.getActiveConnectCount()).toBe(0);
      }
    } finally {
      localProxy.closeAll();
      mockBridge.handleAgentDisconnected(mockHostId);
      terminalHostManager.unregisterAgent(mockHostId, mockControlWs);
      if (typeof (localServer as any).closeAllConnections === 'function') {
        (localServer as any).closeAllConnections();
      }
      await new Promise<void>((resolve) => localServer.close(() => resolve()));
    }

    // 8. Disabled forward proxy -> 405 for CONNECT, 400 JSON for absolute HTTP URI
    const disabledProxy = new HttpForwardProxy({ enabled: false });
    const disabledServer = http.createServer(
      createHubHttpRequestHandler((_req: http.IncomingMessage, res: http.ServerResponse) => {
        res.writeHead(200);
        res.end('should-not-hit-express');
      }, disabledProxy)
    );
    setupHttpForwardProxy(disabledServer, disabledProxy);
    await new Promise<void>((resolve) => disabledServer.listen(0, '127.0.0.1', resolve));
    const disabledPort = (disabledServer.address() as AddressInfo).port;

    try {
      const sock = await connectRawTcp(disabledPort);
      sock.write(`CONNECT example.com:443 HTTP/1.1\r\n\r\n`);
      const { headerText } = await readUntilHeaderEnd(sock);
      expect(headerText).toContain('405 Method Not Allowed');
      sock.destroy();

      const httpDisabled = await new Promise<{ status: number; body: string }>((resolve, reject) => {
        const req = http.request(
          {
            host: '127.0.0.1',
            port: disabledPort,
            method: 'GET',
            path: 'http://example.com/test',
          },
          (res) => {
            const chunks: Buffer[] = [];
            res.on('data', (c) => chunks.push(c));
            res.on('end', () =>
              resolve({ status: res.statusCode || 0, body: Buffer.concat(chunks).toString('utf-8') })
            );
          }
        );
        req.on('error', reject);
        req.end();
      });
      expect(httpDisabled.status).toBe(400);
      expect(JSON.parse(httpDisabled.body).error).toContain('disabled');
    } finally {
      disabledProxy.closeAll();
      if (typeof (disabledServer as any).closeAllConnections === 'function') {
        (disabledServer as any).closeAllConnections();
      }
      await new Promise<void>((resolve) => disabledServer.close(() => resolve()));
    }
  });
});
