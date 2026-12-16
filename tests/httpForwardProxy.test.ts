import http from 'http';
import { EventEmitter } from 'events';
import { AddressInfo } from 'net';
import WebSocket from 'ws';
import { TerminalProxyBridge } from '../src/terminal/services/terminalProxyBridge';
import { terminalHostManager } from '../src/terminal/services/terminalHostManager';
import { setupTerminalWebSocket } from '../src/terminal/routes/terminalWs';
import {
  BIN_MSG_TYPE,
  decodeBinaryPacket,
  decodeControlJsonPacket,
} from '../src/shared/protocol/binaryProtocol';
import config from '../config/default';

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
