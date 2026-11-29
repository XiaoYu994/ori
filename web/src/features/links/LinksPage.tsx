import { type FormEvent, useEffect, useMemo, useRef, useState } from 'react';
import { useWindowVirtualizer } from '@tanstack/react-virtual';
import {
  ArrowRight,
  Ban,
  Check,
  CheckCircle2,
  ChevronDown,
  CornerDownLeft,
  Download,
  Eye,
  Keyboard,
  LayoutList,
  Link2,
  Plus,
  RefreshCw,
  RotateCcw,
  Rows3,
  Search,
  Send,
  SlidersHorizontal,
  Sparkles,
  Tag as TagIcon,
  Trash2,
  Upload,
  X,
} from 'lucide-react';
import { useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { QRCodeDialog } from '@/components/QRCodeDialog';
import { Button } from '@/components/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Input } from '@/components/ui/input';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { SegmentedControl } from '@/components/ui/segmented-control';
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useAnalyticsEnabled, usePublicBaseUrl } from '@/features/auth/api';
import { canWriteLinks } from '@/features/auth/permissions';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { MAX_LINK_SEARCH_BYTES, MAX_TAG_FILTER_IDS } from '@/lib/constants';
import { translateAPIError } from '@/lib/error-messages';
import { utf8ByteLength } from '@/lib/form-helpers';
import { copyToClipboard } from '@/lib/format';
import { buildShortUrl, isExactShortCode } from '@/lib/short-url';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type AdminLink,
  type BulkLinkAction,
  type BulkLinkActionResponse,
  type LinkSort,
  type LinkStatusFilter,
  type TagMatchMode,
  exportLinksCSV,
  useBulkLinkAction,
  useCreateLink,
  useDeleteLink,
  useInfiniteLinks,
  usePermanentDeleteLink,
  usePrefetchLinkDetail,
  useRestoreLink,
  useTags,
  useUpdateLink,
} from './api';
import { BulkImportDialog } from './BulkImportDialog';
import { LinkCard, type LinksViewMode } from './LinkCard';
import { LinkFormDialog } from './LinkFormDialog';
import { TagBadge } from './TagBadge';
import { TagManagerDialog } from './TagManagerDialog';

const VIEW_STORAGE_KEY = 'ori:links-view';

const STATUS_TABS: ReadonlyArray<{ value: LinkStatusFilter; label: string }> = [
  { value: '', label: '全部' },
  { value: 'active', label: '活跃' },
  { value: 'disabled', label: '已停用' },
  { value: 'expired', label: '已过期' },
  { value: 'banned', label: '已封禁' },
];

type QuickPreset = 'never' | '24h' | '7d';

function parseStatusParam(raw: string | null): LinkStatusFilter {
  if (raw === 'active' || raw === 'disabled' || raw === 'expired' || raw === 'banned') {
    return raw;
  }
  return '';
}

function parseSortParam(raw: string | null): LinkSort {
  if (raw === 'clicks' || raw === 'clicks_today') return raw;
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

const MAX_BULK_SELECTED = 100;

const UNDO_ACTION_MAP: Partial<Record<BulkLinkAction, BulkLinkAction>> = {
  enable: 'disable',
  disable: 'enable',
  delete: 'restore',
  restore: 'delete',
};

const BULK_ACTION_LABELS: Record<BulkLinkAction, string> = {
  enable: '启用',
  disable: '停用',
  delete: '移入回收站',
  restore: '恢复',
  permanent_delete: '彻底删除',
  add_tags: '添加标签',
  remove_tags: '移除标签',
};

export function LinksPage() {
  const { org } = useCurrentOrg();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const searchInputRef = useRef<HTMLInputElement>(null);

  const publicBaseUrl = usePublicBaseUrl();
  const analyticsEnabled = useAnalyticsEnabled();
  const writable = canWriteLinks(org.role);
  const quotaUnavailable = org.link_quota === 0 || org.link_usage >= org.link_quota;

  useDocumentTitle(`短链管理 · ${org.name}`);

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

  // 顶部极速缩短框状态
  const [quickUrl, setQuickUrl] = useState('');
  const [quickPreset, setQuickPreset] = useState<QuickPreset>('never');
  const [quickError, setQuickError] = useState<string | null>(null);
  const [quickCreated, setQuickCreated] = useState<AdminLink | null>(null);

  // 弹窗与行级操作状态
  const [formOpen, setFormOpen] = useState(false);
  const [bulkImportOpen, setBulkImportOpen] = useState(false);
  const [exporting, setExporting] = useState(false);
  const [bulkPurging, setBulkPurging] = useState(false);
  const [quickDialogUrl, setQuickDialogUrl] = useState('');
  const [tagManagerOpen, setTagManagerOpen] = useState(false);
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);
  const [shortcutHelpOpen, setShortcutHelpOpen] = useState(false);
  const [editingLink, setEditingLink] = useState<AdminLink | null>(null);
  const [qrLink, setQrLink] = useState<AdminLink | null>(null);
  const [purgingLink, setPurgingLink] = useState<AdminLink | null>(null);
  const [mutatingCode, setMutatingCode] = useState<string | null>(null);
  const [focusedCode, setFocusedCode] = useState<string | null>(null);

  const selectionScopeKey = `${org.id}|${trashed ? '1' : '0'}|${statusFilter}|${urlQuery}|${selectedTagIdsParam}|${tagMode}`;
  const [prevSelectionScopeKey, setPrevSelectionScopeKey] = useState(selectionScopeKey);
  const [selectedCodes, setSelectedCodes] = useState<string[]>([]);
  const [bulkResult, setBulkResult] = useState<BulkLinkActionResponse | null>(null);
  if (selectionScopeKey !== prevSelectionScopeKey) {
    setPrevSelectionScopeKey(selectionScopeKey);
    if (selectedCodes.length > 0) {
      setSelectedCodes([]);
    }
    if (bulkResult !== null) {
      setBulkResult(null);
    }
  }

  const listContainerRef = useRef<HTMLDivElement>(null);
  const [listScrollMargin, setListScrollMargin] = useState(0);
  const listScrollMarginRef = useRef(0);

  function updateQueryParams(updates: {
    trashed?: boolean;
    status?: LinkStatusFilter;
    sort?: LinkSort;
    q?: string;
    tags?: number[];
    tagMode?: TagMatchMode;
  }) {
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
        return next;
      },
      { replace: true },
    );
  }

  function handleSearchChange(nextValue: string) {
    setSearch(nextValue);
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
    const trimmed = nextValue.trim();
    if (utf8ByteLength(trimmed) > MAX_LINK_SEARCH_BYTES) return;
    debounceTimerRef.current = window.setTimeout(() => {
      debounceTimerRef.current = null;
      updateQueryParams({ q: trimmed });
    }, 300);
  }

  useEffect(() => {
    return () => {
      if (debounceTimerRef.current !== null) {
        window.clearTimeout(debounceTimerRef.current);
        debounceTimerRef.current = null;
      }
    };
  }, [urlQuery]);

  const tagsQuery = useTags(org.id);
  const orgTags = useMemo(() => tagsQuery.data ?? [], [tagsQuery.data]);
  const linksQuery = useInfiniteLinks(
    org.id,
    effectiveSort,
    statusFilter,
    urlQuery,
    trashed,
    selectedTagIds,
    tagMode,
  );
  const prefetchDetail = usePrefetchLinkDetail(org.id);
  const createLink = useCreateLink(org.id);
  const updateLink = useUpdateLink(org.id);
  const deleteLink = useDeleteLink(org.id);
  const restoreLink = useRestoreLink(org.id);
  const permanentDeleteLink = usePermanentDeleteLink(org.id);
  const bulkLinkAction = useBulkLinkAction(org.id);

  const allLinks = useMemo(() => {
    const pages = linksQuery.data?.pages;
    if (!pages) return [];
    const seen = new Set<string>();
    const deduped: AdminLink[] = [];
    for (const page of pages) {
      for (const item of page.items) {
        if (seen.has(item.code)) continue;
        seen.add(item.code);
        deduped.push(item);
      }
    }
    return deduped;
  }, [linksQuery.data]);

  const allLinksCodeSet = useMemo(() => new Set(allLinks.map((item) => item.code)), [allLinks]);
  const effectiveSelectedCodes = useMemo(
    () => selectedCodes.filter((code) => allLinksCodeSet.has(code)),
    [allLinksCodeSet, selectedCodes],
  );
  const selectedCodeSet = useMemo(() => new Set(effectiveSelectedCodes), [effectiveSelectedCodes]);

  const rowVirtualizer = useWindowVirtualizer({
    count: allLinks.length,
    estimateSize: () => (view === 'rows' ? 68 : 126),
    overscan: 6,
    scrollMargin: listScrollMargin,
    initialRect: { width: 1024, height: 800 },
    getItemKey: (index) => allLinks[index]?.code ?? index,
    measureElement: (el, _entry, instance) => {
      const height = el.getBoundingClientRect().height;
      if (height > 0) return height;
      const idx = Number(el.getAttribute('data-index'));
      return instance.options.estimateSize(Number.isNaN(idx) ? 0 : idx);
    },
  });

  const focusedLink = useMemo(
    () => (focusedCode ? (allLinks.find((item) => item.code === focusedCode) ?? null) : null),
    [allLinks, focusedCode],
  );

  // 非输入态下支持 C 创建、/ 搜索、J/K 或方向键导航、Enter/E/Q 快捷操作与 ? 查看说明。
  useEffect(() => {
    const anyModalOpen =
      formOpen ||
      bulkImportOpen ||
      bulkPurging ||
      tagManagerOpen ||
      mobileFiltersOpen ||
      purgingLink !== null ||
      qrLink !== null;

    function onKeyDown(e: KeyboardEvent) {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === 'Escape') {
        if (shortcutHelpOpen) {
          e.preventDefault();
          setShortcutHelpOpen(false);
        } else if (focusedCode !== null && !anyModalOpen) {
          setFocusedCode(null);
        }
        return;
      }

      const target = e.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable ||
          target.closest('[role="dialog"]'))
      ) {
        return;
      }

      if (anyModalOpen || shortcutHelpOpen) return;

      if (e.key === '?') {
        e.preventDefault();
        setShortcutHelpOpen(true);
        return;
      }
      if (e.key === '/') {
        e.preventDefault();
        searchInputRef.current?.focus();
        return;
      }
      if (writable && !trashed && !quotaUnavailable && e.key.toLowerCase() === 'c') {
        e.preventDefault();
        setQuickDialogUrl('');
        setEditingLink(null);
        setFormOpen(true);
        return;
      }

      if (allLinks.length === 0) return;

      if (e.key === 'j' || e.key === 'ArrowDown') {
        e.preventDefault();
        const curIdx = focusedCode ? allLinks.findIndex((item) => item.code === focusedCode) : -1;
        const nextIdx = Math.min(allLinks.length - 1, curIdx + 1);
        const nextItem = allLinks[nextIdx];
        if (nextItem) {
          setFocusedCode(nextItem.code);
          rowVirtualizer.scrollToIndex(nextIdx, { align: 'auto' });
        }
        return;
      }
      if (e.key === 'k' || e.key === 'ArrowUp') {
        e.preventDefault();
        const curIdx = focusedCode ? allLinks.findIndex((item) => item.code === focusedCode) : -1;
        const prevIdx = Math.max(0, curIdx <= 0 ? 0 : curIdx - 1);
        const prevItem = allLinks[prevIdx];
        if (prevItem) {
          setFocusedCode(prevItem.code);
          rowVirtualizer.scrollToIndex(prevIdx, { align: 'auto' });
        }
        return;
      }

      if (!focusedLink) return;

      if (e.key === 'Enter') {
        if (target && (target.tagName === 'A' || target.tagName === 'BUTTON')) return;
        if (!trashed && analyticsEnabled) {
          e.preventDefault();
          void navigate(routes.linkStats(org.id, focusedLink.code), {
            state: { from: `${routes.orgLinks(org.id)}?${searchParams.toString()}` },
          });
        }
        return;
      }
      if (e.key.toLowerCase() === 'e') {
        if (writable && !trashed && focusedLink.status !== 'banned') {
          e.preventDefault();
          setEditingLink(focusedLink);
          setFormOpen(true);
        }
        return;
      }
      if (e.key.toLowerCase() === 'q') {
        if (!trashed) {
          e.preventDefault();
          setQrLink(focusedLink);
        }
      }
    }

    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    allLinks,
    analyticsEnabled,
    bulkImportOpen,
    bulkPurging,
    focusedCode,
    focusedLink,
    formOpen,
    mobileFiltersOpen,
    navigate,
    org.id,
    purgingLink,
    qrLink,
    quotaUnavailable,
    rowVirtualizer,
    searchParams,
    shortcutHelpOpen,
    tagManagerOpen,
    trashed,
    writable,
  ]);

  // Omni-Paste：非输入态粘贴完整 http(s) URL 时，桌面端填入极速输入框、移动端直接弹出创建窗。
  useEffect(() => {
    const anyModalOpen =
      formOpen ||
      bulkImportOpen ||
      bulkPurging ||
      tagManagerOpen ||
      mobileFiltersOpen ||
      shortcutHelpOpen ||
      purgingLink !== null ||
      qrLink !== null;

    function onPaste(e: ClipboardEvent) {
      if (!writable || trashed || quotaUnavailable || anyModalOpen) return;
      const target = e.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)
      ) {
        return;
      }
      const text = e.clipboardData?.getData('text')?.trim() ?? '';
      if (!/^https?:\/\/\S+$/i.test(text)) return;

      e.preventDefault();
      const isMobile =
        typeof window.matchMedia === 'function' && window.matchMedia('(max-width: 639px)').matches;
      if (isMobile) {
        setQuickDialogUrl(text);
        setEditingLink(null);
        setFormOpen(true);
      } else {
        setQuickUrl(text);
        setQuickError(null);
        document.getElementById('quick-shorten-url')?.focus();
        toast.info('已识别剪贴板网址，按 Enter 立即生成');
      }
    }

    window.addEventListener('paste', onPaste);
    return () => window.removeEventListener('paste', onPaste);
  }, [
    bulkImportOpen,
    bulkPurging,
    formOpen,
    mobileFiltersOpen,
    purgingLink,
    qrLink,
    quotaUnavailable,
    shortcutHelpOpen,
    tagManagerOpen,
    trashed,
    writable,
  ]);

  const trimmedSearch = search.trim();
  const searchTooLong = utf8ByteLength(trimmedSearch) > MAX_LINK_SEARCH_BYTES;
  const hasActiveFilters =
    (!trashed && statusFilter !== '') || urlQuery !== '' || selectedTagIds.length > 0;
  const tagMap = useMemo(() => new Map(orgTags.map((t) => [t.id, t])), [orgTags]);
  const mobileFilterCount =
    (!trashed && statusFilter !== '' ? 1 : 0) +
    (!trashed ? selectedTagIds.length : 0) +
    (!trashed && effectiveSort !== 'id' ? 1 : 0);

  useEffect(() => {
    const el = listContainerRef.current;
    if (!el) return;
    let rafId: number | null = null;
    const measureMargin = () => {
      const next = el.offsetTop;
      if (next !== listScrollMarginRef.current) {
        listScrollMarginRef.current = next;
        setListScrollMargin(next);
      }
    };
    const scheduleMeasure = () => {
      if (rafId !== null) window.cancelAnimationFrame(rafId);
      rafId = window.requestAnimationFrame(() => {
        rafId = null;
        measureMargin();
      });
    };
    scheduleMeasure();
    window.addEventListener('resize', scheduleMeasure);
    const observer =
      typeof ResizeObserver !== 'undefined' ? new ResizeObserver(scheduleMeasure) : null;
    observer?.observe(el);
    return () => {
      if (rafId !== null) window.cancelAnimationFrame(rafId);
      window.removeEventListener('resize', scheduleMeasure);
      observer?.disconnect();
    };
  }, [allLinks.length, view, trashed, writable, hasActiveFilters]);

  function handleClearFilters() {
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
    setSearch('');
    updateQueryParams({ status: '', q: '', tags: [], tagMode: 'all' });
  }

  function handleToggleTagFilter(tagId: number) {
    const next = selectedTagIds.includes(tagId)
      ? selectedTagIds.filter((id) => id !== tagId)
      : [...selectedTagIds, tagId];
    if (next.length > MAX_TAG_FILTER_IDS) {
      toast.info(`最多同时按 ${MAX_TAG_FILTER_IDS} 个标签筛选`);
      return;
    }
    updateQueryParams({ tags: next });
  }

  function handleChangeView(nextView: LinksViewMode) {
    setView(nextView);
    persistView(nextView);
  }

  const canDirectLookup = isExactShortCode(trimmedSearch);

  async function handleQuickShorten(e: FormEvent) {
    e.preventDefault();
    const raw = quickUrl.trim();
    if (!raw) {
      setQuickError('请输入需要缩短的 http 或 https 网址');
      return;
    }
    setQuickError(null);
    const expiresAt =
      quickPreset === '24h'
        ? new Date(Date.now() + 24 * 3600_000).toISOString()
        : quickPreset === '7d'
          ? new Date(Date.now() + 7 * 24 * 3600_000).toISOString()
          : undefined;
    try {
      const created = await createLink.mutateAsync({
        url: raw,
        ...(expiresAt ? { expires_at: expiresAt } : {}),
      });
      setQuickUrl('');
      setQuickCreated(created);
      const shortUrl = buildShortUrl(created.code, publicBaseUrl);
      const copied = await copyToClipboard(shortUrl);
      toast.success(copied ? `已生成并复制 /r/${created.code}` : `已生成 /r/${created.code}`, {
        action: {
          label: '二维码',
          onClick: () => setQrLink(created),
        },
      });
    } catch (err) {
      setQuickError(getErrorMessage(err));
    }
  }

  async function handleToggleDisable(link: AdminLink) {
    const nextDisabled = link.status !== 'disabled';
    setMutatingCode(link.code);
    try {
      await updateLink.mutateAsync({
        code: link.code,
        payload: {
          disabled: nextDisabled,
          ...(typeof link.version === 'number' && link.version > 0
            ? { expected_version: link.version }
            : {}),
        },
      });
      toast.success(nextDisabled ? `已停用 /r/${link.code}` : `已启用 /r/${link.code}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingCode(null);
    }
  }

  async function handleSoftDelete(link: AdminLink) {
    setMutatingCode(link.code);
    try {
      await deleteLink.mutateAsync(link.code);
      toast.success(`已移入回收站 /r/${link.code}`, {
        action: {
          label: '撤销',
          onClick: () => void handleRestore(link),
        },
      });
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingCode(null);
    }
  }

  async function handleRestore(link: AdminLink) {
    setMutatingCode(link.code);
    try {
      await restoreLink.mutateAsync(link.code);
      toast.success(`已恢复短链 /r/${link.code}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingCode(null);
    }
  }

  async function handleConfirmPermanentDelete() {
    if (!purgingLink) return;
    try {
      await permanentDeleteLink.mutateAsync(purgingLink.code);
      toast.success(`已彻底删除 /r/${purgingLink.code}`);
      setPurgingLink(null);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  const allSelectedLoaded =
    allLinks.length > 0 &&
    allLinks.slice(0, MAX_BULK_SELECTED).every((link) => selectedCodeSet.has(link.code));

  function handleToggleSelectCode(code: string) {
    setSelectedCodes((prev) => {
      if (prev.includes(code)) {
        return prev.filter((item) => item !== code);
      }
      if (prev.length >= MAX_BULK_SELECTED) {
        toast.error(`单次批量操作最多选择 ${MAX_BULK_SELECTED} 条短链`);
        return prev;
      }
      return [...prev, code];
    });
  }

  function handleToggleSelectAllLoaded() {
    if (allSelectedLoaded) {
      setSelectedCodes([]);
      return;
    }
    const slice = allLinks.slice(0, MAX_BULK_SELECTED).map((item) => item.code);
    if (allLinks.length > MAX_BULK_SELECTED) {
      toast.info(`已选中前 ${MAX_BULK_SELECTED} 条短链（单次批量上限 ${MAX_BULK_SELECTED} 条）`);
    }
    setSelectedCodes(slice);
  }

  async function handleExportCSV() {
    setExporting(true);
    try {
      await exportLinksCSV(org.id, {
        status: trashed ? undefined : statusFilter || undefined,
        q: urlQuery || undefined,
        trashed,
        tagIds: selectedTagIds,
        tagMode,
      });
      toast.success('短链 CSV 导出已开始下载');
    } catch (err) {
      toast.error(`导出失败：${getErrorMessage(err)}`);
    } finally {
      setExporting(false);
    }
  }

  async function executeBulkAction(
    action: BulkLinkAction,
    codes: string[],
    tagIds?: number[],
    isUndo = false,
  ) {
    if (codes.length === 0) return;
    try {
      const res = await bulkLinkAction.mutateAsync({
        action,
        codes,
        ...(tagIds && tagIds.length > 0 ? { tag_ids: tagIds } : {}),
      });
      if (res.failed_count > 0) {
        setBulkResult(res);
        setSelectedCodes(res.failed.map((item) => item.code));
      } else {
        setBulkResult(null);
        setSelectedCodes([]);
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
  }

  const quickShortUrl = quickCreated ? buildShortUrl(quickCreated.code, publicBaseUrl) : '';
  const showQuickHttpsHint =
    Boolean(quickUrl.trim()) &&
    !/^https?:\/\//i.test(quickUrl.trim()) &&
    /^[^\s/]+\.[^\s]+/.test(quickUrl.trim());

  const createBtn =
    writable && !trashed ? (
      quotaUnavailable ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <span className="inline-flex">
              <Button size="sm" variant="highlight" disabled>
                <Plus className="size-4" />
                创建短链
              </Button>
            </span>
          </TooltipTrigger>
          <TooltipContent>
            {org.link_quota === 0
              ? '当前组织未开放创建额度'
              : '本月创建配额已用完，下月 1 日自动重置'}
          </TooltipContent>
        </Tooltip>
      ) : (
        <Button
          size="sm"
          variant="highlight"
          onClick={() => {
            setQuickDialogUrl('');
            setEditingLink(null);
            setFormOpen(true);
          }}
        >
          <Plus className="size-4" />
          创建短链
          <kbd className="ml-0.5 hidden rounded border border-ink/40 bg-card/70 px-1.5 py-0.5 font-mono text-xs text-ink sm:inline">
            C
          </kbd>
        </Button>
      )
    ) : null;

  return (
    <div className="space-y-5">
      <PageHeader
        title="短链管理"
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <SegmentedControl<'active' | 'trashed'>
              ariaLabel="短链范围"
              value={trashed ? 'trashed' : 'active'}
              onChange={(next) => updateQueryParams({ trashed: next === 'trashed' })}
              className="h-9"
              options={[
                { value: 'active', label: '短链列表' },
                {
                  value: 'trashed',
                  label: (
                    <span className="inline-flex items-center gap-1">
                      <Trash2 className="size-3.5" />
                      回收站
                    </span>
                  ),
                  ariaLabel: '回收站',
                },
              ]}
            />

            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  aria-label="刷新列表"
                  disabled={linksQuery.isFetching}
                  onClick={() => void linksQuery.refetch()}
                  className="px-2.5"
                >
                  <RefreshCw className={cn('size-3.5', linksQuery.isFetching && 'animate-spin')} />
                </Button>
              </TooltipTrigger>
              <TooltipContent>刷新列表</TooltipContent>
            </Tooltip>

            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  aria-label="键盘快捷键"
                  onClick={() => setShortcutHelpOpen(true)}
                  className="hidden px-2.5 sm:inline-flex"
                >
                  <Keyboard className="size-3.5" />
                </Button>
              </TooltipTrigger>
              <TooltipContent>键盘快捷键 (?)</TooltipContent>
            </Tooltip>

            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={exporting || searchTooLong}
              onClick={() => void handleExportCSV()}
            >
              <Download className="size-3.5" />
              {exporting ? '导出中…' : '导出 CSV'}
            </Button>

            {writable && !trashed && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={quotaUnavailable}
                onClick={() => setBulkImportOpen(true)}
              >
                <Upload className="size-3.5" />
                批量导入
              </Button>
            )}

            {createBtn}
          </div>
        }
      />

      {!writable && (
        <div className="flex items-center gap-2 rounded-xl border-[1.25px] border-ink/45 bg-paper-warm/70 px-3.5 py-2.5 text-xs text-ink-secondary">
          <Eye className="size-4 shrink-0 text-ink" />
          当前为只读成员权限，可以浏览短链列表与访问统计，无法新增、编辑或删除。
        </div>
      )}

      {/* 顶部一体化极速缩短框（桌面端） */}
      {writable && !trashed && (
        <div className="hidden space-y-2 sm:block">
          <form
            onSubmit={handleQuickShorten}
            noValidate
            className={cn(
              'flex flex-col gap-2 rounded-2xl border-[1.5px] border-ink bg-card p-2 ink-shadow-sm sm:flex-row sm:items-center',
              quotaUnavailable && 'opacity-70',
            )}
          >
            <div className="flex min-w-0 flex-1 items-center gap-2 pl-2">
              <Send className="size-4 shrink-0 text-ink-secondary" />
              <input
                id="quick-shorten-url"
                name="quickUrl"
                type="url"
                aria-label="极速缩短长链接"
                disabled={quotaUnavailable || createLink.isPending}
                placeholder={
                  quotaUnavailable
                    ? '本月创建配额已不可用，暂无法创建'
                    : '粘贴长链接，按 Enter 立即生成…'
                }
                value={quickUrl}
                onChange={(e) => {
                  setQuickUrl(e.target.value);
                  if (quickError) setQuickError(null);
                }}
                className="h-9 min-w-0 flex-1 bg-transparent text-sm text-ink placeholder:text-muted-foreground focus:outline-none disabled:cursor-not-allowed"
              />
            </div>

            <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border-soft pt-2 sm:border-t-0 sm:pt-0">
              <div
                role="group"
                aria-label="快捷有效期"
                className="inline-flex items-center rounded-lg border border-ink/40 bg-paper-warm/70 p-0.5 text-xs"
              >
                {(
                  [
                    { id: 'never', label: '永不过期' },
                    { id: '24h', label: '24h' },
                    { id: '7d', label: '7天' },
                  ] as const
                ).map((preset) => (
                  <button
                    key={preset.id}
                    type="button"
                    aria-pressed={quickPreset === preset.id}
                    onClick={() => setQuickPreset(preset.id)}
                    className={cn(
                      'rounded-md px-2 py-1 font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer',
                      quickPreset === preset.id
                        ? 'border border-ink bg-card text-ink'
                        : 'text-ink-secondary hover:text-ink',
                    )}
                  >
                    {preset.label}
                  </button>
                ))}
              </div>

              <Button
                type="submit"
                size="sm"
                variant="highlight"
                disabled={quotaUnavailable || createLink.isPending}
              >
                {createLink.isPending ? '生成中…' : '立即缩短'}
                <CornerDownLeft className="size-3.5" />
              </Button>
            </div>
          </form>

          {showQuickHttpsHint && (
            <div className="flex items-center justify-between gap-2 rounded-xl border border-ink/35 bg-hl-yellow/35 px-3 py-1.5 text-xs text-ink">
              <span>网址似乎缺少协议头，是否补全为 https:// ？</span>
              <button
                type="button"
                onClick={() => setQuickUrl(`https://${quickUrl.trim()}`)}
                className="inline-flex items-center gap-1 rounded-md border border-ink bg-card px-2 py-0.5 font-medium hover:bg-hl-yellow cursor-pointer"
              >
                <Sparkles className="size-3" />
                一键补全
              </button>
            </div>
          )}

          {quickError && <ErrorAlert compact message={quickError} />}

          {quickCreated && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border-[1.25px] border-ink bg-hl-mint/45 px-3.5 py-2 text-xs">
              <div className="flex min-w-0 items-center gap-2">
                <CourierCat pose="toast" />
                <span className="font-medium text-ink">已生成：</span>
                <a
                  href={quickShortUrl}
                  target="_blank"
                  rel="noreferrer"
                  className="truncate font-mono font-bold text-ink underline"
                >
                  {quickShortUrl}
                </a>
              </div>
              <div className="flex items-center gap-1.5">
                <CopyButton
                  value={quickShortUrl}
                  variant="pill"
                  size="xs"
                  label="复制短链"
                  toastMessage={`已复制 ${quickShortUrl}`}
                />
                <Button
                  size="sm"
                  variant="outline"
                  className="h-7 px-2 text-xs"
                  onClick={() => setQrLink(quickCreated)}
                >
                  二维码
                </Button>
                <button
                  type="button"
                  aria-label="收起结果提示"
                  onClick={() => setQuickCreated(null)}
                  className="inline-flex size-7 items-center justify-center rounded-md text-ink-secondary hover:bg-card/80 hover:text-ink cursor-pointer"
                >
                  <X className="size-3.5" />
                </button>
              </div>
            </div>
          )}
        </div>
      )}

      {/* 回收站提示横幅：契合 Ori 邮局退件暂存风格 */}
      {trashed && (
        <div className="flex flex-col gap-3 rounded-2xl border-[1.25px] border-dashed border-ink/70 bg-paper-warm/75 px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="flex items-center gap-3.5">
            <CourierCat pose="stamp" className="h-14 w-18 shrink-0" />
            <div className="space-y-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="hl-swipe-peach inline-block px-1.5 py-0.5 text-sm font-bold text-ink">
                  退件暂存箱
                </span>
                <span className="stamp-archived inline-flex items-center rounded px-1.5 py-0.5 font-mono text-xs font-semibold">
                  保留 30 天
                </span>
              </div>
              <p className="text-xs leading-relaxed text-ink-secondary">
                软删除短链已暂停跳转，30 天内可随时一键恢复且历史统计不丢失，到期后自动清理。
              </p>
            </div>
          </div>
        </div>
      )}

      {/* 工具栏：状态筛选（桌面端）+ 搜索 + 标签/排序/视图（桌面端）+ 移动端筛选抽屉 */}
      <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
        {!trashed && (
          <div
            role="group"
            aria-label="状态筛选"
            className="hidden flex-wrap items-center gap-1 sm:flex"
          >
            {STATUS_TABS.map((tab) => {
              const active = statusFilter === tab.value;
              return (
                <button
                  key={tab.value || 'all'}
                  type="button"
                  aria-pressed={active}
                  onClick={() => updateQueryParams({ status: tab.value })}
                  className={cn(
                    'rounded-lg px-2.5 py-1.5 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer',
                    active
                      ? 'hl-swipe-mint font-bold text-ink'
                      : 'text-ink-secondary hover:bg-paper-warm hover:text-ink',
                  )}
                >
                  {tab.label}
                </button>
              );
            })}
          </div>
        )}

        <div className={cn('flex items-center gap-2', trashed && 'w-full justify-between')}>
          <div
            className={cn('relative min-w-0 flex-1 sm:flex-none', trashed ? 'sm:w-72' : 'sm:w-64')}
          >
            <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-ink-secondary" />
            <Input
              ref={searchInputRef}
              id="links-search"
              name="q"
              aria-label="搜索短链"
              placeholder={trashed ? '搜索回收站短码、标题或网址…' : '搜索短码、标题或网址…'}
              className="pl-9 pr-9"
              value={search}
              onChange={(e) => handleSearchChange(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  if (debounceTimerRef.current !== null) {
                    window.clearTimeout(debounceTimerRef.current);
                    debounceTimerRef.current = null;
                  }
                  const trimmed = search.trim();
                  if (utf8ByteLength(trimmed) <= MAX_LINK_SEARCH_BYTES) {
                    updateQueryParams({ q: trimmed });
                  }
                }
              }}
            />
            {search && (
              <button
                type="button"
                aria-label="清空搜索"
                onClick={() => {
                  if (debounceTimerRef.current !== null) {
                    window.clearTimeout(debounceTimerRef.current);
                    debounceTimerRef.current = null;
                  }
                  setSearch('');
                  updateQueryParams({ q: '' });
                }}
                className="absolute right-1.5 top-1/2 inline-flex size-7 -translate-y-1/2 items-center justify-center rounded-md text-ink-secondary hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>

          {!trashed && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => setMobileFiltersOpen(true)}
              className="shrink-0 sm:hidden"
            >
              <SlidersHorizontal className="size-3.5" />
              筛选
              {mobileFilterCount > 0 && (
                <span className="rounded-full bg-hl-yellow px-1.5 text-xs font-bold text-ink tabular-nums">
                  {mobileFilterCount}
                </span>
              )}
            </Button>
          )}

          {!trashed && (orgTags.length > 0 || selectedTagIds.length > 0 || writable) && (
            <div className="hidden sm:block">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    aria-label="标签筛选"
                    className={cn(selectedTagIds.length > 0 && 'border-ink bg-hl-yellow/40')}
                  >
                    <TagIcon className="size-3.5" />
                    <span>
                      {selectedTagIds.length > 0 ? `标签 (${selectedTagIds.length})` : '标签'}
                    </span>
                    <ChevronDown className="size-3.5 opacity-60" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-56">
                  <DropdownMenuLabel>按标签筛选（最多 {MAX_TAG_FILTER_IDS} 个）</DropdownMenuLabel>
                  {orgTags.length > 0 ? (
                    orgTags.map((tag) => {
                      const active = selectedTagIds.includes(tag.id);
                      return (
                        <DropdownMenuItem
                          key={tag.id}
                          onSelect={(e) => {
                            e.preventDefault();
                            handleToggleTagFilter(tag.id);
                          }}
                          className="justify-between"
                        >
                          <span className="flex min-w-0 items-center gap-2">
                            <TagBadge tag={tag} size="xs" />
                          </span>
                          {active && <Check className="size-4 shrink-0 text-ink" />}
                        </DropdownMenuItem>
                      );
                    })
                  ) : (
                    <div className="px-2.5 py-2 text-xs text-muted-foreground">暂无标签</div>
                  )}
                  {writable && (
                    <>
                      <DropdownMenuSeparator />
                      <DropdownMenuItem onSelect={() => setTagManagerOpen(true)}>
                        <TagIcon className="size-3.5 text-ink-secondary" />
                        管理标签…
                      </DropdownMenuItem>
                    </>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )}

          {!trashed && (
            <div className="hidden sm:block">
              <Select
                name="sort"
                value={effectiveSort}
                onValueChange={(next) => updateQueryParams({ sort: next as LinkSort })}
              >
                <SelectTrigger id="links-sort" aria-label="排序方式">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="id">按最新创建</SelectItem>
                  {analyticsEnabled && <SelectItem value="clicks">按累计点击</SelectItem>}
                  {analyticsEnabled && <SelectItem value="clicks_today">按今日点击</SelectItem>}
                </SelectContent>
              </Select>
            </div>
          )}

          <SegmentedControl<LinksViewMode>
            ariaLabel="切换列表视图"
            value={view}
            onChange={handleChangeView}
            className="hidden h-9 sm:inline-flex"
            options={[
              {
                value: 'cards',
                label: <LayoutList className="size-3.5" />,
                title: '卡片视图',
                ariaLabel: '卡片视图',
              },
              {
                value: 'rows',
                label: <Rows3 className="size-3.5" />,
                title: '紧凑列表',
                ariaLabel: '紧凑列表',
              },
            ]}
          />
        </div>
      </div>

      {/* 已选标签条（仅当实际选中标签且非回收站时展示） */}
      {!trashed && selectedTagIds.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5 rounded-xl border border-border-soft bg-paper-warm/45 px-3 py-2">
          <span className="inline-flex items-center gap-1 text-xs font-medium text-ink-secondary">
            <TagIcon className="size-3.5" />
            已选标签：
          </span>
          {selectedTagIds.map((tagId) => {
            const tag = tagMap.get(tagId);
            if (!tag) return null;
            return (
              <TagBadge
                key={tag.id}
                tag={tag}
                active
                onClick={() => handleToggleTagFilter(tag.id)}
              />
            );
          })}
          {selectedTagIds.length >= 2 && (
            <SegmentedControl<TagMatchMode>
              ariaLabel="多标签匹配方式"
              size="sm"
              value={tagMode}
              onChange={(next) => updateQueryParams({ tagMode: next })}
              options={[
                { value: 'all', label: '全部匹配' },
                { value: 'any', label: '任一匹配' },
              ]}
            />
          )}
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => updateQueryParams({ tags: [], tagMode: 'all' })}
            className="h-6 px-2 text-xs text-ink-secondary"
          >
            清空标签
          </Button>
        </div>
      )}

      {/* 8 位短码精确直达提示条（无论列表是否已有结果均可直接跳转） */}
      {!trashed && analyticsEnabled && canDirectLookup && (
        <div className="flex items-center justify-between gap-3 rounded-xl border-[1.25px] border-ink/75 bg-hl-yellow/40 px-3.5 py-2 text-xs">
          <span className="text-ink">
            检测到 8 位完整短码 <code className="font-mono font-bold">/r/{trimmedSearch}</code>
            ，可直接查看单链统计
          </span>
          <Button
            size="sm"
            variant="outline"
            className="h-7 px-2.5 text-xs"
            onClick={() =>
              void navigate(routes.linkStats(org.id, trimmedSearch), {
                state: { from: `${routes.orgLinks(org.id)}?${searchParams.toString()}` },
              })
            }
          >
            直达 /r/{trimmedSearch}
            <ArrowRight className="size-3.5" />
          </Button>
        </div>
      )}

      {searchTooLong && <ErrorAlert compact message="搜索关键词过长，请精简后再试" />}

      {bulkResult && bulkResult.failed_count > 0 && (
        <div
          role="alert"
          className="rounded-xl border-[1.25px] border-ink bg-hl-yellow/35 px-4 py-3 text-xs"
        >
          <div className="flex items-start justify-between gap-3">
            <div className="space-y-1.5">
              <p className="font-semibold text-ink">
                批量{BULK_ACTION_LABELS[bulkResult.action]}部分完成：成功{' '}
                {bulkResult.succeeded_count} 条，失败 {bulkResult.failed_count} 条
              </p>
              <ul className="space-y-1 text-ink-secondary">
                {bulkResult.failed.map((item) => (
                  <li key={item.code} className="flex flex-wrap items-center gap-1.5">
                    <code className="rounded bg-card px-1.5 py-0.5 font-mono font-semibold text-ink">
                      /r/{item.code}
                    </code>
                    <span>{translateAPIError(item.message, undefined, item.error_code)}</span>
                  </li>
                ))}
              </ul>
            </div>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              aria-label="关闭批量结果提示"
              className="h-7 px-2 text-xs text-ink-secondary"
              onClick={() => setBulkResult(null)}
            >
              <X className="size-3.5" />
            </Button>
          </div>
        </div>
      )}

      {linksQuery.isError && (
        <ErrorAlert
          message={`加载短链失败：${getErrorMessage(linksQuery.error)}`}
          error={linksQuery.error}
          onRetry={() => void linksQuery.refetch()}
        />
      )}

      {linksQuery.isPending ? (
        <div className="space-y-3">
          <Skeleton className="h-[74px] w-full rounded-2xl" />
          <Skeleton className="h-[74px] w-full rounded-2xl" />
          <Skeleton className="h-[74px] w-full rounded-2xl" />
        </div>
      ) : linksQuery.isError && allLinks.length === 0 ? null : allLinks.length === 0 &&
        !hasActiveFilters ? (
        <EmptyState
          icon={trashed ? Trash2 : Link2}
          illustration={<CourierCat pose="empty" />}
          title={trashed ? '回收站为空' : '当前组织还没有短链'}
          description={
            trashed
              ? '软删除后的短链会在这里保留 30 天，期间可随时恢复，到期后由后台自动物理清理。'
              : writable
                ? '在上方粘贴长链接即可折叠生成短链，也可点击下方按钮创建并获取分享二维码。'
                : '组织成员创建短链后，你可以在这里浏览状态与访问统计。'
          }
          action={
            !trashed && writable && !quotaUnavailable ? (
              <Button
                variant="highlight"
                onClick={() => {
                  setEditingLink(null);
                  setFormOpen(true);
                }}
              >
                <Plus className="size-4" />
                创建第一条短链
              </Button>
            ) : undefined
          }
        />
      ) : allLinks.length === 0 ? (
        <EmptyState
          icon={Search}
          illustration={<CourierCat pose="shield" />}
          title="未找到匹配的短链"
          description={
            urlQuery
              ? `当前筛选条件下没有匹配「${urlQuery}」的短链。`
              : '当前状态筛选下没有符合条件的短链。'
          }
          action={
            <div className="flex flex-wrap items-center justify-center gap-2">
              {!trashed && analyticsEnabled && canDirectLookup && (
                <Button
                  size="sm"
                  variant="highlight"
                  onClick={() => void navigate(routes.linkStats(org.id, trimmedSearch))}
                >
                  直接查询短码 /r/{trimmedSearch}
                  <ArrowRight className="size-3.5" />
                </Button>
              )}
              <Button variant="outline" size="sm" onClick={handleClearFilters}>
                清空筛选
              </Button>
            </div>
          }
        />
      ) : (
        <div className="space-y-4">
          {writable && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border-[1.25px] border-ink/35 bg-paper-warm/60 px-3 py-2 text-xs">
              <div className="flex flex-wrap items-center gap-2.5">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-7 px-2.5 text-xs"
                  onClick={handleToggleSelectAllLoaded}
                >
                  {allSelectedLoaded ? '取消全选' : '全选已加载'}
                </Button>
                <span className="text-ink-secondary tabular-nums">
                  已选{' '}
                  <strong className="font-semibold text-ink">
                    {effectiveSelectedCodes.length}
                  </strong>{' '}
                  / {MAX_BULK_SELECTED} 条（已加载 {allLinks.length} 条）
                </span>
              </div>
              {effectiveSelectedCodes.length > 0 && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 px-2 text-xs text-ink-secondary"
                  onClick={() => setSelectedCodes([])}
                >
                  清空选择
                </Button>
              )}
            </div>
          )}

          <div
            ref={listContainerRef}
            className={cn('relative', view === 'rows' && 'ink-box overflow-hidden')}
            style={{ height: `${rowVirtualizer.getTotalSize()}px` }}
          >
            {rowVirtualizer.getVirtualItems().map((virtualRow) => {
              const link = allLinks[virtualRow.index];
              if (!link) return null;
              const isSelected = selectedCodeSet.has(link.code);
              return (
                <div
                  key={link.code}
                  data-index={virtualRow.index}
                  ref={rowVirtualizer.measureElement}
                  className={view === 'cards' ? 'pb-2.5' : undefined}
                  style={{
                    position: 'absolute',
                    top: 0,
                    left: 0,
                    width: '100%',
                    transform: `translateY(${virtualRow.start - rowVirtualizer.options.scrollMargin}px)`,
                  }}
                >
                  <LinkCard
                    orgId={org.id}
                    link={link}
                    publicBaseUrl={publicBaseUrl}
                    analyticsEnabled={analyticsEnabled}
                    view={view}
                    writable={writable}
                    trashed={trashed}
                    selectable={writable}
                    selected={isSelected}
                    selectionDisabled={
                      !isSelected && effectiveSelectedCodes.length >= MAX_BULK_SELECTED
                    }
                    onToggleSelect={handleToggleSelectCode}
                    mutating={mutatingCode === link.code}
                    focused={focusedCode === link.code}
                    selectedTagIds={selectedTagIds}
                    onTagClick={handleToggleTagFilter}
                    onEdit={(item) => {
                      setQuickDialogUrl('');
                      setEditingLink(item);
                      setFormOpen(true);
                    }}
                    onShowQRCode={(item) => setQrLink(item)}
                    onToggleDisable={(item) => void handleToggleDisable(item)}
                    onDelete={(item) => void handleSoftDelete(item)}
                    onRestore={(item) => void handleRestore(item)}
                    onPermanentDelete={(item) => setPurgingLink(item)}
                    onPrefetch={prefetchDetail}
                  />
                </div>
              );
            })}
          </div>

          {writable && effectiveSelectedCodes.length > 0 && (
            <div
              role="region"
              aria-label="批量操作栏"
              className="sticky bottom-3 z-20 flex flex-wrap items-center justify-between gap-2 rounded-2xl border-[1.5px] border-ink bg-card px-4 py-2.5 shadow-[4px_4px_0_0_var(--color-ink)]"
            >
              <div className="flex items-center gap-2 text-xs font-medium text-ink">
                <span className="rounded-full bg-hl-yellow px-2 py-0.5 font-bold tabular-nums">
                  已选 {effectiveSelectedCodes.length} 条
                </span>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 px-2 text-xs text-ink-secondary"
                  disabled={bulkLinkAction.isPending}
                  onClick={() => setSelectedCodes([])}
                >
                  清空选择
                </Button>
              </div>

              <div className="flex flex-wrap items-center gap-1.5">
                {!trashed ? (
                  <>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-8 text-xs"
                      disabled={bulkLinkAction.isPending}
                      onClick={() => void executeBulkAction('enable', effectiveSelectedCodes)}
                    >
                      <CheckCircle2 className="size-3.5" />
                      启用
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-8 text-xs"
                      disabled={bulkLinkAction.isPending}
                      onClick={() => void executeBulkAction('disable', effectiveSelectedCodes)}
                    >
                      <Ban className="size-3.5" />
                      停用
                    </Button>
                    {orgTags.length > 0 && (
                      <>
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              className="h-8 text-xs"
                              disabled={bulkLinkAction.isPending}
                            >
                              <TagIcon className="size-3.5" />
                              加标签
                              <ChevronDown className="size-3.5" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent
                            align="end"
                            className="max-h-60 w-48 overflow-y-auto"
                          >
                            <DropdownMenuLabel>选择要添加的标签</DropdownMenuLabel>
                            <DropdownMenuSeparator />
                            {orgTags.map((tag) => (
                              <DropdownMenuItem
                                key={tag.id}
                                onSelect={() =>
                                  void executeBulkAction('add_tags', effectiveSelectedCodes, [
                                    tag.id,
                                  ])
                                }
                              >
                                {tag.name}
                              </DropdownMenuItem>
                            ))}
                          </DropdownMenuContent>
                        </DropdownMenu>

                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              className="h-8 text-xs"
                              disabled={bulkLinkAction.isPending}
                            >
                              <TagIcon className="size-3.5" />
                              删标签
                              <ChevronDown className="size-3.5" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent
                            align="end"
                            className="max-h-60 w-48 overflow-y-auto"
                          >
                            <DropdownMenuLabel>选择要移除的标签</DropdownMenuLabel>
                            <DropdownMenuSeparator />
                            {orgTags.map((tag) => (
                              <DropdownMenuItem
                                key={tag.id}
                                onSelect={() =>
                                  void executeBulkAction('remove_tags', effectiveSelectedCodes, [
                                    tag.id,
                                  ])
                                }
                              >
                                {tag.name}
                              </DropdownMenuItem>
                            ))}
                          </DropdownMenuContent>
                        </DropdownMenu>
                      </>
                    )}
                    <Button
                      type="button"
                      variant="destructiveOutline"
                      size="sm"
                      className="h-8 text-xs"
                      disabled={bulkLinkAction.isPending}
                      onClick={() => void executeBulkAction('delete', effectiveSelectedCodes)}
                    >
                      <Trash2 className="size-3.5" />
                      移入回收站
                    </Button>
                  </>
                ) : (
                  <>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-8 text-xs"
                      disabled={bulkLinkAction.isPending}
                      onClick={() => void executeBulkAction('restore', effectiveSelectedCodes)}
                    >
                      <RotateCcw className="size-3.5" />
                      恢复
                    </Button>
                    <Button
                      type="button"
                      variant="destructive"
                      size="sm"
                      className="h-8 text-xs"
                      disabled={bulkLinkAction.isPending}
                      onClick={() => setBulkPurging(true)}
                    >
                      <Trash2 className="size-3.5" />
                      彻底删除
                    </Button>
                  </>
                )}
              </div>
            </div>
          )}

          {linksQuery.hasNextPage && (
            <div className="flex justify-center pt-1">
              <Button
                variant="outline"
                size="sm"
                disabled={linksQuery.isFetchingNextPage}
                onClick={() => void linksQuery.fetchNextPage()}
              >
                {linksQuery.isFetchingNextPage ? '加载更多…' : '加载更多短链'}
              </Button>
            </div>
          )}
        </div>
      )}

      <LinkFormDialog
        orgId={org.id}
        open={formOpen}
        onOpenChange={(nextOpen) => {
          setFormOpen(nextOpen);
          if (!nextOpen) setQuickDialogUrl('');
        }}
        editingLink={editingLink}
        initialUrl={editingLink ? undefined : quickDialogUrl || undefined}
      />

      <TagManagerDialog
        orgId={org.id}
        open={tagManagerOpen}
        onOpenChange={setTagManagerOpen}
        writable={writable}
        onTagDeleted={(deletedId) => {
          if (selectedTagIds.includes(deletedId)) {
            updateQueryParams({ tags: selectedTagIds.filter((id) => id !== deletedId) });
          }
        }}
      />

      {qrLink && (
        <QRCodeDialog
          open
          onOpenChange={(open) => {
            if (!open) setQrLink(null);
          }}
          code={qrLink.code}
          shortUrl={buildShortUrl(qrLink.code, publicBaseUrl)}
          targetUrl={qrLink.url}
        />
      )}

      {/* 移动端筛选抽屉 */}
      <Sheet open={mobileFiltersOpen} onOpenChange={setMobileFiltersOpen}>
        <SheetContent side="right" className="max-w-sm">
          <SheetHeader>
            <SheetTitle>筛选与排序</SheetTitle>
            <SheetDescription>按状态、标签与排序条件筛选组织短链</SheetDescription>
          </SheetHeader>
          <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
            {!trashed && (
              <div className="space-y-2">
                <p className="text-xs font-semibold text-ink-secondary">短链状态</p>
                <div className="flex flex-wrap gap-1.5">
                  {STATUS_TABS.map((tab) => {
                    const active = statusFilter === tab.value;
                    return (
                      <button
                        key={tab.value || 'all'}
                        type="button"
                        aria-pressed={active}
                        onClick={() => updateQueryParams({ status: tab.value })}
                        className={cn(
                          'rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors cursor-pointer',
                          active
                            ? 'border-ink bg-hl-yellow font-bold text-ink'
                            : 'border-border-soft bg-card text-ink-secondary hover:text-ink',
                        )}
                      >
                        {tab.label}
                      </button>
                    );
                  })}
                </div>
              </div>
            )}

            {!trashed && (
              <div className="space-y-2">
                <p className="text-xs font-semibold text-ink-secondary">排序方式</p>
                <Select
                  value={effectiveSort}
                  onValueChange={(next) => updateQueryParams({ sort: next as LinkSort })}
                >
                  <SelectTrigger className="w-full" aria-label="移动端排序方式">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="id">按最新创建</SelectItem>
                    {analyticsEnabled && <SelectItem value="clicks">按累计点击</SelectItem>}
                    {analyticsEnabled && <SelectItem value="clicks_today">按今日点击</SelectItem>}
                  </SelectContent>
                </Select>
              </div>
            )}

            {!trashed && (orgTags.length > 0 || writable) && (
              <div className="space-y-2">
                <div className="flex items-center justify-between">
                  <p className="text-xs font-semibold text-ink-secondary">标签筛选</p>
                  {writable && (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-7 px-2 text-xs"
                      onClick={() => {
                        setMobileFiltersOpen(false);
                        setTagManagerOpen(true);
                      }}
                    >
                      管理标签
                    </Button>
                  )}
                </div>
                {orgTags.length > 0 ? (
                  <div className="flex flex-wrap gap-1.5">
                    {orgTags.map((tag) => (
                      <TagBadge
                        key={tag.id}
                        tag={tag}
                        active={selectedTagIds.includes(tag.id)}
                        onClick={() => handleToggleTagFilter(tag.id)}
                      />
                    ))}
                  </div>
                ) : (
                  <p className="text-xs text-muted-foreground">暂无标签</p>
                )}
              </div>
            )}

            {hasActiveFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="w-full"
                onClick={() => {
                  handleClearFilters();
                  setMobileFiltersOpen(false);
                }}
              >
                重置筛选条件
              </Button>
            )}
          </div>
        </SheetContent>
      </Sheet>

      {/* 键盘快捷键帮助弹窗 */}
      <Dialog open={shortcutHelpOpen} onOpenChange={setShortcutHelpOpen}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>键盘快捷键</DialogTitle>
            <DialogDescription>在非输入状态下使用以下快捷键快速操作短链</DialogDescription>
          </DialogHeader>
          <div className="divide-y divide-border-soft text-xs">
            {[
              { key: 'C', desc: '创建新短链' },
              { key: '/', desc: '聚焦搜索框' },
              { key: 'Ctrl/Cmd + V', desc: '页面空白处粘贴链接自动填入' },
              { key: 'J / K / ↑ / ↓', desc: '上下移动列表选中焦点' },
              { key: 'Enter', desc: '打开当前选中短链统计详情' },
              { key: 'E', desc: '编辑当前选中短链' },
              { key: 'Q', desc: '查看当前选中短链二维码' },
              { key: 'Esc', desc: '取消焦点或关闭弹窗' },
            ].map((item) => (
              <div key={item.key} className="flex items-center justify-between py-2">
                <span className="text-ink-secondary">{item.desc}</span>
                <kbd className="rounded border border-ink/30 bg-paper-warm px-2 py-0.5 font-mono text-xs font-semibold text-ink">
                  {item.key}
                </kbd>
              </div>
            ))}
          </div>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={purgingLink !== null}
        onOpenChange={(open) => {
          if (!open) setPurgingLink(null);
        }}
        title={`彻底删除短链 /r/${purgingLink?.code ?? ''}？`}
        description="彻底删除后将永久销毁主记录并异步清除历史统计数据，无法恢复。"
        confirmLabel="确认彻底删除"
        pending={permanentDeleteLink.isPending}
        onConfirm={handleConfirmPermanentDelete}
      />

      <ConfirmDialog
        open={bulkPurging}
        onOpenChange={(open) => {
          if (!open) setBulkPurging(false);
        }}
        title={`彻底删除选中的 ${effectiveSelectedCodes.length} 条短链？`}
        description="彻底删除后将永久销毁主记录并异步清除历史统计数据，无法恢复。"
        confirmLabel="确认彻底删除"
        pending={bulkLinkAction.isPending}
        onConfirm={async () => {
          await executeBulkAction('permanent_delete', effectiveSelectedCodes);
          setBulkPurging(false);
        }}
      />

      <BulkImportDialog orgId={org.id} open={bulkImportOpen} onOpenChange={setBulkImportOpen} />
    </div>
  );
}
