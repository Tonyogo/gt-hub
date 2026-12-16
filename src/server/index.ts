import http from 'http';
import app from './app';
import config from './config/default';
import logger from '../utils/logger';
import { setupTerminalWebSocket } from '../terminal/routes/terminalWs';
import {
  HttpForwardProxy,
  createHubHttpRequestHandler,
  setupHttpForwardProxy,
} from '../terminal/services/httpForwardProxy';
import { validateSecurityConfig } from './config/securityValidator';
import { getLocalIp } from '../agent/daemon';

const forwardProxy = new HttpForwardProxy({
  enabled: config.forwardProxyEnabled,
  lanNoAuth: config.forwardProxyLanNoAuth,
});
const server = http.createServer(createHubHttpRequestHandler(app, forwardProxy));
setupHttpForwardProxy(server, forwardProxy);
const wss = setupTerminalWebSocket(server);

let isShuttingDown = false;

export async function gracefulShutdown(signal = 'SIGTERM', timeoutMs = 5000): Promise<void> {
  if (isShuttingDown) return;
  isShuttingDown = true;
  logger.info(`[Shutdown] Received ${signal}. Starting graceful shutdown...`);

  // 1. Close WebSocket clients with 1001 Going Away and active forward proxy tunnels
  try {
    forwardProxy.closeAll();
  } catch (err: any) {
    logger.warn(`[Shutdown] Error closing forward proxy tunnels: ${err.message}`);
  }
  try {
    if (typeof (wss as any).closeAllClients === 'function') {
      (wss as any).closeAllClients(1001, 'Server shutting down');
    }
  } catch (err: any) {
    logger.warn(`[Shutdown] Error closing WebSocket clients: ${err.message}`);
  }

  // 2. Stop accepting new HTTP requests and close server
  return new Promise((resolve) => {
    const forceExitTimer = setTimeout(() => {
      logger.warn('[Shutdown] Graceful shutdown timed out. Forcing process exit.');
      if (process.env.NODE_ENV !== 'test') {
        process.exit(1);
      }
      resolve();
    }, timeoutMs);
    forceExitTimer.unref();

    server.close((err) => {
      clearTimeout(forceExitTimer);
      if (err) {
        logger.error(`[Shutdown] Error during server close: ${err.message}`);
      } else {
        logger.info('[Shutdown] HTTP and WebSocket server closed cleanly.');
      }
      if (process.env.NODE_ENV !== 'test') {
        process.exit(0);
      }
      resolve();
    });

    if (typeof (server as any).closeIdleConnections === 'function') {
      (server as any).closeIdleConnections();
    }
  });
}

if (process.env.NODE_ENV !== 'test') {
  process.on('unhandledRejection', (reason) => {
    logger.error(`[UnhandledRejection] Server caught unhandled rejection: ${reason}`);
  });

  process.on('uncaughtException', (err) => {
    logger.error(`[UncaughtException] Server caught uncaught exception: ${err.message}`, { stack: err.stack });
  });

  const handleSignal = (signal: string) => {
    gracefulShutdown(signal).catch((err) => {
      logger.error(`[Shutdown] Unhandled error during shutdown: ${err.message}`);
      process.exit(1);
    });
  };

  process.on('SIGTERM', () => handleSignal('SIGTERM'));
  process.on('SIGINT', () => handleSignal('SIGINT'));

  validateSecurityConfig({
    secretKey: String(config.adminSecretKey || ''),
  });

  const listenPort = Number(config.port) || 8000;
  const listenHost = String(config.host || '0.0.0.0');

  server.listen(listenPort, listenHost, () => {
    const lanIp = getLocalIp();
    logger.info(`gt-hub server is running on http://${listenHost}:${listenPort}`);
    logger.info(`[Server] Local:   http://127.0.0.1:${listenPort}`);
    logger.info(`[Server] Network: http://${lanIp}:${listenPort}`);
    logger.info(`[Config] Server timezone configured as: ${config.timeZone}`);
    logger.info(`WebSocket endpoints enabled: /api/terminal/ws, /api/terminal/agent-ws, /api/terminal/exec-ws`);
    logger.info(
      `HTTP/HTTPS forward proxy ${config.forwardProxyEnabled ? 'enabled' : 'disabled'} on main port (LAN no-auth: ${config.forwardProxyLanNoAuth ? 'enabled' : 'disabled'})`
    );
  });
}

export { server, app, wss, forwardProxy };
export default server;
