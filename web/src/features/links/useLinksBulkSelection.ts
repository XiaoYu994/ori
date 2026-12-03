import { useCallback, useMemo, useState } from 'react';
import { toast } from 'sonner';
import { getErrorMessage } from '@/lib/api-client';
import {
  type AdminLink,
  type BulkLinkAction,
  type BulkLinkActionResponse,
  useBulkLinkAction,
} from './api';

export const MAX_BULK_SELECTED = 100;

export const UNDO_ACTION_MAP: Partial<Record<BulkLinkAction, BulkLinkAction>> = {
  enable: 'disable',
  disable: 'enable',
  delete: 'restore',
  restore: 'delete',
};

export const BULK_ACTION_LABELS: Record<BulkLinkAction, string> = {
  enable: '启用',
  disable: '停用',
  delete: '移入回收站',
  restore: '恢复',
  permanent_delete: '彻底删除',
  add_tags: '添加标签',
  remove_tags: '移除标签',
};

interface UseLinksBulkSelectionOptions {
  orgId: number;
  scopeKey: string;
  writable: boolean;
  domainId?: number;
  allLinks: AdminLink[];
}

export function useLinksBulkSelection({
  orgId,
  scopeKey,
  writable,
  domainId,
  allLinks,
}: UseLinksBulkSelectionOptions) {
  const bulkLinkAction = useBulkLinkAction(orgId);

  const [prevScopeKey, setPrevScopeKey] = useState(scopeKey);
  const [selectedCodes, setSelectedCodes] = useState<string[]>([]);
  const [selectionMode, setSelectionMode] = useState(false);
  const [selectionAnchorCode, setSelectionAnchorCode] = useState<string | null>(null);
  const [bulkResult, setBulkResult] = useState<BulkLinkActionResponse | null>(null);
  const [bulkPurging, setBulkPurging] = useState(false);

  if (scopeKey !== prevScopeKey) {
    setPrevScopeKey(scopeKey);
    if (selectedCodes.length > 0) {
      setSelectedCodes([]);
    }
    if (selectionMode) {
      setSelectionMode(false);
    }
    if (selectionAnchorCode !== null) {
      setSelectionAnchorCode(null);
    }
    if (bulkResult !== null) {
      setBulkResult(null);
    }
    if (bulkPurging) {
      setBulkPurging(false);
    }
  }

  const allLinksCodeSet = useMemo(() => new Set(allLinks.map((item) => item.code)), [allLinks]);
  const effectiveSelectedCodes = useMemo(
    () => selectedCodes.filter((code) => allLinksCodeSet.has(code)),
    [allLinksCodeSet, selectedCodes],
  );
  const selectedCodeSet = useMemo(() => new Set(effectiveSelectedCodes), [effectiveSelectedCodes]);
  const inSelectionMode =
    writable && allLinks.length > 0 && (selectionMode || effectiveSelectedCodes.length > 0);
  const allSelectedLoaded =
    allLinks.length > 0 &&
    allLinks.slice(0, MAX_BULK_SELECTED).every((link) => selectedCodeSet.has(link.code));

  const handleEnterSelectionMode = useCallback(() => {
    setSelectionMode(true);
  }, []);

  const handleExitSelectionMode = useCallback(() => {
    setSelectedCodes([]);
    setSelectionMode(false);
    setSelectionAnchorCode(null);
  }, []);

  const handleToggleSelectCode = useCallback(
    (code: string, shiftKey = false) => {
      if (shiftKey && selectionAnchorCode && selectionAnchorCode !== code) {
        const anchorIdx = allLinks.findIndex((item) => item.code === selectionAnchorCode);
        const targetIdx = allLinks.findIndex((item) => item.code === code);
        if (anchorIdx !== -1 && targetIdx !== -1) {
          const start = Math.min(anchorIdx, targetIdx);
          const end = Math.max(anchorIdx, targetIdx);
          const nextSet = new Set(effectiveSelectedCodes);
          let capped = false;
          for (let i = start; i <= end; i++) {
            const item = allLinks[i];
            if (!item || nextSet.has(item.code)) continue;
            if (nextSet.size >= MAX_BULK_SELECTED) {
              capped = true;
              break;
            }
            nextSet.add(item.code);
          }
          if (capped) {
            toast.info(`单次批量操作最多选择 ${MAX_BULK_SELECTED} 条短链`);
          }
          setSelectedCodes([...nextSet]);
          setSelectionAnchorCode(code);
          return;
        }
      }

      if (effectiveSelectedCodes.includes(code)) {
        setSelectedCodes(effectiveSelectedCodes.filter((item) => item !== code));
        setSelectionAnchorCode(code);
        return;
      }
      if (effectiveSelectedCodes.length >= MAX_BULK_SELECTED) {
        toast.error(`单次批量操作最多选择 ${MAX_BULK_SELECTED} 条短链`);
        return;
      }
      setSelectedCodes([...effectiveSelectedCodes, code]);
      setSelectionAnchorCode(code);
    },
    [allLinks, effectiveSelectedCodes, selectionAnchorCode],
  );

  const handleToggleSelectAllLoaded = useCallback(() => {
    if (allSelectedLoaded) {
      setSelectedCodes([]);
      setSelectionAnchorCode(null);
      return;
    }
    const slice = allLinks.slice(0, MAX_BULK_SELECTED).map((item) => item.code);
    if (allLinks.length > MAX_BULK_SELECTED) {
      toast.info(`已选中前 ${MAX_BULK_SELECTED} 条短链（单次批量上限 ${MAX_BULK_SELECTED} 条）`);
    }
    setSelectedCodes(slice);
    setSelectionAnchorCode(slice[slice.length - 1] ?? null);
  }, [allLinks, allSelectedLoaded]);

  const executeBulkAction = useCallback(
    async (action: BulkLinkAction, codes: string[], tagIds?: number[], isUndo = false) => {
      if (codes.length === 0) return;
      try {
        const res = await bulkLinkAction.mutateAsync({
          action,
          codes,
          ...(domainId !== undefined ? { domain_id: domainId } : {}),
          ...(tagIds && tagIds.length > 0 ? { tag_ids: tagIds } : {}),
        });
        if (res.failed_count > 0) {
          setBulkResult(res);
          setSelectedCodes(res.failed.map((item) => item.code));
          setSelectionAnchorCode(res.failed[0]?.code ?? null);
        } else {
          setBulkResult(null);
          handleExitSelectionMode();
        }

        const actionLabel = BULK_ACTION_LABELS[action];
        if (res.succeeded_count > 0) {
          const summary = isUndo
            ? `已撤销批量操作：已${actionLabel} ${res.succeeded_count} 条`
            : res.failed_count > 0
              ? `批量${actionLabel}完成：成功 ${res.succeeded_count} 条，失败 ${res.failed_count} 条`
              : `已批量${actionLabel} ${res.succeeded_count} 条短链`;
          const undoAction = !isUndo ? UNDO_ACTION_MAP[action] : undefined;
          toast.success(summary, {
            ...(undoAction && res.succeeded_codes.length > 0
              ? {
                  action: {
                    label: '撤销',
                    onClick: () =>
                      void executeBulkAction(undoAction, res.succeeded_codes, undefined, true),
                  },
                }
              : {}),
          });
        } else if (res.failed_count > 0) {
          toast.error(`批量${actionLabel}失败：${res.failed_count} 条短链未处理`);
        }
      } catch (err) {
        toast.error(`批量操作失败：${getErrorMessage(err)}`);
      }
    },
    [bulkLinkAction, domainId, handleExitSelectionMode],
  );

  const dismissBulkResult = useCallback(() => {
    setBulkResult(null);
  }, []);

  return {
    effectiveSelectedCodes,
    selectedCodeSet,
    inSelectionMode,
    allSelectedLoaded,
    bulkResult,
    bulkPurging,
    isPending: bulkLinkAction.isPending,
    setBulkPurging,
    dismissBulkResult,
    handleEnterSelectionMode,
    handleExitSelectionMode,
    handleToggleSelectCode,
    handleToggleSelectAllLoaded,
    executeBulkAction,
  };
}
