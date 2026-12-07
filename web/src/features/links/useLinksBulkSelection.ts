import { useCallback, useMemo, useState } from 'react';
import { toast } from 'sonner';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { type AdminLink, type BulkLinkAction, linkCompositeKey, useBulkLinkAction } from './api';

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

export interface SelectedLinkItem {
  key: string;
  code: string;
  domainId: number;
  domainHost?: string;
}

export interface BulkActionFailedItem {
  key: string;
  code: string;
  domainId: number;
  domainHost?: string;
  error_code?: string;
  status?: number;
  message: string;
}

export interface BulkActionAggregatedResult {
  action: BulkLinkAction;
  requested: number;
  succeeded_count: number;
  failed_count: number;
  succeeded_items: SelectedLinkItem[];
  failed: BulkActionFailedItem[];
}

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
  const [selectedKeys, setSelectedKeys] = useState<string[]>([]);
  const [selectionMode, setSelectionMode] = useState(false);
  const [selectionAnchorKey, setSelectionAnchorKey] = useState<string | null>(null);
  const [bulkResult, setBulkResult] = useState<BulkActionAggregatedResult | null>(null);
  const [bulkPurging, setBulkPurging] = useState(false);
  const [running, setRunning] = useState(false);

  if (scopeKey !== prevScopeKey) {
    setPrevScopeKey(scopeKey);
    if (selectedKeys.length > 0) {
      setSelectedKeys([]);
    }
    if (selectionMode) {
      setSelectionMode(false);
    }
    if (selectionAnchorKey !== null) {
      setSelectionAnchorKey(null);
    }
    if (bulkResult !== null) {
      setBulkResult(null);
    }
    if (bulkPurging) {
      setBulkPurging(false);
    }
  }

  const allLinksByKey = useMemo(() => {
    const map = new Map<string, AdminLink>();
    for (const item of allLinks) {
      map.set(linkCompositeKey(item.code, item.domain_id), item);
    }
    return map;
  }, [allLinks]);

  const effectiveSelectedKeys = useMemo(() => {
    const deduped: string[] = [];
    const seen = new Set<string>();
    for (const key of selectedKeys) {
      if (!allLinksByKey.has(key) || seen.has(key)) continue;
      seen.add(key);
      deduped.push(key);
    }
    return deduped;
  }, [allLinksByKey, selectedKeys]);

  const effectiveSelectedItems = useMemo<SelectedLinkItem[]>(() => {
    const items: SelectedLinkItem[] = [];
    for (const key of effectiveSelectedKeys) {
      const link = allLinksByKey.get(key);
      if (!link) continue;
      items.push({
        key,
        code: link.code,
        domainId: link.domain_id ?? domainId ?? 0,
        domainHost: link.domain_host,
      });
    }
    return items;
  }, [allLinksByKey, domainId, effectiveSelectedKeys]);

  const selectedKeySet = useMemo(() => new Set(effectiveSelectedKeys), [effectiveSelectedKeys]);
  const inSelectionMode =
    writable && allLinks.length > 0 && (selectionMode || effectiveSelectedKeys.length > 0);
  const allSelectedLoaded =
    allLinks.length > 0 &&
    allLinks
      .slice(0, MAX_BULK_SELECTED)
      .every((link) => selectedKeySet.has(linkCompositeKey(link.code, link.domain_id)));

  const handleEnterSelectionMode = useCallback(() => {
    setSelectionMode(true);
  }, []);

  const handleExitSelectionMode = useCallback(() => {
    setSelectedKeys([]);
    setSelectionMode(false);
    setSelectionAnchorKey(null);
  }, []);

  const handleToggleSelectLink = useCallback(
    (link: AdminLink, shiftKey = false) => {
      const key = linkCompositeKey(link.code, link.domain_id);
      if (shiftKey && selectionAnchorKey && selectionAnchorKey !== key) {
        const anchorIdx = allLinks.findIndex(
          (item) => linkCompositeKey(item.code, item.domain_id) === selectionAnchorKey,
        );
        const targetIdx = allLinks.findIndex(
          (item) => linkCompositeKey(item.code, item.domain_id) === key,
        );
        if (anchorIdx !== -1 && targetIdx !== -1) {
          const start = Math.min(anchorIdx, targetIdx);
          const end = Math.max(anchorIdx, targetIdx);
          const nextSet = new Set(effectiveSelectedKeys);
          let capped = false;
          for (let i = start; i <= end; i++) {
            const item = allLinks[i];
            if (!item) continue;
            const itemKey = linkCompositeKey(item.code, item.domain_id);
            if (nextSet.has(itemKey)) continue;
            if (nextSet.size >= MAX_BULK_SELECTED) {
              capped = true;
              break;
            }
            nextSet.add(itemKey);
          }
          if (capped) {
            toast.info(`单次批量操作最多选择 ${MAX_BULK_SELECTED} 条短链`);
          }
          setSelectedKeys([...nextSet]);
          setSelectionAnchorKey(key);
          return;
        }
      }

      if (selectedKeySet.has(key)) {
        setSelectedKeys(effectiveSelectedKeys.filter((item) => item !== key));
        setSelectionAnchorKey(key);
        return;
      }
      if (effectiveSelectedKeys.length >= MAX_BULK_SELECTED) {
        toast.error(`单次批量操作最多选择 ${MAX_BULK_SELECTED} 条短链`);
        return;
      }
      setSelectedKeys([...effectiveSelectedKeys, key]);
      setSelectionAnchorKey(key);
    },
    [allLinks, effectiveSelectedKeys, selectedKeySet, selectionAnchorKey],
  );

  const handleToggleSelectAllLoaded = useCallback(() => {
    if (allSelectedLoaded) {
      setSelectedKeys([]);
      setSelectionAnchorKey(null);
      return;
    }
    const nextKeys: string[] = [];
    const seen = new Set<string>();
    for (const item of allLinks) {
      const key = linkCompositeKey(item.code, item.domain_id);
      if (seen.has(key)) continue;
      seen.add(key);
      nextKeys.push(key);
      if (nextKeys.length >= MAX_BULK_SELECTED) break;
    }
    if (allLinks.length > MAX_BULK_SELECTED) {
      toast.info(`已选中前 ${MAX_BULK_SELECTED} 条短链（单次批量上限 ${MAX_BULK_SELECTED} 条）`);
    }
    setSelectedKeys(nextKeys);
    setSelectionAnchorKey(nextKeys[nextKeys.length - 1] ?? null);
  }, [allLinks, allSelectedLoaded]);

  const executeBulkAction = useCallback(
    async (
      action: BulkLinkAction,
      items: SelectedLinkItem[],
      tagIds?: number[],
      isUndo = false,
    ) => {
      if (items.length === 0) return;

      // 按域名分桶发送显式 domain_id（默认域名传 0），确保跨域名同短码不会触发 LINK_CODE_AMBIGUOUS。
      const groups = new Map<number, SelectedLinkItem[]>();
      for (const item of items) {
        const list = groups.get(item.domainId);
        if (list) {
          if (!list.some((existing) => existing.code === item.code)) {
            list.push(item);
          }
        } else {
          groups.set(item.domainId, [item]);
        }
      }

      setRunning(true);
      try {
        const succeededItems: SelectedLinkItem[] = [];
        const failedItems: BulkActionFailedItem[] = [];
        let succeededCount = 0;
        let failedCount = 0;
        let requested = 0;
        let firstError: unknown = null;

        for (const [groupDomainId, groupItems] of groups) {
          const itemByCode = new Map(groupItems.map((item) => [item.code, item]));
          requested += groupItems.length;
          try {
            const res = await bulkLinkAction.mutateAsync({
              action,
              codes: groupItems.map((item) => item.code),
              domain_id: groupDomainId,
              ...(tagIds && tagIds.length > 0 ? { tag_ids: tagIds } : {}),
            });
            succeededCount += res.succeeded_count;
            failedCount += res.failed_count;
            for (const code of res.succeeded_codes) {
              const matched = itemByCode.get(code);
              if (matched) {
                succeededItems.push(matched);
              }
            }
            for (const f of res.failed) {
              const matched = itemByCode.get(f.code);
              failedItems.push({
                key: linkCompositeKey(f.code, groupDomainId),
                code: f.code,
                domainId: groupDomainId,
                domainHost: matched?.domainHost,
                error_code: f.error_code,
                message: f.message,
              });
            }
          } catch (err) {
            if (firstError === null) firstError = err;
            if (groups.size === 1) {
              throw err;
            }
            failedCount += groupItems.length;
            const errCode = err instanceof APIError ? err.code : undefined;
            const errStatus = err instanceof APIError ? err.status : undefined;
            const errRawMsg =
              err instanceof APIError
                ? err.rawMessage
                : err instanceof Error
                  ? err.message
                  : getErrorMessage(err);
            for (const item of groupItems) {
              failedItems.push({
                key: item.key,
                code: item.code,
                domainId: item.domainId,
                domainHost: item.domainHost,
                error_code: errCode,
                status: errStatus,
                message: errRawMsg,
              });
            }
          }
        }

        if (firstError !== null && succeededCount === 0 && failedItems.length === requested) {
          throw firstError;
        }

        const aggregated: BulkActionAggregatedResult = {
          action,
          requested,
          succeeded_count: succeededCount,
          failed_count: failedCount,
          succeeded_items: succeededItems,
          failed: failedItems,
        };

        if (aggregated.failed_count > 0) {
          setBulkResult(aggregated);
          setSelectedKeys(aggregated.failed.map((item) => item.key));
          setSelectionAnchorKey(aggregated.failed[0]?.key ?? null);
        } else {
          setBulkResult(null);
          handleExitSelectionMode();
        }

        const actionLabel = BULK_ACTION_LABELS[action];
        if (aggregated.succeeded_count > 0) {
          const summary = isUndo
            ? `已撤销批量操作：已${actionLabel} ${aggregated.succeeded_count} 条`
            : aggregated.failed_count > 0
              ? `批量${actionLabel}完成：成功 ${aggregated.succeeded_count} 条，失败 ${aggregated.failed_count} 条`
              : `已批量${actionLabel} ${aggregated.succeeded_count} 条短链`;
          const undoAction = !isUndo ? UNDO_ACTION_MAP[action] : undefined;
          toast.success(summary, {
            ...(undoAction && aggregated.succeeded_items.length > 0
              ? {
                  action: {
                    label: '撤销',
                    onClick: () =>
                      void executeBulkAction(
                        undoAction,
                        aggregated.succeeded_items,
                        undefined,
                        true,
                      ),
                  },
                }
              : {}),
          });
        } else if (aggregated.failed_count > 0) {
          toast.error(`批量${actionLabel}失败：${aggregated.failed_count} 条短链未处理`);
        }
      } catch (err) {
        toast.error(`批量操作失败：${getErrorMessage(err)}`);
      } finally {
        setRunning(false);
      }
    },
    [bulkLinkAction, handleExitSelectionMode],
  );

  const dismissBulkResult = useCallback(() => {
    setBulkResult(null);
  }, []);

  return {
    effectiveSelectedItems,
    selectedKeySet,
    inSelectionMode,
    allSelectedLoaded,
    bulkResult,
    bulkPurging,
    isPending: running || bulkLinkAction.isPending,
    setBulkPurging,
    dismissBulkResult,
    handleEnterSelectionMode,
    handleExitSelectionMode,
    handleToggleSelectLink,
    handleToggleSelectAllLoaded,
    executeBulkAction,
  };
}
