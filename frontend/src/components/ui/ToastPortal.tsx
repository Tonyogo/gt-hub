import React from 'react';
import { createPortal } from 'react-dom';
import { AlertCircle, CheckCircle2, Info, X } from 'lucide-react';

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

export const ToastPortal: React.FC<ToastPortalProps> = ({
  toasts,
  onDismiss,
  position = 'top-right',
}) => {
  if (toasts.length === 0 || typeof document === 'undefined') {
    return null;
  }

  const positionClass =
    position === 'top-right'
      ? 'top-4 right-4'
      : 'bottom-4 right-4 sm:bottom-6 sm:right-6';

  return createPortal(
    <div
      className={`fixed ${positionClass} z-[70] flex flex-col gap-2 max-w-[calc(100vw-2rem)] sm:max-w-md pointer-events-none`}
    >
      {toasts.map((toast) => (
        <div
          key={toast.id}
          className={`ui-elevated-glass pointer-events-auto flex items-center justify-between gap-2.5 px-3.5 py-2.5 rounded-xl border shadow-[var(--shadow-popover)] text-xs ${
            toast.type === 'error'
              ? 'border-[var(--status-danger-border)] text-[var(--status-danger-text)]'
              : toast.type === 'success'
              ? 'border-[var(--status-success-border)] text-[var(--status-success-text)]'
              : 'border-[var(--border-default)] text-[var(--text-primary)]'
          }`}
        >
          <div className="flex items-center gap-2 min-w-0">
            {toast.type === 'error' && <AlertCircle className="w-4 h-4 shrink-0" />}
            {toast.type === 'success' && <CheckCircle2 className="w-4 h-4 shrink-0" />}
            {toast.type === 'info' && <Info className="w-4 h-4 text-[var(--accent-text)] shrink-0" />}
            <span className="break-words">{toast.message}</span>
          </div>
          <button
            type="button"
            aria-label="Close"
            onClick={() => onDismiss(toast.id)}
            className="p-1 rounded-md hover:bg-[var(--bg-control-hover)] text-[var(--text-secondary)] hover:text-[var(--text-primary)] transition-colors shrink-0"
          >
            <X className="w-3.5 h-3.5" />
          </button>
        </div>
      ))}
    </div>,
    document.body
  );
};

export default ToastPortal;
