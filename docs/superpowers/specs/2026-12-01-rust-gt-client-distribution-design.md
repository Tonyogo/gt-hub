# Rust 版 `gt` 客户端接入与安装分发体系重构设计规范

> **日期**：2026-12-01  
> **状态**：待审阅  
> **关联仓库**：`Tonyogo/gt-hub`（服务端 / Web UI / 分发网关）、`Tonyogo/gt-client`（独立 Rust CLI & Agent 仓库）  
> **架构选型**：Hub 代理缓存 + 本地离线目录覆盖 + 跨平台安装脚本（`install.sh` / `install.ps1`）+ Node 运行时兜底

---

## 1. 背景与目标

### 1.1 现存问题
1. **安装脚本强依赖 Node.js 18+ 且丢失原生 PTY**：`scripts/install-gt.sh` 强制要求系统预装 `node >= 18`；`dist/gt.js` 将 `node-pty` 设为外部依赖，分发到客户端后退化为降级 PTY。
2. **GitHub 兜底链接 404**：`scripts/install-gt.sh` 的兜底地址 `raw.githubusercontent.com/Tonyogo/gt-hub/main/dist/gt.js` 指向被 `.gitignore` 忽略的 `dist/` 目录，外网直装或回退时必然失败。
3. **完整性校验缺失与危险兜底**：仅通过 `grep -q "gt (Gemini Terminal)"` 检验下载内容，无 SHA-256 校验；`DownloadController.getGtBundle` 在缺少 `dist/gt.js` 时会误返回开发包装脚本 `scripts/gt.js`。
4. **原子替换与脚本缺陷**：先落 `/tmp` 再跨分区 `mv` 容易出现非原子拷贝或 `ETXTBSY`；存在冗余 `SUDO_USER` 死分支、不支持 `GT_INSTALL_DIR`/`GT_VERSION`、将 `~/.local/bin` 追加到 `PATH` 末尾、未开启 `set -uo pipefail`，且不支持 Windows。
5. **反代子路径与 Web UI 指引失真**：`getInstallScript` 未考虑 `X-Forwarded-Prefix` 子路径；`TerminalHostSelector.tsx` 仍引导用户执行不存在的 `gt run -d --name="my-server"` 并错误提示“需 Node.js 18+”。

### 1.2 核心目标与硬约束
1. **两仓库解耦**：`gt-hub` 不引入 Rust 工具链编译，`gt-client` 继续通过 GitHub Releases 发布 5 平台原生构建包及 `SHA256SUMS.txt`。
2. **内网/无外网可用**：`gt-hub` 提供带磁盘缓存的发行版代理网关（支持预放离线包目录），目标机器只需连通 Hub 即可完成 SHA-256 校验安装。
3. **平滑迁移**：验证并保持与 `~/.gt/`（`config.json`、`agent.json`、`agent.log`、`cron.json`）及 `gt agent status/restart` 完全兼容；旧 `GET /gt`（Node bundle）保留兼容，仅在 `GT_RUNTIME=node` 或无对应 Rust 架构时回退使用。
4. **零破坏性变更**：遵循 `PROTOCOL_VERSION = 2`（见 `docs/rust-client-protocol.md`），不改变服务端与 Agent 既有 WebSocket/HTTP 协议契约。

---

## 2. 第 1 节：服务端 `gtReleaseService` 与分发路由设计

### 2.1 配置与环境变量
| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `GT_CLIENT_REPO` | `Tonyogo/gt-client` | Rust 客户端 GitHub 仓库（校验 `^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`） |
| `GT_CLIENT_VERSION` | `latest` | 默认分发版本；锁定为具体 tag（如 `v0.1.0`）时解析阶段不访问 GitHub |
| `GT_CLIENT_CACHE_DIR` | `<cwd>/data/gt-releases` | 发行版磁盘缓存与离线预置目录（`data/gt-releases/` 纳入 `.gitignore`） |
| `GT_CLIENT_MANIFEST_TTL_MS` | `300000` | `latest` tag 内存缓存 TTL（默认 5 分钟） |
| `GT_GITHUB_TOKEN` | 空 | 可选回源鉴权 Token（仅发往 `api.github.com` / `github.com`，重定向到 CDN 时剥离） |
| `GT_PUBLIC_URL` | 空 | 显式固定对外 Hub 基础 URL（含可选子路径，优先级最高） |

### 2.2 新增 `src/server/modules/download/gtReleaseService.ts`
1. **支持平台与严格白名单**：
   - 支持平台集合：`linux-x64`、`linux-arm64`、`darwin-arm64`、`darwin-x64`、`win32-x64`。
   - `version` 参数仅允许 `latest` 或 `/^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/`。
   - `asset` 参数仅允许 `SHA256SUMS.txt` 或匹配 `/^gt-\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?-(linux-x64|linux-arm64|darwin-arm64|darwin-x64|win32-x64)\.(tar\.gz|zip)$/`；当解析出具体 tag `v<ver>` 后，压缩包文件名中的版本号必须与 `<ver>` 一致。
   - 磁盘路径必须通过 `path.resolve(cacheDir, tag, asset)` 且校验位于 `cacheRoot + path.sep` 内，杜绝路径穿越。
2. **`latest` tag 解析策略与离线兜底**：
   - 若请求/配置版本为具体 tag，直接返回规范化结果（不连外网）。
   - 若为 `latest`：
     1. 命中未过期内存缓存时直接返回。
     2. 请求 `https://github.com/<repo>/releases/latest`（`redirect: 'manual'`）从 `Location` 提取 `/releases/tag/(v...)`（避免消耗匿名 API 配额）；失败时回退 `https://api.github.com/repos/<repo>/releases/latest`。
     3. 若上游均不可达（离线/内网环境），扫描 `GT_CLIENT_CACHE_DIR` 下存在有效资产（至少包含一个支持的 `.tar.gz`/`.zip`）的 `v*` 目录，按语义化版本号降序取最高版本兜底；若曾解析过旧缓存则其次兜底。
3. **单飞回源、校验与原子落盘**：
   - 缓存目录结构：`<cacheDir>/<tag>/<asset>`。命中本地文件直接复用，可支持运维提前拷贝离线包。
   - 未命中时以 `${tag}/${asset}` 为键使用 `inFlightDownloads` Map 合并并发回源请求。
   - 上游下载约束：最多跟随 5 次重定向且域名严格限制为 `github.com` 或 `*.githubusercontent.com`；单次超时 60 秒；单文件大小上限 100 MiB；发生 HTTP 错误或流截断时立即删除临时文件。
   - **SHA-256 强制校验**：下载 `.tar.gz` / `.zip` 时，服务端先确保同 tag 的 `SHA256SUMS.txt` 已获取/落盘，在临时文件 `<cacheDir>/<tag>/.${asset}.${pid}.${rand}.tmp` 写完后校验其 SHA-256 与清单一致（不匹配或缺失对应记录直接删临时文件并返回 `502`，绝不写入正式缓存），校验通过后再 `rename` 到目标文件。

### 2.3 路由与中间件更新
1. **`src/server/modules/download/downloadRoutes.ts`**：
   - `GET /install.sh`、`/api/terminal/install` → `DownloadController.getInstallScript`
   - `GET /install.ps1`、`/api/terminal/install.ps1` → `DownloadController.getInstallPowerShellScript`
   - `GET /gt/latest`、`/api/terminal/gt/latest` → `DownloadController.getLatestManifest`
   - `GET /gt/releases/:version/:asset`、`/api/terminal/gt/releases/:version/:asset` → `DownloadController.getReleaseAsset`
   - `GET /gt`、`/api/terminal/gt` → `DownloadController.getGtBundle`（保持旧 Node CLI 兼容）
2. **`src/server/modules/download/downloadController.ts`**：
   - `resolveHubPublicUrl(req)`：优先使用 `GT_PUBLIC_URL`（保留合法路径并去尾斜杠）；未配置时结合 `sanitizeProto`、`sanitizeHost` 与新增 `sanitizePrefix(req.headers['x-forwarded-prefix'])` 拼接 `${proto}://${host}${prefix}`，补全反代子路径场景。
   - `/install.sh` 与 `/install.ps1` 动态注入 Hub URL、`GT_CLIENT_REPO`、`GT_CLIENT_VERSION`（PowerShell 注入按单引号字面量安全转义，Shell 注入保留现有字符白名单校验），未固定 `GT_PUBLIC_URL` 时返回 `Cache-Control: no-store`。
   - `/gt/latest` 返回 `{ repo, tag, version, platforms, cached }`（`Cache-Control: no-store`）。
   - `/gt/releases/:version/:asset` 对确定版本的二进制资产返回 `Cache-Control: public, max-age=31536000, immutable`，对 `latest` 或 `SHA256SUMS.txt` 返回 `no-cache`。
   - `/gt` 仅查找并发送独立产物 `dist/gt.js`（移除回退读取 `scripts/gt.js` 的逻辑，未构建时返回明确 `503`）。
3. **`src/server/modules/static/staticMiddleware.ts`**：
   - 放行 `/install.ps1`、`/api/terminal/install.ps1` 与 `/gt/` 路径前缀，防止静态中间件及 SPA fallback 拦截。

---

## 3. 第 2 节：跨平台安装脚本设计（`install-gt.sh` & `install-gt.ps1`）

### 3.1 重构 `scripts/install-gt.sh`（Linux / macOS）
1. **严格模式与环境变量契约**：
   - 启用 `set -euo pipefail`，保留头部标识 `# Gemini Terminal (gt) CLI One-Line Installer` 与动态注入占位行：
     - `INJECTED_HUB_URL="${INJECTED_HUB_URL:-}"`
     - `INJECTED_GT_REPO="${INJECTED_GT_REPO:-Tonyogo/gt-client}"`
     - `INJECTED_GT_VERSION="${INJECTED_GT_VERSION:-latest}"`
   - 用户覆盖优先级：`GT_DOWNLOAD_URL` > `GT_VERSION` / `GT_REPO` / `GT_INSTALL_DIR` / `GT_RUNTIME`（`auto` | `rust` | `node`，默认 `auto`）。
2. **平台识别与运行时选择**：
   - `Linux`：`x86_64|amd64` → `linux-x64`；`aarch64|arm64` → `linux-arm64`。
   - `Darwin`：`arm64` → `darwin-arm64`；`x86_64` 时若检测到 Rosetta 2（`sysctl -n sysctl.proc_translated` 为 `1`）自动切换为原生 `darwin-arm64`，否则 `darwin-x64`。
   - 若遇到不支持的 OS/架构（如 `armv7l`），`GT_RUNTIME=auto` 时自动降级走 Node 模式（在 Node 模式分支中保留严格 `node >= 18` 校验与多 OS 安装指引，并从 `${HUB_URL}/gt` 下载）；`GT_RUNTIME=rust` 时直接报错退出。移除原脚本中必然 404 的 `raw.githubusercontent.com/.../dist/gt.js` 兜底地址。
3. **多源下载与强制校验**：
   - 若 `GT_DOWNLOAD_URL` 已显式指定，直接下载目标包（若 URL 以 `.tar.gz`/`.tgz` 结尾按归档解压，否则按可执行文件处理，支持可选 `GT_SHA256` 校验）；否则：
     - 当有效 `HUB_URL`（`INJECTED_HUB_URL` 或 `GT_SERVER_URL`）存在时，先请求 `${HUB_URL}/gt/latest` 解析实际 `tag` 与 `version`，失败再回退 GitHub `releases/latest`。
     - 拉取 `SHA256SUMS.txt` 与 `gt-${VERSION}-${PLATFORM}.tar.gz` 时按 **Hub (`${HUB_URL}/gt/releases/${TAG}/${FILE}`) → GitHub (`https://github.com/${GT_REPO}/releases/download/${TAG}/${FILE}`)** 顺序尝试。
   - 强制校验：若成功取得 `SHA256SUMS.txt`，使用 `sha256sum` / `shasum -a 256` / `openssl dgst -sha256` 验证压缩包摘要，缺失摘要工具或校验不一致则立刻中止（除非用户未获取到清单且直连指定 URL）。
   - 解压后对临时目录中的二进制执行 `"$TMP_DIR/gt" -v` 自检，确认可在当前系统直接执行后再替换正式路径。
4. **同目录原子替换与 PATH 修复**：
   - 清理原脚本重复的 `elif [ -n "$SUDO_USER" ]` 死分支；目录选择顺序：`GT_INSTALL_DIR` → 可写或免密 sudo 的 `/usr/local/bin` → `$HOME/.local/bin`。
   - 使用临时文件 `$TARGET_DIR/.gt.tmp.$$`（先 `install -m 0755` 写入同目录）再同一文件系统内 `mv -f` 原子覆盖 `$TARGET_BIN`，避免跨挂载点复制和覆盖运行中二进制时的 `ETXTBSY`。
   - 当 `$TARGET_DIR` 不在 `$PATH` 中时，写入 shell profile 时改为**前置** `export PATH="$TARGET_DIR:$PATH"`；安装结束检查 `command -v gt` 是否与 `$TARGET_BIN` 一致，若被其他旧路径遮蔽则打印明确提示。
5. **Agent 平滑接管与 Quickstart**：
   - 保持现有接管逻辑：执行 `"$TARGET_BIN" agent status 2>/dev/null | grep -q "Status     : Running"`，命中则自动运行 `"$TARGET_BIN" agent restart`（Node 版与 Rust 版共用 `~/.gt/agent.json` 及 `Status     : Running` 输出格式，触发平滑接管）。
   - 输出正确的快速上手指引：`gt auth login "$EFFECTIVE_HUB_URL" <your-admin-key>`、`gt agent name <node-name>`、`gt agent start`、`gt nodes`、`gt exec <node> uptime`。

### 3.2 新增 `scripts/install-gt.ps1`（Windows PowerShell）
1. **注入变量与环境约束**：
   - 顶部注入占位符：`$InjectedHubUrl`、`$InjectedGtRepo`、`$InjectedGtVersion`，支持 `$env:GT_VERSION`、`$env:GT_REPO`、`$env:GT_INSTALL_DIR`、`$env:GT_DOWNLOAD_URL`、`$env:GT_SERVER_URL` 覆盖。
   - 启用 `[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12`，兼容 Windows PowerShell 5.1 与 PowerShell 7+。
   - 校验架构为 `x64`（`win32-x64`），非 x64 清晰报错提示当前仅提供 `win32-x64` 构建包。
2. **多源下载与 SHA-256 校验**：
   - 按 Hub 优先 → GitHub Release 兜底解析版本并下载 `gt-${Version}-win32-x64.zip` 与 `SHA256SUMS.txt`。
   - 使用 `Get-FileHash -Algorithm SHA256` 校验压缩包，`Expand-Archive` 解压到临时目录并运行 `& $TempExe -v` 自检。
3. **运行中 `gt.exe` 占用处理与 PATH 注册**：
   - Windows 不允许覆盖正在运行的 `.exe`。替换前若已存在 `$TargetExe`，先检查 `& $TargetExe agent status` 是否含 `Status     : Running`；若在运行，记录标记并执行 `& $TargetExe agent stop` 释放文件锁，再用 `Move-Item -Force` 完成替换，随后执行 `& $TargetExe agent start` 恢复后台服务。
   - 默认安装目录为 `Join-Path $env:LOCALAPPDATA 'gt\bin'`，检查并去重追加到用户级 `PATH` 环境变量与当前会话 `$env:PATH`。

---

## 4. 第 3 节：Web UI 引导修复、CI/CD 升级与测试方案

### 4.1 修复 Web UI 添加节点弹窗
1. **`frontend/src/components/terminal/TerminalHostSelector.tsx`**：
   - 在 Step 1 标题栏增加轻量平台切换开关（`Linux / macOS` | `Windows`）：
     - `Linux / macOS`：`curl -fsSL "<origin>/install.sh" | bash`
     - `Windows`：`irm "<origin>/install.ps1" | iex`
   - 修正 Step 2 `agentCommand` 为合法双端命令：
     `gt login "<origin>" "<effectiveKey>" && gt agent name "my-server" && gt agent start`
   - 保持对 `origin` 末尾无多余斜杠与现有剪贴板复制、Toast 反馈逻辑不变。
2. **更新中英文文案（`frontend/src/i18n/locales/zh.ts`、`en.ts`）**：
   - `installRequirements` 改为说明零依赖原生二进制（支持 Linux、macOS 与 Windows）。
   - `addNodeTip` 改为提示通过 `gt agent name` 设置持久化节点名称（移除过时的 `--name` 参数表述）。

### 4.2 升级 `.github/workflows/deploy.yml`
将 `Acquire gt CLI` 与远端执行步骤升级为三级获取策略：
1. **一级（Hub Rust 二进制）**：请求 `${GT_SERVER%/}/gt/latest` 取版本号，下载 `${GT_SERVER%/}/gt/releases/${TAG}/gt-${VER}-linux-x64.tar.gz` 与 `SHA256SUMS.txt`，SHA-256 校验后解压得到 `./gt` 并用 `./gt -v` 校验。
2. **二级（GitHub Release 兜底）**：若 Hub 尚不支持或不可达，从 `Tonyogo/gt-client` GitHub Release 拉取 `linux-x64` 压缩包并校验。
3. **三级（本地 Node CLI 兜底）**：若以上两级均失败，回退原有 `npm install --no-audit --no-fund --prefer-offline && npm run build:gt` 生成 `./gt.cjs`。
4. **部署执行**：根据实际命中的运行时选择 `./gt exec --poll --verbose ...` 或 `node ./gt.cjs exec --poll --verbose ...`，保持远端部署脚本不变。

### 4.3 自动化测试与验证计划
1. **新增 `tests/gtReleaseService.test.ts`**：
   - 版本与资产白名单及路径穿越阻断测试；
   - `latest` 解析（GitHub 302 跳转、API 回退、TTL 缓存）与离线本地扫描兜底测试；
   - 并发单飞锁（同一资产并发请求仅触发 1 次上游下载）、SHA-256 不匹配拒绝落盘测试；
   - 路由集成测试（`/gt/latest`、`/gt/releases/:version/:asset`、`/install.ps1`、`X-Forwarded-Prefix` 子路径注入、`/gt` 缺失 `dist/gt.js` 时返回 `503` 而非泄露 `scripts/gt.js`）。
2. **扩展 `tests/gtInstallEndpoints.test.ts`**：
   - 保留既有动态注入、Header 清洗、`GT_PUBLIC_URL`、IPv6 与 Node 回退路径中的 `node >= 18` 检查验证；
   - 新增 `bash -n scripts/install-gt.sh` 语法校验，以及在隔离临时目录（mock `curl`/`tar`/`gt`）中实测 Rust 下载校验、同目录原子替换、运行中 Agent 自动重启、`GT_RUNTIME=node` 降级与 `/install.ps1` 端点验证。
3. **同步契约测试**：
   - 更新 `tests/terminalHostSelector.test.ts` 校验 `gt agent name "my-server" && gt agent start`、平台切换与无旧 `--name`/`Node.js 18+` 描述；
   - 更新 `tests/deployPipeline.test.ts` 校验 `deploy.yml` 的三级获取策略、SHA-256 校验与本地 Node 构建最终兜底契约。
