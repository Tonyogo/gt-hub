import http from 'http';
import { AddressInfo } from 'net';
import WebSocket from 'ws';
import app from '../src/server/app';
import { setupTerminalWebSocket } from '../src/terminal/routes/terminalWs';
import { terminalHostManager } from '../src/terminal/services/terminalHostManager';
import { terminalProxyBridge } from '../src/terminal/services/terminalProxyBridge';
import {
  BIN_MSG_TYPE,
  decodeBinaryPacket,
  decodeControlJsonPacket,
  encodeBinaryPacket,
  encodeControlJsonPacket,
  negotiateProtocolCapabilities,
} from '../src/shared/protocol/binaryProtocol';
import config from '../config/default';

function waitFor(predicate: () => boolean, timeoutMs = 4000): Promise<void> {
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

describe('Proxy Data Channels (Task 1: Capabilities & agent-data-ws Route)', () => {
  const originalKey = config.adminSecretKey;
  const adminSecret = 'test-secret-proxy-data-channels';

  let hubServer: http.Server;
  let hubPort: number;
  let hubWss: any;

  beforeAll(async () => {
    config.adminSecretKey = adminSecret;
    hubServer = http.createServer(app);
    hubWss = setupTerminalWebSocket(hubServer);
    await new Promise<void>((resolve) => {
      hubServer.listen(0, '127.0.0.1', () => {
        hubPort = (hubServer.address() as AddressInfo).port;
        resolve();
      });
    });
  });

  afterAll(async () => {
    config.adminSecretKey = originalKey;
    try {
      hubWss?.closeAllClients?.(1001, 'Test teardown');
      hubWss?.close?.();
    } catch {}
    if (typeof (hubServer as any).closeAllConnections === 'function') {
      (hubServer as any).closeAllConnections();
    }
    await new Promise<void>((resolve) => hubServer.close(() => resolve()));
  });

  it('negotiateProtocolCapabilities parses proxyDataChannels and clamps maxProxyChunk to [32768, 65536]', () => {
    const absent = negotiateProtocolCapabilities(new URLSearchParams('hostId=h1'));
    expect((absent as any).proxyDataChannels).toBe(false);
    expect((absent as any).maxProxyChunk).toBe(32768);

    const enabled = negotiateProtocolCapabilities(
      new URLSearchParams('hostId=h2&protocolVersion=2&proxyDataChannels=1&maxProxyChunk=65536')
    );
    expect((enabled as any).proxyDataChannels).toBe(true);
    expect((enabled as any).maxProxyChunk).toBe(65536);

    const tooSmall = negotiateProtocolCapabilities(
      new URLSearchParams('proxyDataChannels=true&maxProxyChunk=1024')
    );
    expect((tooSmall as any).proxyDataChannels).toBe(true);
    expect((tooSmall as any).maxProxyChunk).toBe(32768);

    const tooLarge = negotiateProtocolCapabilities(
      new URLSearchParams('proxyDataChannels=1&maxProxyChunk=262144')
    );
    expect((tooLarge as any).proxyDataChannels).toBe(true);
    expect((tooLarge as any).maxProxyChunk).toBe(65536);
  });

  it('control agent-ws with proxyDataChannels=1 receives registered with proxyDataSessionId and recommendedDataChannels', async () => {
    const hostId = 'pdc-task1-reg-host';
    let registeredMsg: any = null;

    const agentWs = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-ws?hostId=${hostId}&name=PdcNode1&protocolVersion=2&binaryControl=1&proxyDataChannels=1&maxProxyChunk=65536`,
      { headers: { 'x-admin-key': adminSecret } }
    );

    agentWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (isBinary) {
        const decoded = decodeBinaryPacket(data);
        if (decoded?.msgType === BIN_MSG_TYPE.CONTROL_JSON) {
          const ctrl = decodeControlJsonPacket(data);
          if (ctrl?.type === 'registered') {
            registeredMsg = ctrl;
          }
        }
      }
    });

    await waitFor(() => registeredMsg !== null);

    expect(registeredMsg.capabilities?.proxyDataChannels).toBe(true);
    expect(registeredMsg.capabilities?.maxProxyChunk).toBe(65536);
    expect(typeof registeredMsg.proxyDataSessionId).toBe('string');
    expect(registeredMsg.proxyDataSessionId.startsWith('pds-')).toBe(true);
    expect(registeredMsg.recommendedDataChannels).toBe(4);

    agentWs.close();
    await waitFor(() => agentWs.readyState === WebSocket.CLOSED);
    terminalHostManager.unregisterAgent(hostId, agentWs);
  });

  it('rejects /api/terminal/agent-data-ws without valid x-admin-key (401) and closes mismatched sessionId with 1008', async () => {
    const hostId = 'pdc-task1-auth-host';
    let registeredMsg: any = null;

    const agentWs = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-ws?hostId=${hostId}&name=PdcNode2&protocolVersion=2&binaryControl=1&proxyDataChannels=1&maxProxyChunk=65536`,
      { headers: { 'x-admin-key': adminSecret } }
    );

    agentWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (isBinary) {
        const ctrl = decodeControlJsonPacket(data);
        if (ctrl?.type === 'registered') {
          registeredMsg = ctrl;
        }
      }
    });

    await waitFor(() => registeredMsg !== null);

    // 1. Missing/invalid x-admin-key -> HTTP 401
    const unauthErr = await new Promise<Error>((resolve) => {
      const badAuthWs = new WebSocket(
        `ws://127.0.0.1:${hubPort}/api/terminal/agent-data-ws?hostId=${hostId}&sessionId=${registeredMsg.proxyDataSessionId}&channelId=0&binaryControl=1`
      );
      badAuthWs.on('error', (err) => resolve(err));
    });
    expect(unauthErr.message).toContain('401');

    // 2. Mismatched sessionId -> WS close 1008
    const closeCode = await new Promise<number>((resolve) => {
      const badSessionWs = new WebSocket(
        `ws://127.0.0.1:${hubPort}/api/terminal/agent-data-ws?hostId=${hostId}&sessionId=pds-wrong-session&channelId=0&binaryControl=1`,
        { headers: { 'x-admin-key': adminSecret } }
      );
      badSessionWs.on('close', (code) => resolve(code));
    });
    expect(closeCode).toBe(1008);

    agentWs.close();
    await waitFor(() => agentWs.readyState === WebSocket.CLOSED);
    terminalHostManager.unregisterAgent(hostId, agentWs);
  });
});

describe('Proxy Data Channels (Task 2: Pool, Routing, Fault Isolation & Zero-Copy)', () => {
  const originalKey = config.adminSecretKey;
  const adminSecret = 'test-secret-proxy-data-pool';

  let hubServer: http.Server;
  let hubPort: number;
  let hubWss: any;

  beforeAll(async () => {
    config.adminSecretKey = adminSecret;
    hubServer = http.createServer(app);
    hubWss = setupTerminalWebSocket(hubServer);
    await new Promise<void>((resolve) => {
      hubServer.listen(0, '127.0.0.1', () => {
        hubPort = (hubServer.address() as AddressInfo).port;
        resolve();
      });
    });
  });

  afterAll(async () => {
    config.adminSecretKey = originalKey;
    try {
      hubWss?.closeAllClients?.(1001, 'Test teardown');
      hubWss?.close?.();
    } catch {}
    if (typeof (hubServer as any).closeAllConnections === 'function') {
      (hubServer as any).closeAllConnections();
    }
    await new Promise<void>((resolve) => hubServer.close(() => resolve()));
  });

  async function connectControlAgent(hostId: string) {
    let registeredMsg: any = null;
    const controlConnects: any[] = [];
    const agentWs = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-ws?hostId=${hostId}&name=${hostId}&protocolVersion=2&binaryControl=1&proxyDataChannels=1&maxProxyChunk=65536`,
      { headers: { 'x-admin-key': adminSecret } }
    );
    agentWs.on('message', (data: Buffer, isBinary: boolean) => {
      if (isBinary) {
        const ctrl = decodeControlJsonPacket(data);
        if (ctrl?.type === 'registered') {
          registeredMsg = ctrl;
        } else if (ctrl?.type === 'proxy_tcp_connect') {
          controlConnects.push(ctrl);
        }
      }
    });
    await waitFor(() => registeredMsg !== null);
    return { agentWs, registeredMsg, controlConnects };
  }

  async function connectDataChannel(hostId: string, sessionId: string, channelId: number) {
    const receivedConnects: string[] = [];
    const receivedData = new Map<string, Buffer[]>();
    const ws = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/agent-data-ws?hostId=${hostId}&sessionId=${sessionId}&channelId=${channelId}&binaryControl=1`,
      { headers: { 'x-admin-key': adminSecret } }
    );
    ws.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const decoded = decodeBinaryPacket(data);
      if (!decoded) return;
      if (decoded.msgType === BIN_MSG_TYPE.CONTROL_JSON) {
        const ctrl = decodeControlJsonPacket(data);
        if (ctrl?.type === 'proxy_tcp_connect') {
          receivedConnects.push(ctrl.streamId);
          ws.send(encodeControlJsonPacket({ type: 'proxy_tcp_connected', streamId: ctrl.streamId }, ctrl.streamId));
        }
      } else if (decoded.msgType === BIN_MSG_TYPE.PROXY_TCP_DATA) {
        if (!receivedData.has(decoded.id)) receivedData.set(decoded.id, []);
        receivedData.get(decoded.id)!.push(Buffer.from(decoded.payload));
        // Echo back on this same data channel
        ws.send(encodeBinaryPacket(BIN_MSG_TYPE.PROXY_TCP_DATA, decoded.id, decoded.payload));
      }
    });
    await new Promise<void>((resolve, reject) => {
      ws.once('open', resolve);
      ws.once('error', reject);
    });
    return { ws, receivedConnects, receivedData };
  }

  async function connectCliProxy(hostId: string) {
    const connectedStreams = new Set<string>();
    const closedStreams = new Map<string, any>();
    const echoedData = new Map<string, Buffer[]>();

    const ws = new WebSocket(
      `ws://127.0.0.1:${hubPort}/api/terminal/proxy-ws?hostId=${hostId}&binaryControl=1`,
      { headers: { 'x-admin-key': adminSecret } }
    );
    ws.on('message', (data: Buffer, isBinary: boolean) => {
      if (!isBinary) return;
      const decoded = decodeBinaryPacket(data);
      if (!decoded) return;
      if (decoded.msgType === BIN_MSG_TYPE.CONTROL_JSON) {
        const ctrl = decodeControlJsonPacket(data);
        if (ctrl?.type === 'proxy_tcp_connected') {
          connectedStreams.add(ctrl.streamId);
        } else if (ctrl?.type === 'proxy_tcp_close') {
          closedStreams.set(ctrl.streamId, ctrl);
        }
      } else if (decoded.msgType === BIN_MSG_TYPE.PROXY_TCP_DATA) {
        if (!echoedData.has(decoded.id)) echoedData.set(decoded.id, []);
        echoedData.get(decoded.id)!.push(Buffer.from(decoded.payload));
      }
    });
    await new Promise<void>((resolve, reject) => {
      ws.once('open', resolve);
      ws.once('error', reject);
    });
    return { ws, connectedStreams, closedStreams, echoedData };
  }

  it('balances 8 concurrent streams across 4 agent-data-ws channels (2 each, 0 on control) and relays sticky zero-copy data', async () => {
    const hostId = 'pdc-task2-balance-host';
    const { agentWs, registeredMsg, controlConnects } = await connectControlAgent(hostId);
    const channels = await Promise.all(
      [0, 1, 2, 3].map((i) => connectDataChannel(hostId, registeredMsg.proxyDataSessionId, i))
    );
    await waitFor(() => terminalProxyBridge.getDataChannelCount(hostId) === 4);

    const cli = await connectCliProxy(hostId);

    for (let i = 0; i < 8; i++) {
      const streamId = `s-bal-${i}`;
      cli.ws.send(
        encodeControlJsonPacket({
          type: 'proxy_tcp_connect',
          streamId,
          host: '127.0.0.1',
          port: 9000 + i,
        })
      );
    }

    await waitFor(() => cli.connectedStreams.size === 8);

    expect(controlConnects.length).toBe(0);
    for (const ch of channels) {
      expect(ch.receivedConnects.length).toBe(2);
    }

    // Sticky routing & zero-copy forwarding check
    const payload = Buffer.from('sticky-zero-copy-binary-\x00\x01\xfe\xff-payload');
    for (let i = 0; i < 8; i++) {
      const streamId = `s-bal-${i}`;
      cli.ws.send(encodeBinaryPacket(BIN_MSG_TYPE.PROXY_TCP_DATA, streamId, payload));
    }

    await waitFor(() => {
      for (let i = 0; i < 8; i++) {
        const chunks = cli.echoedData.get(`s-bal-${i}`);
        if (!chunks || chunks.length === 0) return false;
      }
      return true;
    });

    for (let chIdx = 0; chIdx < 4; chIdx++) {
      const ch = channels[chIdx];
      expect(ch.receivedData.size).toBe(2);
      for (const streamId of ch.receivedConnects) {
        expect(Buffer.concat(ch.receivedData.get(streamId) || []).equals(payload)).toBe(true);
        expect(Buffer.concat(cli.echoedData.get(streamId) || []).equals(payload)).toBe(true);
      }
    }

    cli.ws.close();
    for (const ch of channels) ch.ws.close();
    agentWs.close();
    await waitFor(() => agentWs.readyState === WebSocket.CLOSED);
    terminalHostManager.unregisterAgent(hostId, agentWs);
  });

  it('isolates single-channel drop to only streams bound to that channel while siblings and control remain active', async () => {
    const hostId = 'pdc-task2-isolation-host';
    const { agentWs, registeredMsg } = await connectControlAgent(hostId);
    const channels = await Promise.all(
      [0, 1, 2, 3].map((i) => connectDataChannel(hostId, registeredMsg.proxyDataSessionId, i))
    );
    await waitFor(() => terminalProxyBridge.getDataChannelCount(hostId) === 4);

    const cli = await connectCliProxy(hostId);
    for (let i = 0; i < 8; i++) {
      cli.ws.send(
        encodeControlJsonPacket({
          type: 'proxy_tcp_connect',
          streamId: `s-iso-${i}`,
          host: '127.0.0.1',
          port: 9100 + i,
        })
      );
    }
    await waitFor(() => cli.connectedStreams.size === 8);

    const droppedStreams = new Set(channels[1].receivedConnects);
    expect(droppedStreams.size).toBe(2);

    // Force-terminate channel #1
    channels[1].ws.terminate();

    await waitFor(() => cli.closedStreams.size === 2 && terminalProxyBridge.getDataChannelCount(hostId) === 3);

    for (const streamId of droppedStreams) {
      expect(cli.closedStreams.get(streamId)?.code).toBe('ECONNRESET');
    }

    // Control WS must remain open and sibling streams on #0/#2/#3 must still relay
    expect(agentWs.readyState).toBe(WebSocket.OPEN);
    const siblingStreams = [
      ...channels[0].receivedConnects,
      ...channels[2].receivedConnects,
      ...channels[3].receivedConnects,
    ];
    for (const streamId of siblingStreams) {
      expect(cli.closedStreams.has(streamId)).toBe(false);
      const msg = Buffer.from(`still-alive-${streamId}`);
      cli.ws.send(encodeBinaryPacket(BIN_MSG_TYPE.PROXY_TCP_DATA, streamId, msg));
    }

    await waitFor(() =>
      siblingStreams.every((id) => Buffer.concat(cli.echoedData.get(id) || []).toString() === `still-alive-${id}`)
    );

    cli.ws.close();
    for (const ch of channels) {
      if (ch.ws.readyState === WebSocket.OPEN) ch.ws.close();
    }
    agentWs.close();
    await waitFor(() => agentWs.readyState === WebSocket.CLOSED);
    terminalHostManager.unregisterAgent(hostId, agentWs);
  });

  it('falls back to primary agent-ws when 0 data channels exist, enforces 16-channel cap, and closes all data channels on control disconnect', async () => {
    const hostId = 'pdc-task2-fallback-cap-host';
    const { agentWs, registeredMsg, controlConnects } = await connectControlAgent(hostId);
    const cli = await connectCliProxy(hostId);

    // 1. Fallback to primary agent-ws with 0 data channels
    cli.ws.send(
      encodeControlJsonPacket({
        type: 'proxy_tcp_connect',
        streamId: 's-fallback-0',
        host: '127.0.0.1',
        port: 9200,
      })
    );
    await waitFor(() => controlConnects.some((c) => c.streamId === 's-fallback-0'));
    cli.ws.send(encodeControlJsonPacket({ type: 'proxy_tcp_close', streamId: 's-fallback-0' }));

    // 2. Open 16 data channels (cap = 16)
    const channels = [];
    for (let i = 0; i < 16; i++) {
      channels.push(await connectDataChannel(hostId, registeredMsg.proxyDataSessionId, i));
    }
    await waitFor(() => terminalProxyBridge.getDataChannelCount(hostId) === 16);

    // 3. 17th data channel rejected with 1008
    const close17 = await new Promise<number>((resolve) => {
      const extraWs = new WebSocket(
        `ws://127.0.0.1:${hubPort}/api/terminal/agent-data-ws?hostId=${hostId}&sessionId=${registeredMsg.proxyDataSessionId}&channelId=16&binaryControl=1`,
        { headers: { 'x-admin-key': adminSecret } }
      );
      extraWs.on('close', (code) => resolve(code));
    });
    expect(close17).toBe(1008);

    // 4. Disconnecting control agent-ws closes all 16 data channels
    const closedDataPromises = channels.map(
      (ch) => new Promise<void>((resolve) => ch.ws.once('close', () => resolve()))
    );
    cli.ws.close();
    agentWs.close();
    await Promise.all(closedDataPromises);
    await waitFor(() => terminalProxyBridge.getDataChannelCount(hostId) === 0);
    terminalHostManager.unregisterAgent(hostId, agentWs);
  });
});
