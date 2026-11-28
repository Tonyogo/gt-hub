# Obsidian Azure UI 遗留问题全量修复设计规范

> **日期**：2026-11-29  
> **状态**：待审阅  
> **参考基线**：`/Users/yogo/github/app-hub/docs/subsystem-ui-design-guide.md` & `docs/superpowers/specs/2026-11-28-obsidian-azure-ui-redesign-design.md`  
> **架构选型**：方案 1 — 轻量无状态 Portal 原语收敛（全量修复 P0 + P1 + P2，浅色代码槽与图片画布双主题随动）

---

## 1. 目标与核心约束

### 1.1 目标
彻底清零上一轮全量 UI 主题审计发现的 11 类缺陷，使 `gt-hub` 在深色模式、浅色模式、独立全屏模式、App Hub `iframe` 嵌入模式与移动端（`375px` 宽度及虚拟键盘态）下，在表面层级、WCAG AA 对比度、Portal 堆叠顺序、离线变量字体渲染、响应式输入与中英文 i18n 方面达到完全闭环。

### 1.2 硬约束
1. **100% 离线自托管字体**：复用已打包的 `@fontsource-variable/inter` 与 `@fontsource-variable/jetbrains-mono`，严禁引入 Google Fonts 等外部 CDN。
2. **零功能回退**：不改变终端 WebSocket 协议、滚屏/惯性滚动、移动端 IME 合成、分屏状态持久化、以及 App Hub `theme-change` / `app-hub:theme-request` / `app-hub:theme-applied` / SSO 协议语义。
3. **组件独立可测性**：新增公共 UI 原语（`ConfirmDialog`、`ToastPortal`）均为无全局 Context 依赖的纯受控 Portal 组件，确保既有单元测试独立挂载任意视图时不产生额外 Provider 依赖。
4. **反模式禁令**：全库严禁 `indigo-*`、`slate-*`、Tailwind v3 无效 CSS 变量透明度后缀、`ui-btn-primary` + `text-white` 组合、无效类 `py-0.2`/`scrollbar-none`、浏览器原生 `window.confirm()`、极小字号 `text-[8px]`/`text-[9px]` 与高饱和糖果实心按钮。

---

## 2. 视觉基础层、主题同步边界与离线字体接管

### 2.1 `frontend/index.html` 与静态图标
1. **新增 `<meta name="theme-color" content="#07080a" />`**：位于 `<head>` 中 `<meta name="color-scheme" content="light dark" />` 之后，配合 `ThemeContext.tsx` 同步移动端浏览器顶栏与 PWA 状态栏背景色。
2. **修正首屏 Anti-FOUC 同步引导脚本的嵌入模式优先级**：
   - 检测 `inIframe`：`var inIframe = false; try { inIframe = window.self !== window.top; } catch (e) { inIframe = true; }`。
   - **嵌入模式（`inIframe === true`）**：按以下顺序解析首屏主题：
     1. URL query 或 hash query（`theme` / `colorScheme` / `colorMode`）；
     2. 同源父文档 `window.parent.document.documentElement` / `body` 的显式主题类与属性（`.dark` / `.light` / `data-theme` / `data-color-mode` / `data-color-scheme`，跨域异常静默跳过）；
     3. `localStorage.getItem('app_hub_theme_mode')`（显式跳过独立窗口可能遗留的 `gt_hub_theme_mode`，避免与 React 挂载后的 `resolveAutoTheme()` 产生首屏闪烁）；
     4. `window.matchMedia('(prefers-color-scheme: dark)').matches`。
   - **独立模式（`inIframe === false`）**：保持原顺序：URL query/hash → `localStorage.getItem('gt_hub_theme_mode') || localStorage.getItem('app_hub_theme_mode')` → `prefers-color-scheme: dark`。
   - 同步更新 `documentElement.classList.toggle('dark', isDark)`、`data-theme`、`style.colorScheme`、`style.backgroundColor`（`#07080a` / `#f5f6f8`）以及 `meta[name="theme-color"]` 的 `content`。
3. **新增 `frontend/public/favicon.svg`**：
   - 尺寸 `32×32`，采用 Obsidian Azure 风格：圆角方形曜石底 `#0b0d11` + `1px` Azure 柔边 `#3b82f6`（透明度 0.35）+ 等宽居中 `gt` 字标（`#60a5fa`），消除独立访问时 `/favicon.svg` 的 404 请求。

### 2.2 `frontend/src/theme/ThemeContext.tsx`
1. **消除 Render 阶段 DOM 副作用**：
   - 移除渲染函数体内直接调用的 `applyThemeToRootDocument(resolvedTheme)`，改为在 `useLayoutEffect` 中同步执行（在 DOM 提交后、浏览器绘制及所有子组件 `useEffect` 之前执行，既保证 Xterm/Monaco 首次读取准确主题，又满足 React 18 StrictMode 渲染纯度要求）。
2. **收紧 `postMessage` 来源与独立模式过滤边界**：
   - 保留导出纯函数 `parseThemeFromMessage()` 现有行为（确保所有既有单元测试不变）。
   - 新增可导出的纯函数 `isAcceptedThemeMessageEvent(event, win)` 供 `ThemeProvider` 的 `handleMessage` 与单元测试使用：
     - **嵌入模式（`isEmbeddedIframe(win) === true`）**：必须满足 `Boolean(win.parent && event.source === win.parent)`，拒绝来自非父窗口或空 `source` 的消息。
     - **独立模式（`isEmbeddedIframe(win) === false`）**：仅当 `event.origin === win.location?.origin` 且消息为明确主题协议时放行——包括字符串前缀 `theme:` 或对象 `type` 属于 `['theme-change', 'set-theme', 'zashboard-theme', 'app-hub:auth-init']`（支持 JSON 字符串解析）。彻底阻止浏览器插件或第三方脚本发送 `{ mode: 'light' }`、`{ value: 'dark' }` 等无关消息意外切换主题。

### 2.3 `frontend/src/index.css`（Token 与组件原语校准）
1. **中文字体栈补全**：
   ```css
   --font-sans: 'Inter Variable', 'Inter', -apple-system, BlinkMacSystemFont, 'Segoe UI', 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', sans-serif;
   ```
2. **浅色代码槽下沉**：
   - 浅色 `:root` 将 `--code-bg` 由 `#ffffff` 调整为 `#f8f9fb`（与 `--bg-surface-sub` 对齐），使行内代码、命令框、脚本框与代理响应区在纯白 `.ui-card`（`#ffffff`）内部呈现清晰下沉层次；
   - 深色 `--code-bg` 保持 `#0b0d11`；双主题主终端 `--bg-terminal` 保持 Light `#ffffff` / Dark `#07080a` 不变。
3. **补齐与校准组件原语**：
   - **`.ui-modal-shell`**：补充 `box-shadow: var(--shadow-popover);`，同时保留 `animation: uiModalFadeIn 0.18s ease-out;`（纯透明度入场，无 `transform`）。
   - **`.ui-ambient-stage::before`（深色模式）**：升级为双侧青蓝极光径向渐变：
     ```css
     background:
       radial-gradient(ellipse 55% 240px at 32% 0%, rgba(56, 189, 248, 0.13), transparent 72%),
       radial-gradient(ellipse 55% 240px at 68% 0%, rgba(59, 130, 246, 0.09), transparent 75%);
     ```
   - **`.ui-btn-primary` 与 `.ui-btn-secondary`**：
     - 统一字号为 `0.8125rem`（`13px`），行高 `1.125rem`；
     - `.ui-btn-secondary` 背景色改为 `var(--bg-surface)`，hover 改为 `var(--bg-surface-hover)`，保持浅色模式白底浮层质感。
   - **新增 `.ui-btn-danger`**：
     - 高对比危险操作主 CTA：`background-color: #dc2626; color: #ffffff; border-radius: 8px; font-weight: 500; font-size: 0.8125rem; line-height: 1.125rem;`；hover `#b91c1c`；`:active:not(:disabled)` `transform: scale(0.98)`；`:disabled` `opacity: 0.5; pointer-events: none;`。
   - **新增 `.ui-canvas-dot-grid`**：
     - 图片预览画布双主题点阵背景：`background-color: var(--bg-canvas); background-image: radial-gradient(circle at 1px 1px, rgba(17, 19, 24, 0.12) 1px, transparent 0); background-size: 24px 24px;`；
     - 深色覆写点阵为 `rgba(255, 255, 255, 0.14)`。
   - **正式定义 `.no-scrollbar`（`@layer utilities`）**：
     ```css
     .no-scrollbar {
       scrollbar-width: none;
       -ms-overflow-style: none;
     }
     .no-scrollbar::-webkit-scrollbar {
       display: none;
     }
     ```
     全库所有原失效的 `scrollbar-none` 与 `no-scrollbar` 统一收敛为 `.no-scrollbar`。

### 2.4 离线等宽字体 `JetBrains Mono Variable` 全链路接管
1. **`frontend/src/components/WebTerminalView.tsx`**：
   - Xterm 初始化配置 `fontFamily` 改为：
     `'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace`；
   - 在 Xterm 初始化 `useEffect` 中监听 `document.fonts?.ready`（带 `isDisposed` 防护），字体就绪后执行一次 `safeFit(false)`，避免首次加载变量字体完成前后的字符网格偏移。
2. **`frontend/src/components/terminal/TerminalFileManagerView.tsx`**：
   - Monaco `<Editor options={...} />` 补充：
     - `fontFamily: "'JetBrains Mono Variable', 'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace"`
     - `fontLigatures: false`

---

## 3. 统一层级与 Portal 原语架构

### 3.1 全站 Z-Index 分层契约

| Z-Index | 用途 | 对应组件 |
| --- | --- | --- |
| `z-10` | 粘性表头、空状态内容前景 | `TerminalTaskView` / `TerminalFileManagerView` `thead` |
| `z-20` | 分屏拖拽条、移动端辅助栏、终端空态与滚底按钮 | `UnifiedTerminalView` / `TerminalAccessoryBar` / `WebTerminalView` |
| `z-30` | 顶栏、划选工具条、断线重连提示条 | `UnifiedTerminalView` header / `TerminalSelectionToolbar` |
| `z-40` | 移动端划选放大镜气泡 | `TerminalMagnifierBubble` |
| `z-50` | 独立全屏主壳、一层 Portal 模态框与抽屉 | `UnifiedTerminalView(isStandalone)` / `ModalShell(zIndex="base")` |
| `z-[55]` | 顶栏 Portal 下拉列表 | `TerminalHostSelector` 节点下拉菜单（从 `z-[9999]` 收敛） |
| `z-[60]` | 二级嵌套 Portal 模态框 | `ModalShell(zIndex="nested")` / `ConfirmDialog` |
| `z-[70]` | 全局 Portal Toast 浮层（始终高于任意模态框与确认弹窗） | `ToastPortal` |

### 3.2 `frontend/src/components/ui/ModalShell.tsx` 增强
1. **新增 `fullscreen?: boolean` 属性**：
   - `getModalShellClasses` 接收 `fullscreen?: boolean`：
     - 当 `variant === 'modal'` 且 `fullscreen === true` 时：
       - `backdropClassName` 使用 `fixed inset-0 ${zClass} flex items-center justify-center p-0 bg-zinc-950/35 dark:bg-black/60 backdrop-blur-xl ui-modal-shell`；
       - `panelClassName` 使用 `ui-card ui-modal-shell overflow-hidden flex flex-col w-screen h-[100dvh] max-h-[100dvh] max-w-none rounded-none border-0`。
     - 渲染条件中当 `fullscreen === true` 时不渲染移动端顶部拖拽横条。
   - `TerminalImagePreviewModal.tsx` 与 `TerminalPdfPreviewModal.tsx` 改为传入 `fullscreen={isMaximized}`（非最大化时仍传 `maxWidthClassName="max-w-5xl"` 与 `heightClassName="h-[88dvh]"`），修复点击最大化被 `max-h-[88dvh]` 截断的问题；同时 `TerminalImagePreviewModal.tsx` 内图片在最大化时放宽初始适配尺寸至 `max-w-[94vw] max-h-[86vh]`。
2. **模块级弹窗栈（`openModalStack`）**：
   - 维护模块级数组 `openModalStack: symbol[]`，并提供导出纯函数 `isTopMostModal(stack: readonly symbol[], id: symbol): boolean`。
   - `ModalShell` 在 `isOpen === true` 时将实例 `Symbol` 压入栈顶，关闭或卸载时移除。
   - `keydown` 事件中仅当 `isTopMostModal(openModalStack, modalId)` 且 `shouldCloseOnModalKeyDown(e.key, disableClose)` 为 `true` 时执行 `onClose()`，确保二级弹窗按 `Escape` 不会误关底层弹窗。

### 3.3 新增 `frontend/src/components/ui/ConfirmDialog.tsx`
- 基于 `<ModalShell zIndex="nested" maxWidthClassName="max-w-sm">` 实现的受控确认弹窗组件，无全局 Context 依赖。
- **Props 接口**：
  ```ts
  export interface ConfirmDialogProps {
    isOpen: boolean;
    onClose: () => void;
    onConfirm: () => void | Promise<void>;
    title: React.ReactNode;
    description: React.ReactNode;
    confirmText?: string;
    cancelText?: string;
    tone?: 'danger' | 'warning' | 'primary';
    isLoading?: boolean;
  }
  ```
- **视觉与交互约定**：
  - 图标：`danger` / `warning` 显示 `AlertTriangle`（对应 `--status-danger-text` / `--status-warning-text`）；`primary` 显示 `Info`（`--accent-text`）。
  - 确认按钮：`danger` 使用 `.ui-btn-danger`，`primary` 使用 `.ui-btn-primary`，`warning` 使用语义琥珀按钮（`bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border border-[var(--status-warning-border)] rounded-lg`）。
  - `isLoading` 为 `true` 时，锁定 `disableClose={true}`、禁用按钮并在确认按钮左侧显示 `Loader2`（`text-current`）。
- **全量替换 7 处 `window.confirm()` + 复用文件删除确认**：
  1. `UnifiedTerminalView.tsx:553`：重置会话 → `isResetConfirmOpen` 状态驱动 `<ConfirmDialog>`。
  2. `WebTerminalView.tsx:2803`：非 `hideHeader` 模式重置会话 → `isResetConfirmOpen` 状态驱动 `<ConfirmDialog>`。
  3. `TerminalHostSelector.tsx:182`：清理离线节点 → 点击先关闭下拉列表，再由 `isClearOfflineConfirmOpen` 驱动 `<ConfirmDialog isLoading={isClearingOffline}>`。
  4. `TerminalScriptDrawer.tsx:184`：删除脚本 → `isDeleteConfirmOpen` 驱动 `<ConfirmDialog>`（`z-[60]` 浮于抽屉 `z-50` 之上）。
  5. `TerminalTaskView.tsx:661, 816`：桌面/移动端终止任务 → 合并由 `killConfirmTaskId` 驱动单个 `<ConfirmDialog>`。
  6. `TaskLogModal.tsx:326`：任务日志弹窗内终止任务 → `isKillConfirmOpen` 驱动 `<ConfirmDialog isLoading={isKilling}>`（`z-[60]` 浮于 `TaskLogModal` 之上）。
  7. `TerminalFileManagerView.tsx:1192-1226`：将现有文件删除确认 `<ModalShell>` 切换为直接复用 `<ConfirmDialog>`。

### 3.4 新增 `frontend/src/components/ui/ToastPortal.tsx`
- 通过 `createPortal(..., document.body)` 渲染在 `z-[70]` 的纯展示组件（SSR / 无 `document` 时返回 `null`）。
- **Props 接口**：
  ```ts
  export interface ToastPortalItem {
    id: string;
    message: string;
    type: 'error' | 'success' | 'info';
  }

  export interface ToastPortalProps {
    toasts: ToastPortalItem[];
    onDismiss: (id: string) => void;
    position?: 'top-right' | 'bottom-right';
  }
  ```
- **样式约定**：
  - 容器：`fixed z-[70] flex flex-col gap-2 max-w-[calc(100vw-2rem)] sm:max-w-md pointer-events-none`（`top-right` 为 `top-4 right-4`，`bottom-right` 为 `bottom-4 right-4 sm:bottom-6 sm:right-6`）。
  - 单条 Toast：`ui-elevated-glass pointer-events-auto flex items-center justify-between gap-2.5 px-3.5 py-2.5 rounded-xl border shadow-[var(--shadow-popover)] text-xs` + 按 `type` 映射 `--status-danger-border/text`、`--status-success-border/text` 或 `--border-default/--text-primary`，提供 `aria-label` 关闭按钮。
- **接入 4 个视图**：`TerminalFileManagerView`（`bottom-right`）、`TerminalCronView`（`top-right`）、`TerminalTaskView`（`bottom-right`）、`TerminalProxyView`（`top-right`，将单条 `toastMessage` 转为 0/1 元素数组传入）。

---

## 4. 业务视图双主题细节、响应式与 i18n 收敛

### 4.1 表面与对比度精准修复
1. **`WebTerminalView.tsx:3081`**：终端画布外层容器背景改为 `bg-[var(--bg-terminal)]`，消除浅色模式下 `#f5f6f8` 外框灰边。
2. **`TerminalImagePreviewModal.tsx:388-400, 424`**：
   - 画布容器移除 `bg-zinc-950/90` 与内联白色点阵 `style`，改为使用 `.ui-canvas-dot-grid`；
   - 底部手势提示胶囊改用 `rounded-lg text-[11px]`。
3. **`TerminalHostSelector.tsx:689-694, 716-720`**：
   - Step 1 / Step 2 复制按钮：未复制态保持 `ui-btn-primary`，复制成功态整体切换为语义成功样式 `rounded-lg bg-[var(--status-success-bg)] text-[var(--status-success-text)] border border-[var(--status-success-border)]` + `<Check className="w-3.5 h-3.5" />`，彻底消除深浅双模式对比度失效；
   - 下拉列表容器 `z-[9999]` 收敛为 `z-[55]`。

### 4.2 残留硬编码色值语义化
1. **`TerminalAccessoryBar.tsx`**：
   - `ALT` 激活态 → `bg-purple-50 text-purple-700 border-purple-200 dark:bg-purple-500/15 dark:text-purple-300 dark:border-purple-400/35`；
   - `SHIFT` 激活态 → `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)]`；
   - `^C` → `bg-[var(--status-danger-bg)] text-[var(--status-danger-text)] border-[var(--status-danger-border)] hover:opacity-90`；
   - `^D` / `^Z` → `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)] hover:opacity-90`；
   - `OK` / `^B` / `完成` → `bg-[var(--status-success-bg)] text-[var(--status-success-text)] border-[var(--status-success-border)] hover:opacity-90`。
2. **`TerminalFileManagerView.tsx:724-748`**：文件类型图标全面语义化：
   - 文件夹：`text-amber-600 dark:text-amber-400 fill-amber-500/15`（新建文件夹与上级目录图标同步对齐）；
   - PDF：`text-[var(--status-danger-text)]`；
   - 图片：`text-[var(--status-success-text)]`；
   - Markdown / 文本日志：`text-[var(--status-info-text)]`；
   - 代码：`text-[var(--accent-text)]`；
   - 压缩包：`text-[var(--status-warning-text)]`。
3. **`UnifiedTerminalView.tsx` & `WebTerminalView.tsx`**：
   - 划选模式激活态（`UnifiedTerminalView.tsx:731`, `WebTerminalView.tsx:2989`）统一使用 `bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)]`；
   - 重置会话按钮 hover（`UnifiedTerminalView.tsx:818`）统一使用 `hover:bg-[var(--status-danger-bg)] hover:text-[var(--status-danger-text)] hover:border-[var(--status-danger-border)]`；
   - 移动端“更多”菜单主题图标（`UnifiedTerminalView.tsx:1025`）统一使用 `text-[var(--text-secondary)]`，与桌面端顶栏一致。
4. **按钮规范收口**：
   - `TerminalScriptDrawer.tsx:230`：保存按钮由硬编码 `bg-emerald-600 text-white` 改为低饱和语义成功态 `bg-[var(--status-success-bg)] text-[var(--status-success-text)] border border-[var(--status-success-border)] hover:opacity-90 rounded-lg text-xs font-medium`；
   - `TerminalCronView.tsx:659, 877`（行内确认删除）与 `TerminalProxyView.tsx:867`（停止测速）统一改为 `.ui-btn-danger`。
5. **`TerminalLogsView.tsx`**：
   - 移除旧版拟物 macOS 红黄绿三圆点（硬编码 `#EF4444`/`#F59E0B`/`#10B981`），改用 `TerminalIcon` 标识；
   - 将 `text-[8px]` 的字符下拉箭头 `▼` 替换为 Lucide `ChevronDown`（`w-3 h-3`）；保留既有移动端响应式 Tab 类名以确保布局单测通过。

### 4.3 失效类清理、字号/圆角、移动端搜索框与 i18n
1. **清零失效类**：
   - 7 处 `py-0.2` → `py-0.5`（`UnifiedTerminalView.tsx` ×2、`TerminalLogsView.tsx`、`TerminalCronView.tsx`、`TerminalTaskView.tsx`、`TerminalScriptDrawer.tsx`、`TerminalProxyView.tsx`）；
   - 3 处 `scrollbar-none` → `no-scrollbar`（`TerminalAccessoryBar.tsx`、`TerminalTaskView.tsx`、`CronJobModal.tsx`）。
2. **字号与圆角纪律**：
   - 清零全部 `text-[8px]` 与 `text-[9px]`（分屏活动徽章、日志级别徽章均升至 `text-[11px]`）；
   - 将主数据区与状态徽章中的 `text-[10px]` 统一提升至 `text-[11px]`（同步覆盖 `WebTerminalView.tsx`、`UnifiedTerminalView.tsx`、`TerminalTaskView.tsx`、`TerminalCronView.tsx`、`TerminalProxyView.tsx`、`TerminalHostSelector.tsx`、`TerminalFileManagerView.tsx`、`TerminalScriptDrawer.tsx`、`TerminalImagePreviewModal.tsx`、`TerminalPdfPreviewModal.tsx`、`CronJobModal.tsx`、`TerminalSelectionToolbar.tsx`、`TerminalLogsView.tsx`）；
   - 非圆点/非滑块 `rounded-full` 收敛：`WebTerminalView.tsx:2938`（状态徽章 → `rounded-md`）、`CronLogModal.tsx:268`（跳过图标底座 → `rounded-xl`）、`TerminalImagePreviewModal.tsx:424`（手势提示条 → `rounded-lg`）。
3. **移动端搜索框与 `16px` 防缩放适配**：
   - `TerminalTaskView.tsx:331-343`、`TerminalCronView.tsx:359-372`、`TerminalFileManagerView.tsx:877-887`：在 `< sm` 窄屏下将右侧操作栏设为可弹性换行（`w-full sm:w-auto`）且搜索输入容器设为 `flex-1 min-w-[140px] sm:flex-none`，输入框设为 `w-full sm:w-48`（任务页 `sm:w-56`），保证移动端 `16px` 字体下搜索内容完整可读且不挤压刷新/新建按钮。
4. **补齐漏译中文 i18n（`frontend/src/i18n/locales/en.ts` 与 `zh.ts`）**：
   - `common` 新增：`confirm` / `cancel` / `moreActions` / `lightTheme` / `darkTheme`；
   - `webTerminal` 新增：`splitterTooltip`（双击恢复 50% 居中，拖拽调整比例 / Double-click to reset 50%, drag to resize）；
   - `tasks.createModal` 新增：`starting`、`invalidTimeout`、`startFailed`；
   - `cron.modal` 新增：`advancedOptions`、`loadingScripts`、`selectScriptPlaceholder`；
   - 将 `UnifiedTerminalView.tsx`、`CreateTaskModal.tsx`、`CronJobModal.tsx`、`ConfirmDialog.tsx` 中硬编码的中文文案全部替换为 `t(...)` 调用。

---

## 5. 自动化测试与验证策略

1. **扩充 `tests/enterpriseThemeSystem.test.ts`**：
   - 校验 `index.css` 包含中文字体回退栈（`PingFang SC`、`Microsoft YaHei`）、`--code-bg: #f8f9fb;`、`.ui-modal-shell` 的 `box-shadow: var(--shadow-popover)`、双层深色 `.ui-ambient-stage`、`.ui-btn-danger`、`.no-scrollbar`、`.ui-canvas-dot-grid`；
   - 校验 `frontend/index.html` 包含 `<meta name="theme-color"` 且 iframe Anti-FOUC 逻辑区分 `inIframe`；校验 `frontend/public/favicon.svg` 存在；
   - 校验 `WebTerminalView.tsx` 使用 `bg-[var(--bg-terminal)]` 与 `JetBrains Mono Variable`，`TerminalFileManagerView.tsx` Monaco 配置含 `JetBrains Mono Variable`；
   - 全仓库 `frontend/src` 反模式扫描新增断言：零 `py-0.2`、零 `scrollbar-none`、零 `window.confirm(`、零 `text-[8px]`/`text-[9px]`、零裸糖果实心类（`bg-purple-600`、`bg-amber-600`、`bg-emerald-600`、`bg-rose-600`、`bg-zinc-950/90`）。
2. **扩充 `tests/modalShell.test.ts`**：
   - 测试 `getModalShellClasses({ fullscreen: true })` 输出 `h-[100dvh] max-h-[100dvh] max-w-none rounded-none` 与 `p-0`；
   - 测试模块级弹窗栈纯函数 `isTopMostModal`；
   - 测试 `ConfirmDialog.tsx` 使用 `ModalShell` + `zIndex="nested"` + `.ui-btn-danger`；
   - 测试 `ToastPortal.tsx` 使用 `createPortal` + `document.body` + `z-[70]` + `ui-elevated-glass`。
3. **扩充 `tests/autoHostThemeSync.test.ts`**：
   - 测试 `isAcceptedThemeMessageEvent` 在 iframe 模式下严格要求 `event.source === window.parent`，在独立模式下拦截第三方插件无关消息（如 `{ mode: 'light' }`、`{ value: 'dark' }`）但放行同源标准协议消息；
   - 验证 `ThemeContext.tsx` 使用 `useLayoutEffect` 同步主题而非 Render 期直接修改 DOM。
4. **同步回归验证**：
   - 更新 `tests/terminalMobileLayout.test.ts:19` 的字号断言（`text-[10px]` → `text-[11px]`）；
   - 执行 `npm run typecheck`、`npm run build:frontend`（检查 `dist/frontend/favicon.svg` 与 CSS 产物含 `.no-scrollbar`/`.ui-btn-danger`/`.ui-canvas-dot-grid` 且零 `py-0.2`），并跑通全部前端与主题相关 Jest 测试套件。
