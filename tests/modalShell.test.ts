import * as fs from 'fs';
import * as path from 'path';
import {
  getModalShellClasses,
  shouldCloseOnModalKeyDown,
  isTopMostModal,
} from '../frontend/src/components/ui/ModalShell';
import { en } from '../frontend/src/i18n/locales/en';
import { zh } from '../frontend/src/i18n/locales/zh';

describe('ModalShell Portal Primitive & Accessibility', () => {
  const modalShellPath = path.resolve(__dirname, '../frontend/src/components/ui/ModalShell.tsx');

  test('getModalShellClasses returns bottom-sheet responsive modal classes for base layer', () => {
    const classes = getModalShellClasses({ variant: 'modal', zIndex: 'base' });
    expect(classes.backdropClassName).toContain('fixed inset-0');
    expect(classes.backdropClassName).toContain('z-50');
    expect(classes.backdropClassName).toContain('items-end sm:items-center');
    expect(classes.backdropClassName).toContain('backdrop-blur-xl');
    expect(classes.backdropClassName).toContain('bg-zinc-950/35');
    expect(classes.backdropClassName).toContain('dark:bg-black/60');

    expect(classes.panelClassName).toContain('ui-card');
    expect(classes.panelClassName).toContain('ui-modal-shell');
    expect(classes.panelClassName).toContain('max-h-[88dvh]');
    expect(classes.panelClassName).toContain('rounded-t-2xl sm:rounded-xl');
    expect(classes.panelClassName).toContain('flex flex-col');
    expect(classes.panelClassName).toContain('overflow-hidden');
    expect(classes.panelClassName).not.toContain('zoom-in');
    expect(classes.panelClassName).not.toContain('scale-');

    expect(classes.bodyClassName).toContain('flex-1 min-h-0 overflow-y-auto overscroll-contain');
  });

  test('getModalShellClasses supports nested z-[60], custom width, and fixed height', () => {
    const classes = getModalShellClasses({
      variant: 'modal',
      zIndex: 'nested',
      maxWidthClassName: 'max-w-5xl',
      heightClassName: 'h-[88dvh]',
    });
    expect(classes.backdropClassName).toContain('z-[60]');
    expect(classes.backdropClassName).not.toContain('z-50');
    expect(classes.panelClassName).toContain('max-w-5xl');
    expect(classes.panelClassName).toContain('h-[88dvh]');
  });

  test('getModalShellClasses configures right-aligned drawer variant', () => {
    const classes = getModalShellClasses({ variant: 'drawer', zIndex: 'base' });
    expect(classes.backdropClassName).toContain('justify-end');
    expect(classes.panelClassName).toContain('bg-[var(--bg-sidebar)]');
    expect(classes.panelClassName).toContain('h-full');
    expect(classes.panelClassName).toContain('ui-modal-shell');
  });

  test('shouldCloseOnModalKeyDown enforces Escape handling and disableClose guard', () => {
    expect(shouldCloseOnModalKeyDown('Escape', false)).toBe(true);
    expect(shouldCloseOnModalKeyDown('Escape', true)).toBe(false);
    expect(shouldCloseOnModalKeyDown('Enter', false)).toBe(false);
  });

  test('ModalShell.tsx uses document.body Portal, a11y dialog attributes, safe-area footer, and zero anti-patterns', () => {
    const src = fs.readFileSync(modalShellPath, 'utf-8');
    expect(src).toContain('createPortal(');
    expect(src).toContain('document.body');
    expect(src).toContain("typeof document === 'undefined'");
    expect(src).toContain('role="dialog"');
    expect(src).toContain('aria-modal="true"');
    expect(src).toContain('shrink-0');
    expect(src).toContain('env(safe-area-inset-bottom)');
    expect(src).not.toContain('indigo-');
    expect(src).not.toContain('slate-');
    expect(src).not.toContain('zoom-in');
  });

  test('getModalShellClasses supports true fullscreen mode removing max-h-[88dvh], padding, and border radius', () => {
    const classes = getModalShellClasses({
      variant: 'modal',
      zIndex: 'base',
      maxWidthClassName: 'max-w-5xl',
      heightClassName: 'h-[88dvh]',
      fullscreen: true,
    });
    expect(classes.backdropClassName).toContain('p-0');
    expect(classes.backdropClassName).not.toContain('sm:p-4');
    expect(classes.panelClassName).toContain('w-screen');
    expect(classes.panelClassName).toContain('h-[100dvh]');
    expect(classes.panelClassName).toContain('max-h-[100dvh]');
    expect(classes.panelClassName).toContain('max-w-none');
    expect(classes.panelClassName).toContain('rounded-none');
    expect(classes.panelClassName).toContain('border-0');
    expect(classes.panelClassName).not.toContain('max-h-[88dvh]');
    expect(classes.panelClassName).not.toContain('sm:rounded-xl');
  });

  test('isTopMostModal ensures Escape closes only the topmost stacked modal', () => {
    const baseId = Symbol('base');
    const nestedId = Symbol('nested');
    expect(isTopMostModal([baseId, nestedId], nestedId)).toBe(true);
    expect(isTopMostModal([baseId, nestedId], baseId)).toBe(false);
    expect(isTopMostModal([], baseId)).toBe(false);
  });

  test('ConfirmDialog uses nested ModalShell, disableClose guard, semantic tones, and zero Context dependencies', () => {
    const confirmPath = path.resolve(__dirname, '../frontend/src/components/ui/ConfirmDialog.tsx');
    expect(fs.existsSync(confirmPath)).toBe(true);
    const src = fs.readFileSync(confirmPath, 'utf-8');
    expect(src).toContain('ModalShell');
    expect(src).toContain('zIndex="nested"');
    expect(src).toContain('disableClose={isLoading}');
    expect(src).toContain('ui-btn-danger');
    expect(src).toContain('ui-btn-primary');
    expect(src).toContain('Loader2');
    expect(src).toContain('disabled={isLoading}');
    expect(src).not.toContain('createContext');
  });

  test('ToastPortal renders via document.body Portal at z-[70] above all modals', () => {
    const toastPath = path.resolve(__dirname, '../frontend/src/components/ui/ToastPortal.tsx');
    expect(fs.existsSync(toastPath)).toBe(true);
    const src = fs.readFileSync(toastPath, 'utf-8');
    expect(src).toContain('createPortal(');
    expect(src).toContain('document.body');
    expect(src).toContain("typeof document === 'undefined'");
    expect(src).toContain('z-[70]');
    expect(src).toContain('ui-elevated-glass');
    expect(src).toContain('shadow-[var(--shadow-popover)]');
    expect(src).toContain('top-right');
    expect(src).toContain('bottom-right');
    expect(src).not.toContain('createContext');
  });

  test('i18n locales include common, splitterTooltip, tasks.createModal, and cron.modal keys', () => {
    for (const locale of [en, zh]) {
      expect((locale.common as any).confirm).toBeTruthy();
      expect((locale.common as any).cancel).toBeTruthy();
      expect((locale.common as any).moreActions).toBeTruthy();
      expect((locale.common as any).lightTheme).toBeTruthy();
      expect((locale.common as any).darkTheme).toBeTruthy();
      expect((locale.webTerminal as any).splitterTooltip).toBeTruthy();
      expect((locale.tasks.createModal as any).starting).toBeTruthy();
      expect((locale.tasks.createModal as any).invalidTimeout).toBeTruthy();
      expect((locale.tasks.createModal as any).startFailed).toBeTruthy();
      expect((locale.cron.modal as any).advancedOptions).toBeTruthy();
      expect((locale.cron.modal as any).loadingScripts).toBeTruthy();
      expect((locale.cron.modal as any).selectScriptPlaceholder).toBeTruthy();
    }
  });

  test('ModalShell keeps nested Escape priority after parent modal re-renders with new onClose callback', () => {
    jest.isolateModules(() => {
      type EffectCleanup = () => void;
      type EffectRecord = { deps: unknown[] | undefined; run: () => void | EffectCleanup; cleanup?: EffectCleanup };
      const instanceHooks = new Map<string, { refs: any[]; effects: EffectRecord[]; refIdx: number; effIdx: number; id: string }>();
      let activeInstanceKey = '';

      const getInst = () => {
        if (!instanceHooks.has(activeInstanceKey)) {
          instanceHooks.set(activeInstanceKey, { refs: [], effects: [], refIdx: 0, effIdx: 0, id: activeInstanceKey });
        }
        return instanceHooks.get(activeInstanceKey)!;
      };

      jest.doMock('../frontend/node_modules/react', () => {
        const actual = jest.requireActual('../frontend/node_modules/react');
        return {
          ...actual,
          useId: () => getInst().id,
          useRef: (init: any) => {
            const inst = getInst();
            const idx = inst.refIdx++;
            if (!(idx in inst.refs)) inst.refs[idx] = { current: init };
            return inst.refs[idx];
          },
          useEffect: (fn: () => void | EffectCleanup, deps?: unknown[]) => {
            const inst = getInst();
            const idx = inst.effIdx++;
            const prev = inst.effects[idx];
            const changed = !prev || !deps || !prev.deps || deps.some((d, i) => !Object.is(d, prev.deps![i]));
            if (changed) {
              if (prev?.cleanup) prev.cleanup();
              const cleanup = fn();
              inst.effects[idx] = { deps, run: fn, cleanup: typeof cleanup === 'function' ? cleanup : undefined };
            }
          },
        };
      });

      jest.doMock('../frontend/node_modules/react-dom', () => ({
        createPortal: (node: any) => node,
      }));

      const listeners: Array<(e: any) => void> = [];
      (global as any).window = {
        addEventListener: (ev: string, fn: any) => {
          if (ev === 'keydown') listeners.push(fn);
        },
        removeEventListener: (ev: string, fn: any) => {
          if (ev === 'keydown') {
            const i = listeners.indexOf(fn);
            if (i !== -1) listeners.splice(i, 1);
          }
        },
      };
      (global as any).document = { body: {} };

      try {
        const { ModalShell } = require('../frontend/src/components/ui/ModalShell');
        const renderModal = (key: string, props: any) => {
          activeInstanceKey = key;
          const inst = getInst();
          inst.refIdx = 0;
          inst.effIdx = 0;
          ModalShell(props);
        };

        const baseClose1 = jest.fn();
        const baseClose2 = jest.fn();
        const nestedClose = jest.fn();

        // 1. Base z-50 modal opens
        renderModal('base', { isOpen: true, onClose: baseClose1, zIndex: 'base', children: null });
        // 2. Nested ConfirmDialog z-[60] opens on top
        renderModal('nested', { isOpen: true, onClose: nestedClose, zIndex: 'nested', children: null });
        // 3. Parent polls and re-renders base modal with a fresh inline onClose identity
        renderModal('base', { isOpen: true, onClose: baseClose2, zIndex: 'base', children: null });

        // 4. User presses Escape -> only nested modal should close
        const fakeEvent = { key: 'Escape', stopPropagation: jest.fn() };
        for (const fn of [...listeners]) {
          fn(fakeEvent);
        }

        expect(nestedClose).toHaveBeenCalledTimes(1);
        expect(baseClose1).not.toHaveBeenCalled();
        expect(baseClose2).not.toHaveBeenCalled();
      } finally {
        delete (global as any).window;
        delete (global as any).document;
        jest.dontMock('../frontend/node_modules/react');
        jest.dontMock('../frontend/node_modules/react-dom');
      }
    });
  });

  test('ConfirmDialog renders safely without LanguageProvider and displays errorMessage visibly', () => {
    jest.isolateModules(() => {
      jest.doMock('../frontend/node_modules/react-dom', () => ({
        ...jest.requireActual('../frontend/node_modules/react-dom'),
        createPortal: (node: any) => node,
      }));
      (global as any).document = { body: {} };
      try {
        const React = require('../frontend/node_modules/react');
        const { renderToStaticMarkup } = require('../frontend/node_modules/react-dom/server');
        const { ConfirmDialog } = require('../frontend/src/components/ui/ConfirmDialog');

        const html = renderToStaticMarkup(
          React.createElement(ConfirmDialog, {
            isOpen: true,
            onClose: () => {},
            onConfirm: () => {},
            title: 'Delete Script',
            description: 'Are you sure?',
            errorMessage: 'Delete failed: 500',
          })
        );
        expect(html).toContain('Delete Script');
        expect(html).toContain('Cancel');
        expect(html).toContain('Confirm');
        expect(html).toContain('role="alert"');
        expect(html).toContain('Delete failed: 500');
      } finally {
        delete (global as any).document;
        jest.dontMock('../frontend/node_modules/react-dom');
      }
    });

    for (const relPath of [
      '../frontend/src/components/terminal/TerminalHostSelector.tsx',
      '../frontend/src/components/terminal/TerminalScriptDrawer.tsx',
      '../frontend/src/components/terminal/components/TaskLogModal.tsx',
    ]) {
      const content = fs.readFileSync(path.resolve(__dirname, relPath), 'utf-8');
      expect(content).toContain('errorMessage={');
    }
  });
});
