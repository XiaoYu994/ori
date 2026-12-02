import { useCallback, useEffect, useRef, useState } from 'react';
import { fetchLinkTitle } from './api';

interface UseLinkTitleFetchOptions {
  orgId: number;
  enabled: boolean;
  isValidURL: (raw: string) => boolean;
  onApplyTitle: (title: string, markDirty: boolean) => void;
}

/*
  useLinkTitleFetch 为创建短链表单提供 500ms 防抖自动抓标题、AbortController 取消过期请求、
  手动编辑保护（用户一旦手工输入标题则不再覆盖）以及显式重新抓取能力。
*/
export function useLinkTitleFetch({
  orgId,
  enabled,
  isValidURL,
  onApplyTitle,
}: UseLinkTitleFetchOptions) {
  const [fetchingTitle, setFetchingTitle] = useState(false);
  const titleManuallyEditedRef = useRef(false);
  const fetchAbortRef = useRef<AbortController | null>(null);
  const debounceTimerRef = useRef<number | null>(null);
  const lastFetchedUrlRef = useRef('');

  const cancelPendingTitleFetch = useCallback(() => {
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
    if (fetchAbortRef.current) {
      fetchAbortRef.current.abort();
      fetchAbortRef.current = null;
    }
    setFetchingTitle(false);
  }, []);

  useEffect(() => {
    return () => {
      cancelPendingTitleFetch();
    };
  }, [cancelPendingTitleFetch]);

  const runTitleFetch = useCallback(
    async (rawTarget: string, force = false) => {
      const trimmed = rawTarget.trim();
      if (!enabled || !isValidURL(trimmed)) return;
      if (!force && (titleManuallyEditedRef.current || lastFetchedUrlRef.current === trimmed)) {
        return;
      }
      cancelPendingTitleFetch();
      const controller = new AbortController();
      fetchAbortRef.current = controller;
      setFetchingTitle(true);
      try {
        const res = await fetchLinkTitle(orgId, trimmed, controller.signal);
        if (controller.signal.aborted) return;
        lastFetchedUrlRef.current = trimmed;
        if (res.title && (force || !titleManuallyEditedRef.current)) {
          onApplyTitle(res.title, force);
        }
      } catch {
        // 标题抓取属于尽力增强，失败或取消时静默降级不阻断创建。
      } finally {
        if (fetchAbortRef.current === controller) {
          fetchAbortRef.current = null;
          setFetchingTitle(false);
        }
      }
    },
    [cancelPendingTitleFetch, enabled, isValidURL, onApplyTitle, orgId],
  );

  const scheduleTitleFetch = useCallback(
    (nextRawUrl: string) => {
      if (!enabled) return;
      cancelPendingTitleFetch();
      const trimmed = nextRawUrl.trim();
      if (titleManuallyEditedRef.current || !isValidURL(trimmed)) return;
      if (lastFetchedUrlRef.current === trimmed) return;
      debounceTimerRef.current = window.setTimeout(() => {
        debounceTimerRef.current = null;
        void runTitleFetch(trimmed, false);
      }, 500);
    },
    [cancelPendingTitleFetch, enabled, isValidURL, runTitleFetch],
  );

  const markManualTitleEdit = useCallback(() => {
    titleManuallyEditedRef.current = true;
    cancelPendingTitleFetch();
  }, [cancelPendingTitleFetch]);

  const triggerManualFetch = useCallback(
    (rawTarget: string) => {
      titleManuallyEditedRef.current = false;
      void runTitleFetch(rawTarget, true);
    },
    [runTitleFetch],
  );

  const resetTitleFetchState = useCallback(() => {
    cancelPendingTitleFetch();
    titleManuallyEditedRef.current = false;
    lastFetchedUrlRef.current = '';
  }, [cancelPendingTitleFetch]);

  return {
    fetchingTitle,
    scheduleTitleFetch,
    markManualTitleEdit,
    triggerManualFetch,
    cancelPendingTitleFetch,
    resetTitleFetchState,
  };
}
