import * as fs from 'fs';
import * as path from 'path';
import {
  buildDirectProxyUrl,
  buildDirectProxyExportCommand,
  buildDirectProxyCurlCommand,
  buildDirectProxyClientFields,
  buildPortForwardCommand,
  isLanHostname,
} from '../frontend/src/utils/directProxyUrl';

describe('Frontend TerminalProxyView & UnifiedTerminalView Integration', () => {
  const unifiedPath = path.resolve(__dirname, '../frontend/src/components/UnifiedTerminalView.tsx');
  const proxyViewPath = path.resolve(__dirname, '../frontend/src/components/terminal/TerminalProxyView.tsx');
  const enLocalePath = path.resolve(__dirname, '../frontend/src/i18n/locales/en.ts');
  const zhLocalePath = path.resolve(__dirname, '../frontend/src/i18n/locales/zh.ts');

  it('verifies UnifiedTerminalView.tsx integrates proxy sub-tab', () => {
    expect(fs.existsSync(unifiedPath)).toBe(true);
    const content = fs.readFileSync(unifiedPath, 'utf-8');

    // TerminalSubTab union
    expect(content).toMatch(/type\s+TerminalSubTab\s*=\s*['"]interactive['"]\s*\|\s*['"]files['"]\s*\|\s*['"]cron['"]\s*\|\s*['"]tasks['"]\s*\|\s*['"]proxy['"]/);

    // Imports TerminalProxyView & Globe icon
    expect(content).toContain('TerminalProxyView');
    expect(content).toMatch(/import\s*\{[^}]*Globe[^}]*\}\s*from\s*['"]lucide-react['"]/);

    // Sub-tab button with testid
    expect(content).toContain('data-testid="subtab-proxy"');
    expect(content).toContain("handleSubTabChange('proxy')");

    // Top-bar refresh button
    expect(content).toContain("subTab === 'proxy'");
    expect(content).toContain('proxyRef.current?.refresh()');

    // Workspace mounting
    expect(content).toContain('<TerminalProxyView');
    expect(content).toContain("subTab === 'proxy' ? 'flex' : 'hidden'");
  });

  it('verifies TerminalProxyView.tsx implements Option A layout without HTTP Request Debugger UI', () => {
    expect(fs.existsSync(proxyViewPath)).toBe(true);
    const content = fs.readFileSync(proxyViewPath, 'utf-8');

    // Preserved public exports
    expect(content).toContain('export interface ListeningPortInfo');
    expect(content).toContain('export interface TargetProbeResult');
    expect(content).toContain('export interface TerminalProxyHandle');
    expect(content).toContain('export interface TerminalProxyViewProps');
    expect(content).toContain('export const TerminalProxyView');

    // Port discovery & Option A subcomponent composition
    expect(content).toContain('/api/proxy/');
    expect(content).toContain('/ports');
    expect(content).toContain('<DirectProxyHeroCard');
    expect(content).toContain('<ListeningPortsPanel');
    expect(content).toContain('<TunnelDiagnosticsPanel');
    expect(content).toContain('lg:grid-cols-12');
    expect(content).toContain('lg:col-span-7');
    expect(content).toContain('lg:col-span-5');
    expect(content).toContain('data-testid="mobile-tab-ports"');
    expect(content).toContain('data-testid="mobile-tab-diagnostics"');

    // Empty state & toast & safe clipboard fallback
    expect(content).toContain('TerminalEmptyState');
    expect(content).toContain('ToastPortal');
    expect(content).toContain('navigator.clipboard.writeText');
    expect(content).toContain('copyFailed');
    expect(content).toMatch(/try\s*\{[\s\S]*navigator\.clipboard\.writeText[\s\S]*catch/);

    // Removed HTTP Request Debugger UI & legacy iframe preview hooks
    const proxyDir = path.resolve(__dirname, '../frontend/src/components/terminal/proxy');
    const proxyFiles = [
      proxyViewPath,
      ...fs.readdirSync(proxyDir).map((file) => path.join(proxyDir, file)),
    ];
    const forbiddenHooks = [
      'proxy-request-url-input',
      'proxy-send-request-btn',
      'proxy-import-curl-btn',
      'proxy-curl-input',
      'proxy-curl-apply-btn',
      'proxy-preview-iframe',
      'proxy-load-preview-btn',
      'proxy-open-tab-btn',
      'mobile-tab-request',
      'parseCurlCommand',
    ];
    for (const filePath of proxyFiles) {
      const fileContent = fs.readFileSync(filePath, 'utf-8');
      for (const hook of forbiddenHooks) {
        expect(fileContent).not.toContain(hook);
      }
      expect(fileContent).not.toMatch(/\bindigo-\d+/);
      expect(fileContent).not.toMatch(/\bslate-\d+/);
      expect(fileContent).not.toContain('bg-[var(--bg-elevated)]/95');
    }
  });

  it('verifies i18n locales have proxy translations', () => {
    const enContent = fs.readFileSync(enLocalePath, 'utf-8');
    const zhContent = fs.readFileSync(zhLocalePath, 'utf-8');

    expect(enContent).toContain('proxy:');
    expect(zhContent).toContain('proxy:');

    expect(enContent).toContain('speedtestMode:');
    expect(zhContent).toContain('speedtestMode:');
  });

  it('uses Obsidian Azure primitives, tabular-nums, ToastPortal, and zero legacy indigo/slate/opacity classes across proxy components', () => {
    const proxyDir = path.resolve(__dirname, '../frontend/src/components/terminal/proxy');
    const combined = [
      fs.readFileSync(proxyViewPath, 'utf-8'),
      ...fs.readdirSync(proxyDir).map((f) => fs.readFileSync(path.join(proxyDir, f), 'utf-8')),
    ].join('\n');
    expect(combined).toContain('ui-btn-primary');
    expect(combined).toContain('ToastPortal');
    expect(combined).toContain('tabular-nums');
    expect(combined).not.toMatch(/\bindigo-\d+/);
    expect(combined).not.toMatch(/\bslate-\d+/);
    expect(combined).not.toContain('bg-[var(--bg-elevated)]/95');
  });

  it('buildDirectProxyUrl formats LAN passwordless and WAN keyed/masked URLs with proper encoding', () => {
    for (const lanHost of ['localhost', '127.0.0.1', '192.168.1.10', '10.0.0.5', '172.16.0.2', '100.64.0.1', '[::1]']) {
      expect(isLanHostname(lanHost)).toBe(true);
    }

    const lanRes = buildDirectProxyUrl({
      hostId: 'my-node',
      host: '192.168.1.10:8000',
      hostname: '192.168.1.10',
      adminKey: 'secret-key',
    });
    expect(lanRes).toEqual({
      url: 'http://my-node@192.168.1.10:8000',
      displayUrl: 'http://my-node@192.168.1.10:8000',
      isLan: true,
    });

    const ipv6LanRes = buildDirectProxyUrl({
      hostId: 'my-node',
      host: '[::1]:8000',
      hostname: '[::1]',
      adminKey: 'secret-key',
    });
    expect(ipv6LanRes.isLan).toBe(true);
    expect(ipv6LanRes.url).toBe('http://my-node@[::1]:8000');

    const wanWithKey = buildDirectProxyUrl({
      hostId: 'my-node',
      host: 'hub.example.com:8000',
      hostname: 'hub.example.com',
      adminKey: 'p@ss:1',
    });
    expect(wanWithKey).toEqual({
      url: 'http://my-node:p%40ss%3A1@hub.example.com:8000',
      displayUrl: 'http://my-node:***@hub.example.com:8000',
      isLan: false,
    });

    const wanIpWithKey = buildDirectProxyUrl({
      hostId: 'my-node',
      host: '203.0.113.5:8000',
      hostname: '203.0.113.5',
      adminKey: 'p@ss:1',
    });
    expect(wanIpWithKey.isLan).toBe(false);
    expect(wanIpWithKey.url).toBe('http://my-node:p%40ss%3A1@203.0.113.5:8000');
    expect(wanIpWithKey.displayUrl).toBe('http://my-node:***@203.0.113.5:8000');

    const wanNoKey = buildDirectProxyUrl({
      hostId: 'my-node',
      host: 'hub.example.com:8000',
      hostname: 'hub.example.com',
    });
    expect(wanNoKey).toEqual({
      url: 'http://my-node@hub.example.com:8000',
      displayUrl: 'http://my-node@hub.example.com:8000',
      isLan: false,
    });

    const specialChars = buildDirectProxyUrl({
      hostId: 'my node/1',
      host: '127.0.0.1:8000',
      hostname: '127.0.0.1',
    });
    expect(specialChars.url).toBe('http://my%20node%2F1@127.0.0.1:8000');
  });

  it('buildDirectProxyExportCommand formats shell export command with masked display for WAN', () => {
    const lanCmd = buildDirectProxyExportCommand({
      hostId: 'my-node',
      host: '192.168.1.10:8000',
      hostname: '192.168.1.10',
      adminKey: 'secret-key',
    });
    expect(lanCmd).toEqual({
      command: 'export http_proxy="http://my-node@192.168.1.10:8000" https_proxy="http://my-node@192.168.1.10:8000"',
      displayCommand: 'export http_proxy="http://my-node@192.168.1.10:8000" https_proxy="http://my-node@192.168.1.10:8000"',
      isLan: true,
    });

    const wanCmd = buildDirectProxyExportCommand({
      hostId: 'my-node',
      host: 'hub.example.com:8000',
      hostname: 'hub.example.com',
      adminKey: 'p@ss:1',
    });
    expect(wanCmd).toEqual({
      command:
        'export http_proxy="http://my-node:p%40ss%3A1@hub.example.com:8000" https_proxy="http://my-node:p%40ss%3A1@hub.example.com:8000"',
      displayCommand:
        'export http_proxy="http://my-node:***@hub.example.com:8000" https_proxy="http://my-node:***@hub.example.com:8000"',
      isLan: false,
    });
  });

  it('verifies DirectProxyHeroCard.tsx integrates buildDirectProxyUrl and direct proxy URL bar', () => {
    const heroPath = path.resolve(__dirname, '../frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx');
    const content = fs.readFileSync(heroPath, 'utf-8');
    const enContent = fs.readFileSync(enLocalePath, 'utf-8');
    const zhContent = fs.readFileSync(zhLocalePath, 'utf-8');

    expect(content).toContain('buildDirectProxyUrl');
    expect(content).toContain('buildDirectProxyExportCommand');
    expect(content).toContain('buildDirectProxyCurlCommand');
    expect(content).toContain('buildDirectProxyClientFields');
    expect(content).toContain('data-testid="proxy-direct-url-bar"');
    expect(content).toContain('data-testid="proxy-copy-direct-proxy-btn"');
    expect(enContent).toContain('directProxy:');
    expect(zhContent).toContain('directProxy:');
    expect(enContent).toContain('lanNoAuthBadge:');
    expect(zhContent).toContain('lanNoAuthBadge:');
    expect(enContent).toContain('wanKeyAuthBadge:');
    expect(zhContent).toContain('wanKeyAuthBadge:');
    expect(enContent).toContain('copyDirectUrl:');
    expect(zhContent).toContain('copyDirectUrl:');
    expect(enContent).toContain('copyDirectExport:');
    expect(zhContent).toContain('copyDirectExport:');
  });

  it('buildDirectProxyCurlCommand formats LAN passwordless and WAN keyed/masked curl commands', () => {
    const lanCurl = buildDirectProxyCurlCommand({
      hostId: 'my-node',
      host: '192.168.1.10:8000',
      hostname: '192.168.1.10',
      adminKey: 'secret',
    });
    expect(lanCurl).toEqual({
      command: 'curl -x "http://my-node@192.168.1.10:8000" https://ifconfig.me',
      displayCommand: 'curl -x "http://my-node@192.168.1.10:8000" https://ifconfig.me',
      isLan: true,
    });

    const wanCurl = buildDirectProxyCurlCommand({
      hostId: 'my-node',
      host: 'hub.example.com:8000',
      hostname: 'hub.example.com',
      adminKey: 'p@ss:1',
    });
    expect(wanCurl).toEqual({
      command: 'curl -x "http://my-node:p%40ss%3A1@hub.example.com:8000" https://ifconfig.me',
      displayCommand: 'curl -x "http://my-node:***@hub.example.com:8000" https://ifconfig.me',
      isLan: false,
    });
  });

  it('buildDirectProxyClientFields extracts server/port/raw-username/password across LAN, WAN, implicit ports, and IPv6', () => {
    const lanFields = buildDirectProxyClientFields({
      hostId: 'my node/1',
      host: '192.168.1.10:8000',
      hostname: '192.168.1.10',
      adminKey: 'secret',
    });
    expect(lanFields).toEqual({
      server: '192.168.1.10',
      port: '8000',
      username: 'my node/1',
      password: '',
      maskedPassword: '',
      isLan: true,
    });

    const wanHttpsFields = buildDirectProxyClientFields({
      hostId: 'my-node',
      host: 'hub.example.com',
      hostname: 'hub.example.com',
      protocol: 'https:',
      adminKey: 'p@ss:1',
    });
    expect(wanHttpsFields).toEqual({
      server: 'hub.example.com',
      port: '443',
      username: 'my-node',
      password: 'p@ss:1',
      maskedPassword: '***',
      isLan: false,
    });

    const wanHttpNoKeyFields = buildDirectProxyClientFields({
      hostId: 'my-node',
      host: 'hub.example.com',
      hostname: 'hub.example.com',
      protocol: 'http:',
    });
    expect(wanHttpNoKeyFields).toEqual({
      server: 'hub.example.com',
      port: '80',
      username: 'my-node',
      password: '',
      maskedPassword: '',
      isLan: false,
    });

    const ipv6Explicit = buildDirectProxyClientFields({
      hostId: 'my-node',
      host: '[::1]:8000',
      hostname: '[::1]',
      adminKey: 'secret',
    });
    expect(ipv6Explicit).toEqual({
      server: '::1',
      port: '8000',
      username: 'my-node',
      password: '',
      maskedPassword: '',
      isLan: true,
    });

    const ipv6ImplicitHttps = buildDirectProxyClientFields({
      hostId: 'my-node',
      host: '[::1]',
      hostname: '[::1]',
      protocol: 'https:',
      adminKey: 'secret',
    });
    expect(ipv6ImplicitHttps).toEqual({
      server: '::1',
      port: '443',
      username: 'my-node',
      password: '',
      maskedPassword: '',
      isLan: true,
    });
  });

  it('buildPortForwardCommand formats loopback/wildcard vs non-loopback addresses and rejects invalid ports', () => {
    expect(buildPortForwardCommand('n1', 3000, '127.0.0.1')).toBe('gt forward n1 3000:3000');
    expect(buildPortForwardCommand('n1', 5432, '0.0.0.0')).toBe('gt forward n1 5432:5432');
    expect(buildPortForwardCommand('n1', 8080, '10.0.0.5')).toBe('gt forward n1 8080:10.0.0.5:8080');
    expect(buildPortForwardCommand('n1', 0, '127.0.0.1')).toBeNull();
    expect(buildPortForwardCommand('n1', 70000, '127.0.0.1')).toBeNull();
    expect(buildPortForwardCommand('n1', Number.NaN, '127.0.0.1')).toBeNull();
  });

  it('verifies DirectProxyHeroCard.tsx, ListeningPortsPanel.tsx, and redesign i18n keys exist and follow Obsidian Azure rules', () => {
    const heroPath = path.resolve(__dirname, '../frontend/src/components/terminal/proxy/DirectProxyHeroCard.tsx');
    const portsPath = path.resolve(__dirname, '../frontend/src/components/terminal/proxy/ListeningPortsPanel.tsx');

    expect(fs.existsSync(heroPath)).toBe(true);
    expect(fs.existsSync(portsPath)).toBe(true);

    const heroContent = fs.readFileSync(heroPath, 'utf-8');
    expect(heroContent).toContain('export const DirectProxyHeroCard');
    expect(heroContent).toContain('data-testid="proxy-direct-hero"');
    expect(heroContent).toContain('data-testid="direct-proxy-mode-url"');
    expect(heroContent).toContain('data-testid="direct-proxy-mode-export"');
    expect(heroContent).toContain('data-testid="direct-proxy-mode-curl"');
    expect(heroContent).toContain('data-testid="direct-proxy-mode-fields"');
    expect(heroContent).toContain('data-testid="direct-proxy-fields-grid"');
    expect(heroContent).toContain('data-testid="proxy-copy-direct-proxy-btn"');
    expect(heroContent).toContain('data-testid="proxy-copy-proxy-btn"');
    expect(heroContent).not.toMatch(/\bindigo-\d+/);
    expect(heroContent).not.toMatch(/\bslate-\d+/);

    const portsContent = fs.readFileSync(portsPath, 'utf-8');
    expect(portsContent).toContain('export const ListeningPortsPanel');
    expect(portsContent).toContain('data-testid="proxy-ports-filter-input"');
    expect(portsContent).toContain('data-testid="proxy-ports-refresh-btn"');
    expect(portsContent).toContain('data-testid="proxy-copy-forward-btn"');
    expect(portsContent).toContain('proxy-port-row-');
    expect(portsContent).toContain('buildPortForwardCommand');
    expect(portsContent).not.toMatch(/\bindigo-\d+/);
    expect(portsContent).not.toMatch(/\bslate-\d+/);

    const enContent = fs.readFileSync(enLocalePath, 'utf-8');
    const zhContent = fs.readFileSync(zhLocalePath, 'utf-8');
    const requiredKeys = [
      'directProxyTitle:',
      'directProxyTabUrl:',
      'directProxyTabExport:',
      'directProxyTabCurl:',
      'directProxyTabFields:',
      'clientFieldServer:',
      'clientFieldPort:',
      'clientFieldUsername:',
      'clientFieldPassword:',
      'passwordNotRequired:',
      'cliProxyFallback:',
      'cliProxyFallbackHint:',
      'portsPanelTitle:',
      'filterPortsPlaceholder:',
      'noMatchingPorts:',
      'mobileTabPorts:',
      'mobileTabDiagnostics:',
      'copyFailed:',
      'endpointLocal:',
      'endpointCurrent:',
      'egressIpLabel:',
      'egressIpLoading:',
      'egressIpFailed:',
      'egressIpRefresh:',
    ];
    for (const key of requiredKeys) {
      expect(enContent).toContain(key);
      expect(zhContent).toContain(key);
    }

    // Local direct default & egress IP badge checks
    expect(heroContent).toContain("useState<'local' | 'current'>('local')");
    expect(heroContent).toContain('data-testid="direct-proxy-endpoint-local"');
    expect(heroContent).toContain('data-testid="direct-proxy-endpoint-current"');
    expect(heroContent).toContain('data-testid="proxy-egress-ip-badge"');
    expect(heroContent).toContain('data-testid="proxy-egress-refresh-btn"');

    const proxyViewContent = fs.readFileSync(proxyViewPath, 'utf-8');
    expect(proxyViewContent).toContain('127.0.0.1:');
    expect(proxyViewContent).toContain('activeHostName');
    expect(proxyViewContent).toContain('hubPort');
    expect(proxyViewContent).toContain('/egress');

    const selectorContent = fs.readFileSync(
      path.resolve(__dirname, '../frontend/src/components/terminal/TerminalHostSelector.tsx'),
      'utf-8'
    );
    expect(selectorContent).toContain('onHostsMetaChange');
    expect(selectorContent).toContain('hubPort');

    const unifiedContent = fs.readFileSync(unifiedPath, 'utf-8');
    expect(unifiedContent).toContain('activeHostName=');
    expect(unifiedContent).toContain('hubPort=');
  });

  it('verifies TunnelDiagnosticsPanel.tsx implements speedtest, outbound probe, and host-switch abort/reset guards', () => {
    const diagPath = path.resolve(__dirname, '../frontend/src/components/terminal/proxy/TunnelDiagnosticsPanel.tsx');
    expect(fs.existsSync(diagPath)).toBe(true);

    const content = fs.readFileSync(diagPath, 'utf-8');
    expect(content).toContain('export const TunnelDiagnosticsPanel');
    expect(content).toContain('data-testid="speedtest-size-select"');
    expect(content).toContain('data-testid="speedtest-start-btn"');
    expect(content).toContain('data-testid="speedtest-probe-btn"');
    expect(content).toContain('data-testid="speedtest-custom-probe-input"');
    expect(content).toContain('/speedtest/ping');
    expect(content).toContain('/speedtest/download');
    expect(content).toContain('/speedtest/upload');
    expect(content).toContain('/speedtest/probe');
    expect(content).toContain('AbortController');
    expect(content).toContain('activeHostIdRef');
    expect(content).toContain('tabular-nums');
    expect(content).toContain('ui-btn-primary');
    expect(content).not.toMatch(/\bindigo-\d+/);
    expect(content).not.toMatch(/\bslate-\d+/);
  });
});
