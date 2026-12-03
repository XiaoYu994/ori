import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { MAX_LINK_SEARCH_BYTES, MAX_TAG_FILTER_IDS } from '@/lib/constants';
import { utf8ByteLength } from '@/lib/form-helpers';
import { isExactShortCode } from '@/lib/short-url';
import type { LinkSort, LinkStatusFilter, TagMatchMode } from './api';
import type { LinksViewMode } from './LinkCard';

const VIEW_STORAGE_KEY = 'ori:links-view';

export const STATUS_TABS: ReadonlyArray<{ value: LinkStatusFilter; label: string }> = [
  { value: '', label: '全部' },
  { value: 'active', label: '活跃' },
  { value: 'disabled', label: '已停用' },
  { value: 'expired', label: '已过期' },
  { value: 'banned', label: '已封禁' },
];

export interface LinksQueryUpdates {
  trashed?: boolean;
  status?: LinkStatusFilter;
  sort?: LinkSort;
  q?: string;
  tags?: number[];
  tagMode?: TagMatchMode;
  domainId?: number | null;
}

function parseDomainIDParam(raw: string | null): number | undefined {
  if (raw === null || raw.trim() === '') return undefined;
  const trimmed = raw.trim();
  if (trimmed === '0') return 0;
  if (!/^[1-9]\d*$/.test(trimmed)) return undefined;
  const n = Number(trimmed);
  return Number.isSafeInteger(n) ? n : undefined;
}

function parseStatusParam(raw: string | null): LinkStatusFilter {
  if (raw === 'active' || raw === 'disabled' || raw === 'expired' || raw === 'banned') {
    return raw;
  }
  return '';
}

function parseSortParam(raw: string | null): LinkSort {
  if (raw === 'clicks' || raw === 'clicks_today' || raw === 'unique_visitors') return raw;
  return 'id';
}

function parseTagIDsParam(raw: string | null): number[] {
  if (!raw) return [];
  const seen = new Set<number>();
  const out: number[] = [];
  for (const part of raw.split(',')) {
    const trimmed = part.trim();
    if (!/^[1-9]\d*$/.test(trimmed)) continue;
    const n = Number(trimmed);
    if (!Number.isSafeInteger(n) || n <= 0 || seen.has(n)) continue;
    seen.add(n);
    out.push(n);
    if (out.length >= MAX_TAG_FILTER_IDS) break;
  }
  return out.sort((a, b) => a - b);
}

function parseTagModeParam(raw: string | null): TagMatchMode {
  return raw === 'any' ? 'any' : 'all';
}

function readStoredView(): LinksViewMode {
  try {
    const val = window.localStorage.getItem(VIEW_STORAGE_KEY);
    return val === 'rows' ? 'rows' : 'cards';
  } catch {
    return 'cards';
  }
}

function persistView(view: LinksViewMode): void {
  try {
    window.localStorage.setItem(VIEW_STORAGE_KEY, view);
  } catch {
    // 忽略无痕模式等存储受限环境
  }
}

export function useLinksQueryParams(analyticsEnabled: boolean) {
  const [searchParams, setSearchParams] = useSearchParams();

  const trashed = searchParams.get('trashed') === '1' || searchParams.get('trashed') === 'true';
  const statusFilter = parseStatusParam(searchParams.get('status'));
  const rawSort = parseSortParam(searchParams.get('sort'));
  const effectiveSort: LinkSort = !trashed && analyticsEnabled ? rawSort : 'id';
  const urlQuery = searchParams.get('q') ?? '';
  const selectedTagIdsParam = searchParams.get('tag') ?? '';
  const selectedTagIds = useMemo(
    () => parseTagIDsParam(selectedTagIdsParam),
    [selectedTagIdsParam],
  );
  const tagMode = parseTagModeParam(searchParams.get('tag_mode'));
  const domainId = parseDomainIDParam(searchParams.get('domain_id'));

  const [prevUrlQuery, setPrevUrlQuery] = useState(urlQuery);
  const [search, setSearch] = useState(urlQuery);
  if (urlQuery !== prevUrlQuery) {
    setPrevUrlQuery(urlQuery);
    if (search.trim() !== urlQuery) {
      setSearch(urlQuery);
    }
  }

  const debounceTimerRef = useRef<number | null>(null);
  const [view, setView] = useState<LinksViewMode>(readStoredView);

  const clearDebounceTimer = useCallback(() => {
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
  }, []);

  const updateQueryParams = useCallback(
    (updates: LinksQueryUpdates) => {
      setSearchParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          if (updates.trashed !== undefined) {
            if (updates.trashed) {
              next.set('trashed', '1');
              next.delete('status');
              next.delete('sort');
            } else {
              next.delete('trashed');
            }
          }
          if (updates.status !== undefined) {
            if (updates.status) next.set('status', updates.status);
            else next.delete('status');
          }
          if (updates.sort !== undefined) {
            if (updates.sort !== 'id') next.set('sort', updates.sort);
            else next.delete('sort');
          }
          if (updates.q !== undefined) {
            if (updates.q) next.set('q', updates.q);
            else next.delete('q');
          }
          if (updates.tags !== undefined) {
            const normalized = [...new Set(updates.tags.filter((id) => id > 0))].sort(
              (a, b) => a - b,
            );
            if (normalized.length > 0) next.set('tag', normalized.join(','));
            else next.delete('tag');
            if (normalized.length <= 1) next.delete('tag_mode');
          }
          if (updates.tagMode !== undefined) {
            if (updates.tagMode === 'any') next.set('tag_mode', 'any');
            else next.delete('tag_mode');
          }
          if (updates.domainId !== undefined) {
            if (updates.domainId === null) next.delete('domain_id');
            else next.set('domain_id', String(updates.domainId));
          }
          return next;
        },
        { replace: true },
      );
    },
    [setSearchParams],
  );

  const handleSearchChange = useCallback(
    (nextValue: string) => {
      setSearch(nextValue);
      clearDebounceTimer();
      const trimmed = nextValue.trim();
      if (utf8ByteLength(trimmed) > MAX_LINK_SEARCH_BYTES) return;
      debounceTimerRef.current = window.setTimeout(() => {
        debounceTimerRef.current = null;
        updateQueryParams({ q: trimmed });
      }, 300);
    },
    [clearDebounceTimer, updateQueryParams],
  );

  const handleSearchCommitNow = useCallback(() => {
    clearDebounceTimer();
    const trimmed = search.trim();
    if (utf8ByteLength(trimmed) <= MAX_LINK_SEARCH_BYTES) {
      updateQueryParams({ q: trimmed });
    }
  }, [clearDebounceTimer, search, updateQueryParams]);

  const handleSearchClear = useCallback(() => {
    clearDebounceTimer();
    setSearch('');
    updateQueryParams({ q: '' });
  }, [clearDebounceTimer, updateQueryParams]);

  useEffect(() => {
    return () => {
      clearDebounceTimer();
    };
  }, [clearDebounceTimer, urlQuery]);

  const handleClearFilters = useCallback(() => {
    clearDebounceTimer();
    setSearch('');
    updateQueryParams({ status: '', q: '', tags: [], tagMode: 'all', domainId: null });
  }, [clearDebounceTimer, updateQueryParams]);

  const handleToggleTagFilter = useCallback(
    (tagId: number) => {
      const next = selectedTagIds.includes(tagId)
        ? selectedTagIds.filter((id) => id !== tagId)
        : [...selectedTagIds, tagId];
      if (next.length > MAX_TAG_FILTER_IDS) {
        toast.info(`最多同时按 ${MAX_TAG_FILTER_IDS} 个标签筛选`);
        return;
      }
      updateQueryParams({ tags: next });
    },
    [selectedTagIds, updateQueryParams],
  );

  const handleChangeView = useCallback((nextView: LinksViewMode) => {
    setView(nextView);
    persistView(nextView);
  }, []);

  const trimmedSearch = search.trim();
  const searchTooLong = utf8ByteLength(trimmedSearch) > MAX_LINK_SEARCH_BYTES;
  const activeFilterCount =
    (!trashed && statusFilter !== '' ? 1 : 0) +
    (urlQuery !== '' ? 1 : 0) +
    (!trashed && selectedTagIds.length > 0 ? 1 : 0) +
    (domainId !== undefined ? 1 : 0);
  const hasActiveFilters = activeFilterCount > 0;
  const canDirectLookup = isExactShortCode(trimmedSearch);

  return {
    searchParams,
    trashed,
    statusFilter,
    effectiveSort,
    urlQuery,
    selectedTagIdsParam,
    selectedTagIds,
    tagMode,
    domainId,
    search,
    trimmedSearch,
    searchTooLong,
    canDirectLookup,
    activeFilterCount,
    hasActiveFilters,
    view,
    updateQueryParams,
    handleSearchChange,
    handleSearchCommitNow,
    handleSearchClear,
    handleClearFilters,
    handleToggleTagFilter,
    handleChangeView,
  };
}
