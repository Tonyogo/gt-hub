import { Router } from 'express';
import { DownloadController } from './downloadController';

const router = Router();

router.get(['/install.sh', '/api/terminal/install'], DownloadController.getInstallScript);
router.get(['/install.ps1', '/api/terminal/install.ps1'], DownloadController.getInstallPowerShellScript);
router.get(['/gt/latest', '/api/terminal/gt/latest'], DownloadController.getLatestManifest);
router.get(['/gt/releases/:version/:asset', '/api/terminal/gt/releases/:version/:asset'], DownloadController.getReleaseAsset);
router.get(['/gt', '/api/terminal/gt'], DownloadController.getGtBundle);

export default router;
