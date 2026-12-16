import http from 'http';
import { AddressInfo } from 'net';
import WebSocket from 'ws';
import app from '../src/server/app';
import { setupTerminalWebSocket } from '../src/terminal/routes/terminalWs';
import { terminalHostManager } from '../src/terminal/services/terminalHostManager';
import {
  BIN_MSG_TYPE,
  decodeBinaryPacket,
  decodeControlJsonPacket,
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
