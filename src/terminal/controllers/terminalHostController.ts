import { Request, Response } from 'express';
import { terminalHostManager } from '../services/terminalHostManager';
import { getVersionInfo } from '../../shared/version';
import config from '../../server/config/default';

class TerminalHostController {
  public async getHosts(req: Request, res: Response): Promise<void> {
    const hosts = terminalHostManager.getHosts();
    const serverUptimeMs = Math.floor(process.uptime() * 1000);
    const serverStartTime = Date.now() - serverUptimeMs;
    res.json({
      success: true,
      hosts,
      timezone: config.timeZone,
      hubPort: Number(config.port) || 8000,
      serverStartTime,
      serverUptimeMs,
    });
  }

  public async pruneOfflineHosts(req: Request, res: Response): Promise<void> {
    const prunedIds = terminalHostManager.pruneOfflineHosts(0);
    res.json({
      success: true,
      prunedCount: prunedIds.length,
      prunedIds,
    });
  }

  public async getVersion(req: Request, res: Response): Promise<void> {
    res.json({ success: true, ...getVersionInfo(), timezone: config.timeZone });
  }
}

export const terminalHostController = new TerminalHostController();
export default terminalHostController;

