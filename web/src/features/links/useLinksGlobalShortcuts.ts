import { useEffect } from 'react';

interface UseLinksGlobalShortcutsOptions {
  anyModalOpen: boolean;
  inSelectionMode: boolean;
  writable: boolean;
  trashed: boolean;
  quotaUnavailable: boolean;
  onExitSelectionMode: () => void;
  onFocusSearch: () => void;
  onDesktopPasteUrl: (url: string) => void;
  onMobilePasteUrl: (url: string) => void;
}

function isEditableTarget(target: HTMLElement | null): boolean {
  if (!target) return false;
  return (
    target.tagName === 'INPUT' ||
    target.tagName === 'TEXTAREA' ||
    target.tagName === 'SELECT' ||
    target.isContentEditable
  );
}

// 统一收口通用直觉手势（/ 聚焦搜索、Esc 退出批量态、空白处 Omni-Paste），避免多份弹窗判定漂移。
export function useLinksGlobalShortcuts({
  anyModalOpen,
  inSelectionMode,
  writable,
  trashed,
  quotaUnavailable,
  onExitSelectionMode,
  onFocusSearch,
  onDesktopPasteUrl,
  onMobilePasteUrl,
}: UseLinksGlobalShortcutsOptions): void {
  useEffect(() => {
    function onKeyDown(e: KeyboardEvent) {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target as HTMLElement | null;
      if (e.key === 'Escape') {
        if (
          !anyModalOpen &&
          inSelectionMode &&
          !target?.closest('[role="dialog"], [role="alertdialog"], [role="menu"], [role="listbox"]')
        ) {
          e.preventDefault();
          onExitSelectionMode();
        }
        return;
      }

      if (isEditableTarget(target) || target?.closest('[role="dialog"]')) {
        return;
      }

      if (anyModalOpen) return;

      if (e.key === '/') {
        e.preventDefault();
        onFocusSearch();
      }
    }

    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [anyModalOpen, inSelectionMode, onExitSelectionMode, onFocusSearch]);

  useEffect(() => {
    function onPaste(e: ClipboardEvent) {
      if (!writable || trashed || quotaUnavailable || anyModalOpen) return;
      const target = e.target as HTMLElement | null;
      if (isEditableTarget(target)) {
        return;
      }
      const text = e.clipboardData?.getData('text')?.trim() ?? '';
      if (!/^https?:\/\/\S+$/i.test(text)) return;

      e.preventDefault();
      const isMobile =
        typeof window.matchMedia === 'function' && window.matchMedia('(max-width: 639px)').matches;
      if (isMobile) {
        onMobilePasteUrl(text);
      } else {
        onDesktopPasteUrl(text);
      }
    }

    window.addEventListener('paste', onPaste);
    return () => window.removeEventListener('paste', onPaste);
  }, [anyModalOpen, onDesktopPasteUrl, onMobilePasteUrl, quotaUnavailable, trashed, writable]);
}
