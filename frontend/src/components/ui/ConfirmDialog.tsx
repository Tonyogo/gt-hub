import React from 'react';
import { AlertTriangle, Info, Loader2 } from 'lucide-react';
import { ModalShell } from './ModalShell';
import { useTranslation } from '../../i18n/LanguageContext';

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

export const ConfirmDialog: React.FC<ConfirmDialogProps> = ({
  isOpen,
  onClose,
  onConfirm,
  title,
  description,
  confirmText,
  cancelText,
  tone = 'danger',
  isLoading = false,
}) => {
  const { t } = useTranslation();

  const resolvedCancelText = cancelText || t('common.cancel', '取消');
  const resolvedConfirmText = confirmText || t('common.confirm', '确认');

  const iconNode =
    tone === 'primary' ? (
      <Info className="w-4 h-4 text-[var(--accent-text)]" />
    ) : tone === 'warning' ? (
      <AlertTriangle className="w-4 h-4 text-[var(--status-warning-text)]" />
    ) : (
      <AlertTriangle className="w-4 h-4 text-[var(--status-danger-text)]" />
    );

  const confirmButtonClassName =
    tone === 'primary'
      ? 'ui-btn-primary px-3.5 py-1.5 flex items-center space-x-1.5 cursor-pointer'
      : tone === 'warning'
      ? 'px-3.5 py-1.5 rounded-lg bg-[var(--status-warning-bg)] text-[var(--status-warning-text)] border border-[var(--status-warning-border)] hover:opacity-90 text-[13px] font-medium transition-all flex items-center space-x-1.5 cursor-pointer disabled:opacity-50 disabled:pointer-events-none'
      : 'ui-btn-danger px-3.5 py-1.5 flex items-center space-x-1.5 cursor-pointer';

  return (
    <ModalShell
      isOpen={isOpen}
      onClose={onClose}
      disableClose={isLoading}
      zIndex="nested"
      maxWidthClassName="max-w-sm"
      title={title}
      icon={iconNode}
      footer={
        <div className="flex items-center justify-end space-x-2">
          <button
            type="button"
            onClick={onClose}
            disabled={isLoading}
            className="ui-btn-secondary px-3.5 py-1.5 disabled:opacity-50"
          >
            {resolvedCancelText}
          </button>
          <button
            type="button"
            onClick={() => {
              void onConfirm();
            }}
            disabled={isLoading}
            className={confirmButtonClassName}
          >
            {isLoading && <Loader2 className="w-3.5 h-3.5 animate-spin text-current" />}
            <span>{resolvedConfirmText}</span>
          </button>
        </div>
      }
    >
      <div className="text-xs text-[var(--text-secondary)] leading-relaxed">
        {description}
      </div>
    </ModalShell>
  );
};

export default ConfirmDialog;
