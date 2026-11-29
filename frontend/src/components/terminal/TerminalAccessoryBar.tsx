import React, { useState } from 'react';
import {
  ArrowUp,
  ArrowDown,
  ArrowLeft,
  ArrowRight,
  Keyboard,
  Check,
  MoreHorizontal,
  SlidersHorizontal
} from 'lucide-react';
import { useTranslation } from '../../i18n/LanguageContext';
import { encodeNavigationKey } from '../../utils/terminalKeyEncoder';

interface TerminalAccessoryBarProps {
  onSendInput: (data: string) => void;
  isCtrlActive: boolean;
  onToggleCtrl: () => void;
  isAltActive: boolean;
  onToggleAlt: () => void;
  isShiftActive?: boolean;
  onToggleShift?: () => void;
  onToggleKeyboard: () => void;
  onHideKeyboard?: () => void;
  isKeyboardOpen?: boolean;
  hasSelection?: boolean;
  isSelectMode?: boolean;
  onCopy?: () => void;
  onPaste?: () => void;
  onToggleSelectMode?: () => void;
  isConciseMode?: boolean;
  onToggleConciseMode?: () => void;
}

export const TerminalAccessoryBar: React.FC<TerminalAccessoryBarProps> = ({
  onSendInput,
  isCtrlActive,
  onToggleCtrl,
  isAltActive,
  onToggleAlt,
  isShiftActive = false,
  onToggleShift,
  onToggleKeyboard,
  onHideKeyboard,
  isKeyboardOpen,
  hasSelection = false,
  isSelectMode = false,
  onCopy,
  onPaste,
  onToggleSelectMode,
  isConciseMode: propIsConciseMode,
  onToggleConciseMode: propOnToggleConciseMode,
}) => {
  const { t } = useTranslation();

  const [internalConciseMode, setInternalConciseMode] = useState<boolean>(() => {
    if (typeof localStorage !== 'undefined') {
      const saved = localStorage.getItem('terminal_accessory_concise_mode');
      if (saved !== null) {
        return saved === 'true';
      }
    }
    return true;
  });

  const isConciseMode = propIsConciseMode !== undefined ? propIsConciseMode : internalConciseMode;

  const handleToggleConciseMode = () => {
    const next = !isConciseMode;
    if (propOnToggleConciseMode) {
      propOnToggleConciseMode();
    } else {
      setInternalConciseMode(next);
      if (typeof localStorage !== 'undefined') {
        try {
          localStorage.setItem('terminal_accessory_concise_mode', String(next));
        } catch {
          // ignore storage errors
        }
      }
    }
  };

  return (
    <div className="bg-[var(--bg-surface)] border-t border-[var(--border-subtle)] px-2 py-1.5 flex items-center justify-between gap-1 select-none overflow-x-auto no-scrollbar z-20">
      {/* Scrollable Accessory Key Row */}
      <div className="flex items-center space-x-1 sm:space-x-1.5 shrink-0">
        {/* Modifier: ESC */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput('\x1b')}
          className="px-2.5 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
        >
          {t('webTerminal.accessoryKeys.esc')}
        </button>

        {/* Modifier: TAB */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput(isShiftActive ? '\x1b[Z' : '\t')}
          className="px-2.5 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
        >
          {t('webTerminal.accessoryKeys.tab')}
        </button>

        {/* Sticky Modifier: CTRL */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={onToggleCtrl}
          className={`px-2.5 py-1 rounded-lg font-mono text-xs font-semibold border transition-all shadow-xs active:scale-95 ${
            isCtrlActive
              ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)] dark:shadow-[0_0_10px_rgba(59,130,246,0.35)]'
              : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-primary)] border-[var(--border-subtle)]'
          }`}
        >
          {t('webTerminal.accessoryKeys.ctrl')}
        </button>

        {/* Sticky Modifier: ALT */}
        {!isConciseMode && (
          <>
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={onToggleAlt}
              className={`px-2.5 py-1 rounded-lg font-mono text-xs font-semibold border transition-all shadow-sm active:scale-95 ${
                isAltActive
                  ? 'bg-purple-50 text-purple-700 border-purple-200 dark:bg-purple-500/15 dark:text-purple-300 dark:border-purple-400/35'
                  : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-primary)] border-[var(--border-subtle)]'
              }`}
            >
              {t('webTerminal.accessoryKeys.alt')}
            </button>

            {/* Sticky Modifier: SHIFT */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={onToggleShift}
              className={`px-2.5 py-1 rounded-lg font-mono text-xs font-semibold border transition-all shadow-sm active:scale-95 ${
                isShiftActive
                  ? 'bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border-[var(--status-warning-border)]'
                  : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-primary)] border-[var(--border-subtle)]'
              }`}
            >
              {t('webTerminal.accessoryKeys.shift')}
            </button>
          </>
        )}

        <div className="h-4 w-[1px] bg-[var(--border-subtle)] mx-0.5" />

        {/* Action: Ctrl+C */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput('\x03')}
          className="px-2 py-1 rounded-lg bg-[var(--status-danger-bg)] hover:opacity-90 active:scale-95 text-[var(--status-danger-text)] font-mono text-xs font-semibold border border-[var(--status-danger-border)] transition-all"
          title="SIGINT (Ctrl+C)"
        >
          ^C
        </button>

        {/* Quick OK Key (Grouped with ^C signal/action keys) */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput('OK\r')}
          className="px-2 py-1 rounded-lg bg-[var(--status-success-bg)] hover:opacity-90 active:scale-95 text-[var(--status-success-text)] font-mono text-xs font-semibold border border-[var(--status-success-border)] transition-all shadow-sm"
          title="Quick Input (OK + Enter)"
        >
          {t('webTerminal.accessoryKeys.ok', 'OK')}
        </button>

        {/* Full Mode Combination Keys: Ctrl+D, Ctrl+L, Ctrl+B */}
        {!isConciseMode && (
          <>
            {/* Action: Ctrl+D */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput('\x04')}
              className="px-2 py-1 rounded-lg bg-[var(--status-warning-bg)] hover:opacity-90 active:scale-95 text-[var(--status-warning-text)] font-mono text-xs font-semibold border border-[var(--status-warning-border)] transition-all"
              title="EOF (Ctrl+D)"
            >
              ^D
            </button>

            {/* Action: Ctrl+Z */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput('\x1a')}
              className="px-2 py-1 rounded-lg bg-[var(--status-warning-bg)] hover:opacity-90 active:scale-95 text-[var(--status-warning-text)] font-mono text-xs font-semibold border border-[var(--status-warning-border)] transition-all"
              title="Suspend (Ctrl+Z)"
            >
              {t('webTerminal.accessoryKeys.ctrlZ', '^Z')}
            </button>

            {/* Action: Ctrl+L */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput('\x0c')}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all"
              title="Clear Screen (Ctrl+L)"
            >
              ^L
            </button>

            {/* Action: Ctrl+B (tmux Prefix) */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput('\x02')}
              className="px-2 py-1 rounded-lg bg-[var(--status-success-bg)] hover:opacity-90 active:scale-95 text-[var(--status-success-text)] font-mono text-xs font-semibold border border-[var(--status-success-border)] transition-all"
              title="tmux Prefix (Ctrl+B)"
            >
              ^B
            </button>
          </>
        )}

        <div className="h-4 w-[1px] bg-[var(--border-subtle)] mx-0.5" />

        {/* Execution & Direction Group: Enter (↵) and Arrow Keys */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput('\r')}
          className="px-2.5 py-1 rounded-lg bg-[var(--accent-soft-bg)] hover:opacity-90 active:scale-95 text-[var(--accent-text)] font-mono text-xs font-semibold border border-[var(--accent-soft-border)] transition-all shadow-xs"
          title="Enter (Return)"
        >
          ↵
        </button>

        {/* Arrow Keys: Up, Down, Left, Right */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput(encodeNavigationKey('ArrowUp', isCtrlActive, isAltActive, !!isShiftActive))}
          className="w-7 h-7 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] flex items-center justify-center border border-[var(--border-subtle)] transition-all"
          title="Up Arrow"
        >
          <ArrowUp className="w-3.5 h-3.5" />
        </button>
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput(encodeNavigationKey('ArrowDown', isCtrlActive, isAltActive, !!isShiftActive))}
          className="w-7 h-7 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] flex items-center justify-center border border-[var(--border-subtle)] transition-all"
          title="Down Arrow"
        >
          <ArrowDown className="w-3.5 h-3.5" />
        </button>
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput(encodeNavigationKey('ArrowLeft', isCtrlActive, isAltActive, !!isShiftActive))}
          className="w-7 h-7 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] flex items-center justify-center border border-[var(--border-subtle)] transition-all"
          title="Left Arrow"
        >
          <ArrowLeft className="w-3.5 h-3.5" />
        </button>
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => onSendInput(encodeNavigationKey('ArrowRight', isCtrlActive, isAltActive, !!isShiftActive))}
          className="w-7 h-7 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] flex items-center justify-center border border-[var(--border-subtle)] transition-all"
          title="Right Arrow"
        >
          <ArrowRight className="w-3.5 h-3.5" />
        </button>

        {/* Full Mode: Extended Navigation & Edit Keys (Home, End, Del, PgUp, PgDn) */}
        {!isConciseMode && (
          <>
            <div className="h-4 w-[1px] bg-[var(--border-subtle)] mx-0.5" />

            {/* Navigation: Home */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput(encodeNavigationKey('Home', isCtrlActive, isAltActive, !!isShiftActive))}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
              title="Home"
            >
              {t('webTerminal.accessoryKeys.home', 'Home')}
            </button>

            {/* Navigation: End */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput(encodeNavigationKey('End', isCtrlActive, isAltActive, !!isShiftActive))}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
              title="End"
            >
              {t('webTerminal.accessoryKeys.end', 'End')}
            </button>

            {/* Navigation / Edit: Del (Forward Delete) */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput(encodeNavigationKey('Delete', isCtrlActive, isAltActive, !!isShiftActive))}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
              title="Delete (Forward Delete)"
            >
              {t('webTerminal.accessoryKeys.del', 'Del')}
            </button>

            {/* Navigation: Page Up */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput(encodeNavigationKey('PageUp', isCtrlActive, isAltActive, !!isShiftActive))}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
              title="Page Up"
            >
              {t('webTerminal.accessoryKeys.pgUp')}
            </button>

            {/* Navigation: Page Down */}
            <button
              type="button"
              onTouchStart={(e) => e.preventDefault()}
              onMouseDown={(e) => e.preventDefault()}
              onClick={() => onSendInput(encodeNavigationKey('PageDown', isCtrlActive, isAltActive, !!isShiftActive))}
              className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-primary)] font-mono text-xs font-semibold border border-[var(--border-subtle)] transition-all shadow-sm"
              title="Page Down"
            >
              {t('webTerminal.accessoryKeys.pgDn')}
            </button>
          </>
        )}

        <div className="h-4 w-[1px] bg-[var(--border-subtle)] mx-0.5" />

        {/* Mode Toggle Capsule Button */}
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={handleToggleConciseMode}
          className="px-2 py-1 rounded-lg bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] active:scale-95 text-[var(--text-secondary)] hover:text-[var(--text-primary)] flex items-center space-x-1 font-sans text-xs font-medium border border-[var(--border-subtle)] transition-all shadow-sm shrink-0 cursor-pointer"
          title={isConciseMode ? t('webTerminal.accessoryKeys.expandFull', '切换至完整按键模式') : t('webTerminal.accessoryKeys.collapseConcise', '切换至简洁按键模式')}
        >
          {isConciseMode ? (
            <>
              <MoreHorizontal className="w-3.5 h-3.5 text-[var(--accent-text)]" />
              <span className="text-[11px]">{t('webTerminal.accessoryKeys.moreKeys', '更多')}</span>
            </>
          ) : (
            <>
              <SlidersHorizontal className="w-3.5 h-3.5 text-[var(--accent-text)]" />
              <span className="text-[11px]">{t('webTerminal.accessoryKeys.conciseKeys', '简洁')}</span>
            </>
          )}
        </button>
      </div>

      {/* Right Fixed Controls: Keyboard Toggle & Done/Checkmark Dismiss */}
      <div className="flex items-center space-x-1 pl-1 border-l border-[var(--border-subtle)] shrink-0">
        <button
          type="button"
          onTouchStart={(e) => e.preventDefault()}
          onMouseDown={(e) => e.preventDefault()}
          onClick={onToggleKeyboard}
          className={`p-1.5 rounded-lg border transition-all active:scale-95 ${
            isKeyboardOpen
              ? 'bg-[var(--accent-soft-bg)] text-[var(--accent-text)] border-[var(--accent-soft-border)] shadow-xs'
              : 'bg-[var(--bg-control)] hover:bg-[var(--bg-control-hover)] text-[var(--text-primary)] border-[var(--border-subtle)]'
          }`}
          title={isKeyboardOpen ? t('webTerminal.hideKeyboard') : t('webTerminal.showKeyboard')}
        >
          <Keyboard className="w-3.5 h-3.5" />
        </button>

        {/* Dedicated Dismiss Checkmark Button (打勾收起软键盘 / 完成) */}
        <button
          type="button"
          onClick={onHideKeyboard || onToggleKeyboard}
          className="px-2 py-1 rounded-lg bg-[var(--status-success-bg)] hover:opacity-90 active:scale-95 text-[var(--status-success-text)] border border-[var(--status-success-border)] flex items-center space-x-1 transition-all shadow-sm cursor-pointer"
          title={t('webTerminal.hideKeyboard')}
        >
          <Check className="w-3.5 h-3.5 stroke-[2.5]" />
          <span className="text-[11px] font-semibold">{t('webTerminal.done')}</span>
        </button>
      </div>
    </div>
  );
};
