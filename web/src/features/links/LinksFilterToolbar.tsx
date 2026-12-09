import { type RefObject, useMemo } from 'react';
import {
  ArrowRight,
  Check,
  ChevronDown,
  Globe,
  LayoutList,
  RotateCcw,
  Rows3,
  Search,
  SlidersHorizontal,
  Tag as TagIcon,
  X,
} from 'lucide-react';
import { useNavigate } from 'react-router';
import { routes } from '@/app/routes';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Button } from '@/components/ui/button';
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
import type { CustomDomain } from '@/features/domains/api';
import { cn } from '@/lib/cn';
import { MAX_TAG_FILTER_IDS } from '@/lib/constants';
import type { LinkSort, LinkStatusFilter, Tag, TagMatchMode } from './api';
import type { LinksViewMode } from './LinkCard';
import { TagBadge } from './TagBadge';
import { type LinksQueryUpdates, STATUS_TABS } from './useLinksQueryParams';

interface LinksFilterToolbarProps {
  orgId: number;
  searchInputRef: RefObject<HTMLInputElement | null>;
  trashed: boolean;
  writable: boolean;
  analyticsEnabled: boolean;
  orgTags: Tag[];
  orgDomains?: CustomDomain[];
  domainId?: number;
  statusFilter: LinkStatusFilter;
  effectiveSort: LinkSort;
  search: string;
  trimmedSearch: string;
  searchTooLong: boolean;
  canDirectLookup: boolean;
  hasActiveFilters: boolean;
  selectedTagIds: number[];
  tagMode: TagMatchMode;
  view: LinksViewMode;
  searchParamsString: string;
  mobileFiltersOpen: boolean;
  onMobileFiltersOpenChange: (open: boolean) => void;
  onUpdateQueryParams: (updates: LinksQueryUpdates) => void;
  onSearchChange: (nextValue: string) => void;
  onSearchCommitNow: () => void;
  onSearchClear: () => void;
  onClearFilters: () => void;
  onToggleTagFilter: (tagId: number) => void;
  onChangeView: (nextView: LinksViewMode) => void;
  onOpenTagManager: () => void;
}

function renderSortOptions(analyticsEnabled: boolean) {
  return (
    <>
      <SelectItem value="id">按最新创建</SelectItem>
      {analyticsEnabled && <SelectItem value="clicks">按累计点击</SelectItem>}
      {analyticsEnabled && <SelectItem value="clicks_today">按今日点击</SelectItem>}
      {analyticsEnabled && <SelectItem value="unique_visitors">按访客数</SelectItem>}
    </>
  );
}

function renderDomainFilterOptions(orgDomains: CustomDomain[]) {
  return (
    <>
      <SelectItem value="all">全部域名</SelectItem>
      <SelectItem value="0">平台默认域名</SelectItem>
      {orgDomains.map((dom) => (
        <SelectItem key={dom.id} value={String(dom.id)}>
          {dom.host}
        </SelectItem>
      ))}
    </>
  );
}

export function LinksFilterToolbar({
  orgId,
  searchInputRef,
  trashed,
  writable,
  analyticsEnabled,
  orgTags,
  orgDomains = [],
  domainId,
  statusFilter,
  effectiveSort,
  search,
  trimmedSearch,
  searchTooLong,
  canDirectLookup,
  hasActiveFilters,
  selectedTagIds,
  tagMode,
  view,
  searchParamsString,
  mobileFiltersOpen,
  onMobileFiltersOpenChange,
  onUpdateQueryParams,
  onSearchChange,
  onSearchCommitNow,
  onSearchClear,
  onClearFilters,
  onToggleTagFilter,
  onChangeView,
  onOpenTagManager,
}: LinksFilterToolbarProps) {
  const navigate = useNavigate();

  const tagMap = useMemo(() => new Map(orgTags.map((t) => [t.id, t])), [orgTags]);
  const domainSelectValue = domainId === undefined ? 'all' : String(domainId);
  const mobileFilterCount =
    (!trashed && statusFilter !== '' ? 1 : 0) +
    (!trashed ? selectedTagIds.length : 0) +
    (!trashed && effectiveSort !== 'id' ? 1 : 0) +
    (domainId !== undefined ? 1 : 0);

  return (
    <>
      {/* 工具栏：状态筛选（桌面端）+ 搜索 + 标签/排序/视图（桌面端）+ 移动端筛选抽屉 */}
      <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
        {!trashed && (
          <div className="hidden flex-wrap items-center gap-1.5 sm:flex">
            <div role="group" aria-label="状态筛选" className="flex flex-wrap items-center gap-1">
              {STATUS_TABS.map((tab) => {
                const active = statusFilter === tab.value;
                return (
                  <button
                    key={tab.value || 'all'}
                    type="button"
                    aria-pressed={active}
                    onClick={() => onUpdateQueryParams({ status: tab.value })}
                    className={cn(
                      'cursor-pointer rounded-lg px-2.5 py-1.5 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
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
            {hasActiveFilters && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={onClearFilters}
                className="h-7 px-2 text-xs text-ink-secondary hover:text-ink"
              >
                <RotateCcw className="size-3" />
                重置筛选
              </Button>
            )}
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
              onChange={(e) => onSearchChange(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  onSearchCommitNow();
                }
              }}
            />
            {search && (
              <button
                type="button"
                aria-label="清空搜索"
                onClick={onSearchClear}
                className="absolute right-1.5 top-1/2 inline-flex size-7 -translate-y-1/2 cursor-pointer items-center justify-center rounded-md text-ink-secondary hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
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
              onClick={() => onMobileFiltersOpenChange(true)}
              className="shrink-0 sm:hidden"
            >
              <SlidersHorizontal className="size-3.5" />
              筛选
              {mobileFilterCount > 0 && (
                <span className="rounded-full bg-hl-yellow px-1.5 text-xs font-bold tabular-nums text-ink">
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
                            onToggleTagFilter(tag.id);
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
                      <DropdownMenuItem onSelect={onOpenTagManager}>
                        <TagIcon className="size-3.5 text-ink-secondary" />
                        管理标签…
                      </DropdownMenuItem>
                    </>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )}

          {orgDomains.length > 0 && (
            <div className="hidden sm:block">
              <Select
                name="domain_id"
                value={domainSelectValue}
                onValueChange={(next) =>
                  onUpdateQueryParams({ domainId: next === 'all' ? null : Number(next) })
                }
              >
                <SelectTrigger id="links-domain-filter" aria-label="按域名筛选">
                  <Globe className="size-3.5 text-ink-secondary" />
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>{renderDomainFilterOptions(orgDomains)}</SelectContent>
              </Select>
            </div>
          )}

          {!trashed && (
            <div className="hidden sm:block">
              <Select
                name="sort"
                value={effectiveSort}
                onValueChange={(next) => onUpdateQueryParams({ sort: next as LinkSort })}
              >
                <SelectTrigger id="links-sort" aria-label="排序方式">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>{renderSortOptions(analyticsEnabled)}</SelectContent>
              </Select>
            </div>
          )}

          <SegmentedControl<LinksViewMode>
            ariaLabel="切换列表视图"
            value={view}
            onChange={onChangeView}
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
              <TagBadge key={tag.id} tag={tag} active onClick={() => onToggleTagFilter(tag.id)} />
            );
          })}
          {selectedTagIds.length >= 2 && (
            <SegmentedControl<TagMatchMode>
              ariaLabel="多标签匹配方式"
              size="sm"
              value={tagMode}
              onChange={(next) => onUpdateQueryParams({ tagMode: next })}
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
            onClick={() => onUpdateQueryParams({ tags: [], tagMode: 'all' })}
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
              void navigate(
                routes.linkStats(
                  orgId,
                  trimmedSearch,
                  domainId !== undefined ? { domainId } : undefined,
                ),
                {
                  state: { from: `${routes.orgLinks(orgId)}?${searchParamsString}` },
                },
              )
            }
          >
            直达 /r/{trimmedSearch}
            <ArrowRight className="size-3.5" />
          </Button>
        </div>
      )}

      {searchTooLong && <ErrorAlert compact message="搜索关键词过长，请精简后再试" />}

      {/* 移动端筛选抽屉 */}
      <Sheet open={mobileFiltersOpen} onOpenChange={onMobileFiltersOpenChange}>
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
                        onClick={() => onUpdateQueryParams({ status: tab.value })}
                        className={cn(
                          'cursor-pointer rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors',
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

            {orgDomains.length > 0 && (
              <div className="space-y-2">
                <p className="text-xs font-semibold text-ink-secondary">短链域名</p>
                <Select
                  value={domainSelectValue}
                  onValueChange={(next) =>
                    onUpdateQueryParams({ domainId: next === 'all' ? null : Number(next) })
                  }
                >
                  <SelectTrigger className="w-full" aria-label="移动端按域名筛选">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>{renderDomainFilterOptions(orgDomains)}</SelectContent>
                </Select>
              </div>
            )}

            {!trashed && (
              <div className="space-y-2">
                <p className="text-xs font-semibold text-ink-secondary">排序方式</p>
                <Select
                  value={effectiveSort}
                  onValueChange={(next) => onUpdateQueryParams({ sort: next as LinkSort })}
                >
                  <SelectTrigger className="w-full" aria-label="移动端排序方式">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>{renderSortOptions(analyticsEnabled)}</SelectContent>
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
                        onMobileFiltersOpenChange(false);
                        onOpenTagManager();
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
                        onClick={() => onToggleTagFilter(tag.id)}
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
                  onClearFilters();
                  onMobileFiltersOpenChange(false);
                }}
              >
                重置筛选条件
              </Button>
            )}
          </div>
        </SheetContent>
      </Sheet>
    </>
  );
}
