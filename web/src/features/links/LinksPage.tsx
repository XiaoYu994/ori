import { useCallback, useMemo, useRef, useState } from 'react';
import { useWindowVirtualizer } from '@tanstack/react-virtual';
import {
  ArrowRight,
  Download,
  Eye,
  Link2,
  ListChecks,
  MoreHorizontal,
  Plus,
  RefreshCw,
  Search,
  Tag as TagIcon,
  Trash2,
  Upload,
} from 'lucide-react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { QRCodeDialog } from '@/components/QRCodeDialog';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useAnalyticsEnabled, useDomainsEnabled, usePublicBaseUrl } from '@/features/auth/api';
import { canReadAuditLogs, canWriteLinks } from '@/features/auth/permissions';
import { useDomains } from '@/features/domains/api';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { buildShortUrl, formatShortLabel } from '@/lib/short-url';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type AdminLink,
  exportLinksCSV,
  linkCompositeKey,
  useDeleteLink,
  useInfiniteLinks,
  usePermanentDeleteLink,
  usePrefetchLinkDetail,
  useRestoreLink,
  useTags,
  useUpdateLink,
} from './api';
import { BulkActionBar, BulkPartialFailureBanner } from './BulkActionBar';
import { BulkImportDialog } from './BulkImportDialog';
import { LinkCard } from './LinkCard';
import { LinkFormDialog } from './LinkFormDialog';
import { LinksFilterToolbar } from './LinksFilterToolbar';
import { QuickShortenBar, type QuickShortenBarHandle } from './QuickShortenBar';
import { TagManagerDialog } from './TagManagerDialog';
import { MAX_BULK_SELECTED, useLinksBulkSelection } from './useLinksBulkSelection';
import { useLinksGlobalShortcuts } from './useLinksGlobalShortcuts';
import { useLinksQueryParams } from './useLinksQueryParams';
import { useListScrollMargin } from './useListScrollMargin';

function TrashedNoticeBanner() {
  return (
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
  );
}

export function LinksPage() {
  const { org } = useCurrentOrg();
  const navigate = useNavigate();
  const searchInputRef = useRef<HTMLInputElement>(null);
  const quickShortenRef = useRef<QuickShortenBarHandle>(null);

  const publicBaseUrl = usePublicBaseUrl();
  const analyticsEnabled = useAnalyticsEnabled();
  const domainsEnabled = useDomainsEnabled();
  const writable = canWriteLinks(org.role);
  const auditAllowed = canReadAuditLogs(org.role);
  const quotaUnavailable = org.link_quota === 0 || org.link_usage >= org.link_quota;

  useDocumentTitle(`短链管理 · ${org.name}`);

  const query = useLinksQueryParams(analyticsEnabled);

  // 弹窗与行级操作状态
  const [formOpen, setFormOpen] = useState(false);
  const [bulkImportOpen, setBulkImportOpen] = useState(false);
  const [exporting, setExporting] = useState(false);
  const [quickDialogUrl, setQuickDialogUrl] = useState('');
  const [tagManagerOpen, setTagManagerOpen] = useState(false);
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);
  const [editingLink, setEditingLink] = useState<AdminLink | null>(null);
  const [qrLink, setQrLink] = useState<AdminLink | null>(null);
  const [purgingLink, setPurgingLink] = useState<AdminLink | null>(null);
  const [mutatingKey, setMutatingKey] = useState<string | null>(null);

  const tagsQuery = useTags(org.id);
  const domainsQuery = useDomains(org.id, domainsEnabled);
  const orgTags = useMemo(() => tagsQuery.data ?? [], [tagsQuery.data]);
  const orgDomains = useMemo(() => domainsQuery.data ?? [], [domainsQuery.data]);
  const verifiedDomains = useMemo(
    () => orgDomains.filter((d) => d.status === 'verified'),
    [orgDomains],
  );
  const linksQuery = useInfiniteLinks(
    org.id,
    query.effectiveSort,
    query.statusFilter,
    query.urlQuery,
    query.trashed,
    query.selectedTagIds,
    query.tagMode,
    query.domainId,
  );
  const prefetchDetail = usePrefetchLinkDetail(org.id);
  const updateLink = useUpdateLink(org.id);
  const deleteLink = useDeleteLink(org.id);
  const restoreLink = useRestoreLink(org.id);
  const permanentDeleteLink = usePermanentDeleteLink(org.id);

  const allLinks = useMemo(() => {
    const pages = linksQuery.data?.pages;
    if (!pages) return [];
    const seen = new Set<string>();
    const deduped: AdminLink[] = [];
    for (const page of pages) {
      for (const item of page.items) {
        const key = linkCompositeKey(item.code, item.domain_id);
        if (seen.has(key)) continue;
        seen.add(key);
        deduped.push(item);
      }
    }
    return deduped;
  }, [linksQuery.data]);

  const duplicateCodeSet = useMemo(() => {
    const counts = new Map<string, number>();
    for (const item of allLinks) {
      counts.set(item.code, (counts.get(item.code) ?? 0) + 1);
    }
    const dups = new Set<string>();
    for (const [code, cnt] of counts) {
      if (cnt > 1) dups.add(code);
    }
    return dups;
  }, [allLinks]);

  // 启用自定义域名或显式筛选默认域时，为平台默认域短链统一传 domain_id=0，避免未加载页同名冲突触发 409。
  function effectiveDomainIdFor(item: AdminLink): number | undefined {
    if (item.domain_id !== undefined) return item.domain_id;
    if (domainsEnabled || query.domainId === 0 || duplicateCodeSet.has(item.code)) return 0;
    return undefined;
  }

  const selectionScopeKey = `${org.id}|${query.trashed ? '1' : '0'}|${query.statusFilter}|${query.urlQuery}|${query.selectedTagIdsParam}|${query.tagMode}|${query.domainId ?? 'all'}`;
  const bulk = useLinksBulkSelection({
    orgId: org.id,
    scopeKey: selectionScopeKey,
    writable,
    domainId: query.domainId,
    allLinks,
  });

  const listContainerRef = useRef<HTMLDivElement>(null);
  const listScrollMargin = useListScrollMargin(listContainerRef, [
    allLinks.length,
    query.view,
    query.trashed,
    writable,
    query.hasActiveFilters,
    bulk.bulkResult,
  ]);

  const rowVirtualizer = useWindowVirtualizer({
    count: allLinks.length,
    estimateSize: () => (query.view === 'rows' ? 68 : 126),
    overscan: 6,
    scrollMargin: listScrollMargin,
    initialRect: { width: 1024, height: 800 },
    // 键中包含活跃/回收站、卡片/行视图态与域名区分键，避免多域名同短码或视图切换时复用旧高度缓存。
    getItemKey: (index) => {
      const item = allLinks[index];
      return item
        ? `${query.trashed ? 't' : 'a'}:${query.view}:${linkCompositeKey(item.code, item.domain_id)}`
        : index;
    },
    measureElement: (el, _entry, instance) => {
      const height = el.getBoundingClientRect().height;
      if (height > 0) return height;
      const idx = Number(el.getAttribute('data-index'));
      return instance.options.estimateSize(Number.isNaN(idx) ? 0 : idx);
    },
  });

  const anyModalOpen =
    formOpen ||
    bulkImportOpen ||
    bulk.bulkPurging ||
    tagManagerOpen ||
    mobileFiltersOpen ||
    purgingLink !== null ||
    qrLink !== null;

  const handleFocusSearch = useCallback(() => {
    searchInputRef.current?.focus();
  }, []);

  const handleDesktopPasteUrl = useCallback((url: string) => {
    quickShortenRef.current?.fillUrl(url);
    toast.info('已识别剪贴板网址，按 Enter 立即生成');
  }, []);

  const handleMobilePasteUrl = useCallback((url: string) => {
    setQuickDialogUrl(url);
    setEditingLink(null);
    setFormOpen(true);
  }, []);

  useLinksGlobalShortcuts({
    anyModalOpen,
    inSelectionMode: bulk.inSelectionMode,
    writable,
    trashed: query.trashed,
    quotaUnavailable,
    onExitSelectionMode: bulk.handleExitSelectionMode,
    onFocusSearch: handleFocusSearch,
    onDesktopPasteUrl: handleDesktopPasteUrl,
    onMobilePasteUrl: handleMobilePasteUrl,
  });

  async function handleToggleDisable(link: AdminLink) {
    const nextDisabled = link.status !== 'disabled';
    const domainId = effectiveDomainIdFor(link);
    const label = formatShortLabel(link.code, undefined, link.domain_host);
    setMutatingKey(linkCompositeKey(link.code, link.domain_id));
    try {
      await updateLink.mutateAsync({
        code: link.code,
        domainId,
        payload: {
          disabled: nextDisabled,
          ...(typeof link.version === 'number' && link.version > 0
            ? { expected_version: link.version }
            : {}),
        },
      });
      toast.success(nextDisabled ? `已停用 ${label}` : `已启用 ${label}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingKey(null);
    }
  }

  async function handleSoftDelete(link: AdminLink) {
    const domainId = effectiveDomainIdFor(link);
    const label = formatShortLabel(link.code, undefined, link.domain_host);
    setMutatingKey(linkCompositeKey(link.code, link.domain_id));
    try {
      await deleteLink.mutateAsync({ code: link.code, domainId });
      toast.success(`已移入回收站 ${label}`, {
        action: {
          label: '撤销',
          onClick: () => void handleRestore(link),
        },
      });
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingKey(null);
    }
  }

  async function handleRestore(link: AdminLink) {
    const domainId = effectiveDomainIdFor(link);
    const label = formatShortLabel(link.code, undefined, link.domain_host);
    setMutatingKey(linkCompositeKey(link.code, link.domain_id));
    try {
      await restoreLink.mutateAsync({ code: link.code, domainId });
      toast.success(`已恢复短链 ${label}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setMutatingKey(null);
    }
  }

  async function handleConfirmPermanentDelete() {
    if (!purgingLink) return;
    const domainId = effectiveDomainIdFor(purgingLink);
    const label = formatShortLabel(purgingLink.code, undefined, purgingLink.domain_host);
    try {
      await permanentDeleteLink.mutateAsync({ code: purgingLink.code, domainId });
      toast.success(`已彻底删除 ${label}`);
      setPurgingLink(null);
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  async function handleExportCSV() {
    setExporting(true);
    try {
      await exportLinksCSV(org.id, {
        status: query.trashed ? undefined : query.statusFilter || undefined,
        q: query.urlQuery || undefined,
        trashed: query.trashed,
        tagIds: query.selectedTagIds,
        tagMode: query.tagMode,
        domainId: query.domainId,
      });
      toast.success('短链 CSV 导出已开始下载');
    } catch (err) {
      toast.error(`导出失败：${getErrorMessage(err)}`);
    } finally {
      setExporting(false);
    }
  }

  const createBtn =
    writable && !query.trashed ? (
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
              value={query.trashed ? 'trashed' : 'active'}
              onChange={(next) => query.updateQueryParams({ trashed: next === 'trashed' })}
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

            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  aria-label="更多操作"
                  className={cn('px-2.5', bulk.inSelectionMode && 'border-ink bg-hl-yellow/45')}
                >
                  <MoreHorizontal className="size-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="w-48">
                {writable && allLinks.length > 0 && (
                  <DropdownMenuItem
                    onSelect={() => {
                      if (bulk.inSelectionMode) {
                        bulk.handleExitSelectionMode();
                      } else {
                        bulk.handleEnterSelectionMode();
                      }
                    }}
                  >
                    <ListChecks className="size-4 text-ink-secondary" />
                    {bulk.inSelectionMode ? '退出批量选择' : '批量选择'}
                  </DropdownMenuItem>
                )}

                {writable && !query.trashed && (
                  <DropdownMenuItem
                    disabled={quotaUnavailable}
                    onSelect={() => setBulkImportOpen(true)}
                  >
                    <Upload className="size-4 text-ink-secondary" />
                    批量导入 CSV…
                  </DropdownMenuItem>
                )}

                <DropdownMenuItem
                  disabled={exporting || query.searchTooLong}
                  onSelect={() => void handleExportCSV()}
                >
                  <Download className="size-4 text-ink-secondary" />
                  {exporting ? '导出中…' : '导出 CSV'}
                </DropdownMenuItem>

                {writable && !query.trashed && (
                  <>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem onSelect={() => setTagManagerOpen(true)}>
                      <TagIcon className="size-4 text-ink-secondary" />
                      管理标签…
                    </DropdownMenuItem>
                  </>
                )}

                <DropdownMenuSeparator />
                <DropdownMenuItem
                  disabled={linksQuery.isFetching}
                  onSelect={() => void linksQuery.refetch()}
                >
                  <RefreshCw
                    className={cn(
                      'size-4 text-ink-secondary',
                      linksQuery.isFetching && 'animate-spin',
                    )}
                  />
                  刷新列表
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>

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
      {writable && !query.trashed && (
        <QuickShortenBar
          key={org.id}
          ref={quickShortenRef}
          orgId={org.id}
          publicBaseUrl={publicBaseUrl}
          verifiedDomains={verifiedDomains}
          quotaUnavailable={quotaUnavailable}
          onShowQRCode={setQrLink}
        />
      )}

      {/* 回收站提示横幅：契合 Ori 邮局退件暂存风格 */}
      {query.trashed && <TrashedNoticeBanner />}

      <LinksFilterToolbar
        orgId={org.id}
        searchInputRef={searchInputRef}
        trashed={query.trashed}
        writable={writable}
        analyticsEnabled={analyticsEnabled}
        orgTags={orgTags}
        orgDomains={orgDomains}
        domainId={query.domainId}
        statusFilter={query.statusFilter}
        effectiveSort={query.effectiveSort}
        search={query.search}
        trimmedSearch={query.trimmedSearch}
        searchTooLong={query.searchTooLong}
        canDirectLookup={query.canDirectLookup}
        hasActiveFilters={query.hasActiveFilters}
        selectedTagIds={query.selectedTagIds}
        tagMode={query.tagMode}
        view={query.view}
        searchParamsString={query.searchParams.toString()}
        mobileFiltersOpen={mobileFiltersOpen}
        onMobileFiltersOpenChange={setMobileFiltersOpen}
        onUpdateQueryParams={query.updateQueryParams}
        onSearchChange={query.handleSearchChange}
        onSearchCommitNow={query.handleSearchCommitNow}
        onSearchClear={query.handleSearchClear}
        onClearFilters={query.handleClearFilters}
        onToggleTagFilter={query.handleToggleTagFilter}
        onChangeView={query.handleChangeView}
        onOpenTagManager={() => setTagManagerOpen(true)}
      />

      <BulkPartialFailureBanner bulkResult={bulk.bulkResult} onDismiss={bulk.dismissBulkResult} />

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
        !query.hasActiveFilters ? (
        <EmptyState
          icon={query.trashed ? Trash2 : Link2}
          illustration={<CourierCat pose="empty" />}
          title={query.trashed ? '回收站为空' : '当前组织还没有短链'}
          description={
            query.trashed ? (
              '软删除后的短链会在这里保留 30 天，期间可随时恢复，到期后由后台自动物理清理。'
            ) : writable ? (
              <>
                <span className="hidden sm:inline">
                  在上方粘贴长链接即可折叠生成短链，也可点击下方按钮创建并获取分享二维码。
                </span>
                <span className="sm:hidden">
                  点击下方按钮创建第一条短链，并获取可分享的二维码。
                </span>
              </>
            ) : (
              '组织成员创建短链后，你可以在这里浏览状态与访问统计。'
            )
          }
          action={
            !query.trashed && writable && !quotaUnavailable ? (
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
            query.urlQuery
              ? `当前筛选条件下没有匹配「${query.urlQuery}」的短链。`
              : '当前状态筛选下没有符合条件的短链。'
          }
          action={
            <div className="flex flex-wrap items-center justify-center gap-2">
              {!query.trashed && analyticsEnabled && query.canDirectLookup && (
                <Button
                  size="sm"
                  variant="highlight"
                  onClick={() =>
                    void navigate(
                      routes.linkStats(
                        org.id,
                        query.trimmedSearch,
                        query.domainId !== undefined ? { domainId: query.domainId } : undefined,
                      ),
                    )
                  }
                >
                  直接查询短码 /r/{query.trimmedSearch}
                  <ArrowRight className="size-3.5" />
                </Button>
              )}
              <Button variant="outline" size="sm" onClick={query.handleClearFilters}>
                清空筛选
              </Button>
            </div>
          }
        />
      ) : (
        <div className="space-y-4">
          <div
            ref={listContainerRef}
            className={cn('relative', query.view === 'rows' && 'ink-box overflow-hidden')}
            style={{ height: `${rowVirtualizer.getTotalSize()}px` }}
          >
            {rowVirtualizer.getVirtualItems().map((virtualRow) => {
              const link = allLinks[virtualRow.index];
              if (!link) return null;
              const compositeKey = linkCompositeKey(link.code, link.domain_id);
              const effDomainId = effectiveDomainIdFor(link);
              const isSelected = bulk.selectedKeySet.has(compositeKey);
              return (
                <div
                  key={`${query.trashed ? 't' : 'a'}:${query.view}:${compositeKey}`}
                  data-index={virtualRow.index}
                  ref={rowVirtualizer.measureElement}
                  className={query.view === 'cards' ? 'pb-2.5' : undefined}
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
                    effectiveDomainId={effDomainId}
                    publicBaseUrl={publicBaseUrl}
                    analyticsEnabled={analyticsEnabled}
                    auditAllowed={auditAllowed}
                    view={query.view}
                    writable={writable}
                    trashed={query.trashed}
                    selectable={writable}
                    selectionMode={bulk.inSelectionMode}
                    selected={isSelected}
                    selectionDisabled={
                      !isSelected && bulk.effectiveSelectedItems.length >= MAX_BULK_SELECTED
                    }
                    onToggleSelect={bulk.handleToggleSelectLink}
                    mutating={mutatingKey === compositeKey}
                    selectedTagIds={query.selectedTagIds}
                    onTagClick={query.handleToggleTagFilter}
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

          {writable && bulk.inSelectionMode && (
            <BulkActionBar
              trashed={query.trashed}
              orgTags={orgTags}
              selectedItems={bulk.effectiveSelectedItems}
              allSelectedLoaded={bulk.allSelectedLoaded}
              isPending={bulk.isPending}
              bulkPurging={bulk.bulkPurging}
              onBulkPurgingChange={bulk.setBulkPurging}
              onToggleSelectAll={bulk.handleToggleSelectAllLoaded}
              onExecuteBulkAction={bulk.executeBulkAction}
              onExitSelectionMode={bulk.handleExitSelectionMode}
            />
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
        effectiveDomainId={editingLink ? effectiveDomainIdFor(editingLink) : undefined}
        initialUrl={editingLink ? undefined : quickDialogUrl || undefined}
      />

      <TagManagerDialog
        orgId={org.id}
        open={tagManagerOpen}
        onOpenChange={setTagManagerOpen}
        writable={writable}
        onTagDeleted={(deletedId) => {
          if (query.selectedTagIds.includes(deletedId)) {
            query.updateQueryParams({
              tags: query.selectedTagIds.filter((id) => id !== deletedId),
            });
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
          shortUrl={buildShortUrl(qrLink.code, publicBaseUrl, qrLink.domain_host)}
          targetUrl={qrLink.url}
        />
      )}

      <ConfirmDialog
        open={purgingLink !== null}
        onOpenChange={(open) => {
          if (!open) setPurgingLink(null);
        }}
        title={`彻底删除短链 ${purgingLink ? formatShortLabel(purgingLink.code, undefined, purgingLink.domain_host) : ''}？`}
        description="彻底删除后将永久销毁主记录并异步清除历史统计数据，无法恢复。"
        confirmLabel="确认彻底删除"
        pending={permanentDeleteLink.isPending}
        onConfirm={handleConfirmPermanentDelete}
      />

      <BulkImportDialog
        orgId={org.id}
        open={bulkImportOpen}
        onOpenChange={setBulkImportOpen}
        knownTags={tagsQuery.isSuccess ? orgTags : undefined}
      />
    </div>
  );
}
