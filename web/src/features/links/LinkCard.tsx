import type { MouseEvent } from 'react';
import {
  BarChart3,
  Check,
  Clock,
  Copy,
  CornerDownRight,
  ExternalLink,
  Lock,
  MoreHorizontal,
  Pencil,
  Power,
  QrCode,
  RotateCcw,
  ScrollText,
  Trash2,
  TrendingUp,
  User,
} from 'lucide-react';
import { Link, useLocation, useNavigate } from 'react-router';
import { toast } from 'sonner';
import { routes } from '@/app/routes';
import { CopyButton } from '@/components/CopyButton';
import { ShortLinkLabel } from '@/components/ShortLinkLabel';
import { StampAvatar } from '@/components/StampAvatar';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { cn } from '@/lib/cn';
import {
  copyToClipboard,
  extractHost,
  formatCompactNumber,
  formatDateTime,
  formatNumber,
  formatRelativeTime,
} from '@/lib/format';
import { buildShortUrl } from '@/lib/short-url';
import type { AdminLink } from './api';
import { LinkStatusBadge } from './LinkStatusBadge';
import { TagBadge } from './TagBadge';

export type LinksViewMode = 'cards' | 'rows';

interface LinkCardProps {
  orgId: number;
  link: AdminLink;
  effectiveDomainId?: number;
  publicBaseUrl?: string;
  analyticsEnabled?: boolean;
  auditAllowed?: boolean;
  view: LinksViewMode;
  writable: boolean;
  trashed?: boolean;
  mutating?: boolean;
  selectable?: boolean;
  selectionMode?: boolean;
  selected?: boolean;
  selectionDisabled?: boolean;
  selectedTagIds?: number[];
  onToggleSelect?: (link: AdminLink, shiftKey?: boolean) => void;
  onTagClick?: (tagId: number) => void;
  onEdit: (link: AdminLink) => void;
  onShowQRCode: (link: AdminLink) => void;
  onToggleDisable: (link: AdminLink) => void;
  onDelete: (link: AdminLink) => void;
  onRestore?: (link: AdminLink) => void;
  onPermanentDelete?: (link: AdminLink) => void;
  onPrefetch?: (code: string, domainId?: number) => void;
}

export function LinkCard({
  orgId,
  link,
  effectiveDomainId = link.domain_id,
  publicBaseUrl,
  analyticsEnabled = true,
  auditAllowed = false,
  view,
  writable,
  trashed = false,
  mutating = false,
  selectable = false,
  selectionMode = false,
  selected = false,
  selectionDisabled = false,
  selectedTagIds = [],
  onToggleSelect,
  onTagClick,
  onEdit,
  onShowQRCode,
  onToggleDisable,
  onDelete,
  onRestore,
  onPermanentDelete,
  onPrefetch,
}: LinkCardProps) {
  const navigate = useNavigate();
  const location = useLocation();
  const fullShortUrl = buildShortUrl(link.code, publicBaseUrl, link.domain_host);
  const fromPath = location.pathname + location.search;
  const host = extractHost(link.url);
  const isBanned = link.status === 'banned';
  const isDisabled = link.status === 'disabled';
  const compact = view === 'rows';
  const canOpenDetail = !trashed && (analyticsEnabled || auditAllowed);
  const detailPath = routes.linkStats(orgId, link.code, {
    domainId: effectiveDomainId,
    tab: analyticsEnabled ? undefined : 'history',
  });
  const creatorLabel = link.created_by
    ? link.created_by.name || link.created_by.email || `#${link.created_by.id}`
    : null;

  async function handleMenuCopy() {
    const ok = await copyToClipboard(fullShortUrl);
    if (ok) toast.success(`已复制 ${fullShortUrl}`);
  }

  function handleCardClick(e: MouseEvent<HTMLDivElement>) {
    const target = e.target as HTMLElement | null;
    if (
      target?.closest(
        'a, button, input, textarea, select, [role="button"], [role="checkbox"], [role="menuitem"], [data-no-card-nav]',
      )
    ) {
      return;
    }
    if (typeof window.getSelection === 'function' && window.getSelection()?.toString().trim()) {
      return;
    }
    if (selectable && selectionMode) {
      if (!selectionDisabled || selected) {
        onToggleSelect?.(link, e.shiftKey);
      }
      return;
    }
    if (!canOpenDetail) return;
    void navigate(detailPath, { state: { from: fromPath } });
  }

  const stampAvatar = (
    <StampAvatar
      seed={host}
      label={isBanned ? '!' : host}
      size={compact ? 'sm' : 'md'}
      statusDot={
        selected || selectionMode || trashed
          ? undefined
          : isBanned
            ? 'banned'
            : link.status === 'active'
              ? 'active'
              : undefined
      }
      className={cn(
        trashed && 'opacity-75 grayscale-[35%]',
        isDisabled && !trashed && 'opacity-80',
      )}
    />
  );

  const stampNode = selectable ? (
    <button
      type="button"
      role="checkbox"
      aria-checked={selected}
      aria-label={
        link.domain_host ? `选择短链 ${link.domain_host}/${link.code}` : `选择短链 ${link.code}`
      }
      data-no-card-nav
      disabled={selectionDisabled && !selected}
      title={selected ? '取消选择' : '点击多选（按住 Shift 可区间连选）'}
      onClick={(e) => {
        e.stopPropagation();
        onToggleSelect?.(link, e.shiftKey);
      }}
      className="group/stamp relative inline-flex shrink-0 items-center justify-center rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer"
    >
      {stampAvatar}
      <span
        aria-hidden="true"
        className={cn(
          'pointer-events-none absolute z-20 flex items-center justify-center rounded-[2px] transition-all duration-150',
          compact ? 'size-[22px]' : 'size-[26px]',
          selected
            ? 'opacity-100 border-[1.25px] border-ink bg-hl-yellow text-ink'
            : selectionMode
              ? 'opacity-100 border-[1.5px] border-dashed border-ink/75 bg-card/95 text-transparent group-hover/stamp:border-solid group-hover/stamp:border-ink group-hover/stamp:bg-hl-yellow/35 group-hover/stamp:text-ink/50'
              : 'opacity-0 border-[1.5px] border-dashed border-ink bg-card/95 text-ink/40 group-hover/stamp:opacity-100 group-focus-visible/stamp:opacity-100',
        )}
      >
        <Check className={compact ? 'size-3 stroke-[2.75]' : 'size-3.5 stroke-[2.75]'} />
      </span>
    </button>
  ) : (
    stampAvatar
  );

  const shortUrlNode =
    trashed || isBanned ? (
      <span
        title={fullShortUrl}
        className={cn(
          'inline-flex min-w-0 items-baseline text-sm whitespace-nowrap',
          isBanned && 'line-through',
        )}
      >
        <ShortLinkLabel
          code={link.code}
          publicBaseUrl={publicBaseUrl}
          domainHost={link.domain_host}
          codeClassName="text-ink-secondary"
        />
      </span>
    ) : (
      <a
        href={fullShortUrl}
        target="_blank"
        rel="noreferrer"
        title={fullShortUrl}
        className="inline-flex min-w-0 items-baseline text-sm whitespace-nowrap text-ink transition-colors hover:underline hover:decoration-hl-yellow hover:decoration-[3px] hover:underline-offset-4"
      >
        <ShortLinkLabel
          code={link.code}
          publicBaseUrl={publicBaseUrl}
          domainHost={link.domain_host}
        />
        <ExternalLink className="ml-1 size-3 shrink-0 self-center text-ink-secondary opacity-0 transition-opacity group-hover:opacity-100" />
      </a>
    );

  const expiringIndicator =
    !trashed && link.expires_at && link.status === 'active' ? (
      <Tooltip>
        <TooltipTrigger asChild>
          {compact ? (
            <span
              aria-label={`到期时间 ${formatDateTime(link.expires_at)}`}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded-md bg-hl-peach/65 text-ink"
            >
              <Clock className="size-3" />
            </span>
          ) : (
            <span className="hl-swipe-peach inline-flex shrink-0 items-center gap-1 px-1.5 py-0.5 text-xs font-medium text-ink">
              <Clock className="size-3" />
              定时过期
            </span>
          )}
        </TooltipTrigger>
        <TooltipContent>到期时间：{formatDateTime(link.expires_at)}</TooltipContent>
      </Tooltip>
    ) : null;

  const timestampNode =
    trashed && link.deleted_at ? (
      <Tooltip>
        <TooltipTrigger asChild>
          <span className="whitespace-nowrap text-muted-foreground">
            删于 {formatRelativeTime(link.deleted_at)}
          </span>
        </TooltipTrigger>
        <TooltipContent>移入回收站：{formatDateTime(link.deleted_at)}</TooltipContent>
      </Tooltip>
    ) : (
      <Tooltip>
        <TooltipTrigger asChild>
          <span className="whitespace-nowrap text-muted-foreground">
            {formatRelativeTime(link.created_at)}
          </span>
        </TooltipTrigger>
        <TooltipContent>创建于 {formatDateTime(link.created_at)}</TooltipContent>
      </Tooltip>
    );

  const archivedBadge = (
    <span className="stamp-archived inline-flex shrink-0 items-center rounded px-1.5 py-0.5 text-xs font-semibold">
      已归档
    </span>
  );

  function renderTrashedActions() {
    if (!writable) return null;
    return (
      <>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-8 border-ink/80 bg-hl-mint/35 px-2.5 text-xs hover:border-ink hover:bg-hl-mint"
          disabled={mutating}
          onClick={() => onRestore?.(link)}
        >
          <RotateCcw className="size-3.5" />
          恢复
        </Button>
        <Button
          type="button"
          variant="destructiveOutline"
          size="sm"
          className="h-8 px-2.5 text-xs"
          disabled={mutating}
          onClick={() => onPermanentDelete?.(link)}
        >
          <Trash2 className="size-3.5" />
          彻底删除
        </Button>
      </>
    );
  }

  function renderActiveActions(showHoverEdit: boolean) {
    return (
      <>
        {analyticsEnabled && link.clicks !== undefined && (
          <Tooltip>
            <TooltipTrigger asChild>
              <Link
                to={detailPath}
                state={{ from: fromPath }}
                onMouseEnter={() => onPrefetch?.(link.code, effectiveDomainId)}
                onFocus={() => onPrefetch?.(link.code, effectiveDomainId)}
                className="inline-flex h-8 items-center gap-1.5 rounded-lg border-[1.25px] border-ink/75 bg-hl-mint/55 px-2.5 text-xs font-semibold text-ink transition-all hover:border-ink hover:bg-hl-mint focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
              >
                <TrendingUp className="size-3.5 shrink-0 text-ink" />
                <span className="font-mono tabular-nums">{formatCompactNumber(link.clicks)}</span>
                <span className="text-ink-secondary">次点击</span>
                {link.unique_visitors !== undefined && (
                  <>
                    <span className="text-ink/35">·</span>
                    <span className="font-mono tabular-nums">
                      {formatCompactNumber(link.unique_visitors)}
                    </span>
                    <span className="text-ink-secondary">访客</span>
                  </>
                )}
                {(link.clicks_today ?? 0) > 0 && (
                  <span className="rounded border border-ink/45 bg-card px-1.5 py-0.5 font-mono text-xs font-bold text-emerald-800 tabular-nums">
                    +{formatCompactNumber(link.clicks_today ?? 0)}
                  </span>
                )}
              </Link>
            </TooltipTrigger>
            <TooltipContent>
              累计 {formatNumber(link.clicks)} 次点击
              {link.unique_visitors !== undefined
                ? ` · ${formatNumber(link.unique_visitors)} 位访客`
                : ''}
              ，今日 {formatNumber(link.clicks_today ?? 0)} 次
              {link.last_clicked_at ? ` · 最近访问 ${formatDateTime(link.last_clicked_at)}` : ''}
              （点击查看详情）
            </TooltipContent>
          </Tooltip>
        )}

        {showHoverEdit && writable && !isBanned && (
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                aria-label={`编辑 ${link.code}`}
                onClick={() => onEdit(link)}
                className="inline-flex size-8 items-center justify-center rounded-lg border-[1.25px] border-transparent text-ink-secondary transition-all hover:border-ink/60 hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink sm:opacity-0 sm:group-hover:opacity-100 sm:focus-visible:opacity-100 cursor-pointer"
              >
                <Pencil className="size-4" />
              </button>
            </TooltipTrigger>
            <TooltipContent>编辑目标网址</TooltipContent>
          </Tooltip>
        )}

        <Tooltip>
          <TooltipTrigger asChild>
            <button
              type="button"
              aria-label={`二维码 ${link.code}`}
              onClick={() => onShowQRCode(link)}
              className="inline-flex size-8 items-center justify-center rounded-lg border-[1.25px] border-transparent text-ink-secondary transition-colors hover:border-ink/60 hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
            >
              <QrCode className="size-4" />
            </button>
          </TooltipTrigger>
          <TooltipContent>查看二维码</TooltipContent>
        </Tooltip>

        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              aria-label={`操作 ${link.code}`}
              onMouseEnter={() => onPrefetch?.(link.code, effectiveDomainId)}
              onFocus={() => onPrefetch?.(link.code, effectiveDomainId)}
              className="inline-flex size-8 items-center justify-center rounded-lg border-[1.25px] border-transparent text-ink-secondary transition-colors hover:border-ink/60 hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
            >
              <MoreHorizontal className="size-4" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-44">
            {analyticsEnabled ? (
              <DropdownMenuItem
                onSelect={() => void navigate(detailPath, { state: { from: fromPath } })}
              >
                <BarChart3 className="size-4 text-ink-secondary" />
                查看点击统计
              </DropdownMenuItem>
            ) : auditAllowed ? (
              <DropdownMenuItem
                onSelect={() => void navigate(detailPath, { state: { from: fromPath } })}
              >
                <ScrollText className="size-4 text-ink-secondary" />
                查看操作历史
              </DropdownMenuItem>
            ) : null}
            <DropdownMenuItem onSelect={() => void handleMenuCopy()}>
              <Copy className="size-4 text-ink-secondary" />
              复制完整短链
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={() => onShowQRCode(link)}>
              <QrCode className="size-4 text-ink-secondary" />
              查看二维码
            </DropdownMenuItem>
            {writable && (
              <>
                <DropdownMenuSeparator />
                {isBanned && (
                  <div className="flex items-center gap-1.5 px-2 py-1 text-xs font-medium text-stamp-red">
                    <Lock className="size-3" />
                    封禁链接不可修改或删除
                  </div>
                )}
                <DropdownMenuItem disabled={isBanned} onSelect={() => onEdit(link)}>
                  <Pencil className="size-4 text-ink-secondary" />
                  编辑目标网址
                </DropdownMenuItem>
                <DropdownMenuItem
                  disabled={isBanned || mutating}
                  onSelect={() => onToggleDisable(link)}
                >
                  <Power className="size-4 text-ink-secondary" />
                  {link.status === 'disabled' ? '启用短链' : '停用短链'}
                </DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  disabled={isBanned}
                  onSelect={() => onDelete(link)}
                  className="text-stamp-red focus:bg-red-50 focus:text-stamp-red"
                >
                  <Trash2 className="size-4" />
                  移入回收站
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      </>
    );
  }

  if (compact) {
    const extraTags = link.tags && link.tags.length > 1 ? link.tags.slice(1) : [];
    const firstTag = link.tags?.[0];

    return (
      <div
        onClick={canOpenDetail || (selectable && selectionMode) ? handleCardClick : undefined}
        onMouseEnter={canOpenDetail ? () => onPrefetch?.(link.code, effectiveDomainId) : undefined}
        className={cn(
          'group relative flex flex-col gap-2 border-b border-border-soft px-3.5 py-2.5 last:border-b-0 transition-colors sm:flex-row sm:items-center sm:justify-between sm:gap-3',
          trashed
            ? 'bg-paper-warm/30 hover:bg-paper-warm/65'
            : isBanned
              ? 'bg-red-50/35 hover:bg-red-50/55'
              : isDisabled
                ? 'bg-paper-warm/25 hover:bg-paper-warm/55'
                : 'bg-card hover:bg-paper-warm/45',
          selected && 'bg-hl-yellow/25',
          selectable && selectionMode && 'select-none',
          (canOpenDetail || (selectable && selectionMode)) && 'cursor-pointer',
        )}
      >
        <div className="flex min-w-0 flex-1 flex-col gap-1.5 sm:flex-row sm:items-center sm:gap-3">
          {/* 左区：邮票选框 + 固定宽对齐 + 完整短链 + 复制按钮 */}
          <div className="flex min-w-0 items-center gap-2.5 sm:w-[270px] sm:shrink-0 lg:w-[312px]">
            {stampNode}
            <div className="flex min-w-0 items-center gap-1.5">
              {shortUrlNode}
              {!trashed && (
                <CopyButton
                  value={fullShortUrl}
                  label={`复制短链 ${link.code}`}
                  toastMessage={`已复制 ${fullShortUrl}`}
                />
              )}
            </div>
          </div>

          {/* 中区：状态标/过期标 + 单行摘要（标题·域名或URL）+ 单标签（overflow-hidden 防撞右区） */}
          <div className="flex min-w-0 flex-1 items-center gap-2 overflow-hidden">
            {trashed ? (
              archivedBadge
            ) : (
              <>
                <LinkStatusBadge
                  status={link.status}
                  banReason={link.ban_reason}
                  compact
                  hideBanReason
                />
                {expiringIndicator}
              </>
            )}

            {link.title ? (
              <p
                className={cn(
                  'min-w-0 flex-1 truncate text-xs text-ink',
                  isBanned && 'line-through',
                )}
                title={`${link.title} · ${link.url}`}
              >
                <span className="font-semibold">{link.title}</span>
                <span className="ml-1.5 text-muted-foreground">{host}</span>
              </p>
            ) : (
              <span
                className={cn(
                  'min-w-0 flex-1 truncate text-xs text-ink-secondary',
                  isBanned && 'line-through',
                )}
                title={link.url}
              >
                {link.url}
              </span>
            )}

            {firstTag && (
              <div className="hidden shrink-0 flex-nowrap items-center gap-1 md:flex">
                <TagBadge
                  tag={firstTag}
                  active={selectedTagIds.includes(firstTag.id)}
                  onClick={onTagClick ? () => onTagClick(firstTag.id) : undefined}
                />
                {extraTags.length > 0 && (
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <span
                        data-no-card-nav
                        className="rounded-md border border-border-soft bg-paper-warm px-1.5 py-0.5 text-xs font-medium text-muted-foreground"
                      >
                        +{extraTags.length}
                      </span>
                    </TooltipTrigger>
                    <TooltipContent>
                      {extraTags.map((t) => `#${t.name}`).join(' · ')}
                    </TooltipContent>
                  </Tooltip>
                )}
              </div>
            )}
          </div>
        </div>

        {/* 右区：相对时间 + 点击数胶囊 + 操作按钮 */}
        <div
          data-no-card-nav
          onClick={(e) => e.stopPropagation()}
          className="flex shrink-0 items-center justify-end gap-1.5 border-t border-border-soft/70 pt-2 sm:border-t-0 sm:pt-0"
        >
          <span className="hidden text-xs xl:inline">{timestampNode}</span>
          {trashed ? renderTrashedActions() : renderActiveActions(false)}
        </div>
      </div>
    );
  }

  return (
    <div
      onClick={canOpenDetail || (selectable && selectionMode) ? handleCardClick : undefined}
      onMouseEnter={canOpenDetail ? () => onPrefetch?.(link.code, effectiveDomainId) : undefined}
      className={cn(
        'group relative flex flex-col gap-2.5 rounded-2xl border-[1.25px] px-4 py-3.5 transition-[background-color,border-color,box-shadow] sm:flex-row sm:items-center sm:justify-between sm:gap-3',
        trashed
          ? 'border-dashed border-ink/65 bg-card/85 hover:border-solid hover:border-ink hover:bg-card hover:shadow-[2px_2px_0_#1F1E1B]'
          : isBanned
            ? 'border-stamp-red/75 bg-red-50/40 hover:border-stamp-red hover:shadow-[3px_3px_0_#DC2626]'
            : isDisabled
              ? 'border-ink/55 bg-paper-warm/45 hover:border-ink hover:bg-card hover:shadow-[3px_3px_0_#1F1E1B]'
              : 'border-ink/75 bg-card hover:border-ink hover:shadow-[3px_3px_0_#1F1E1B]',
        selected && 'border-ink bg-hl-yellow/20',
        selectable && selectionMode && 'select-none',
        (canOpenDetail || (selectable && selectionMode)) && 'cursor-pointer',
      )}
    >
      {/* 悬停或选中时的左侧装订高亮条 */}
      {!trashed && (
        <span
          aria-hidden="true"
          className={cn(
            'pointer-events-none absolute inset-y-2.5 left-1 w-1 rounded-full transition-opacity',
            isBanned ? 'bg-stamp-red/80' : 'bg-hl-yellow',
            selected ? 'opacity-100' : 'opacity-0 group-hover:opacity-100',
          )}
        />
      )}

      <div className="flex min-w-0 flex-1 items-start gap-3 sm:items-center sm:gap-3.5">
        {stampNode}

        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-1.5">
            {shortUrlNode}

            {!trashed && (
              <CopyButton
                value={fullShortUrl}
                label={`复制短链 ${link.code}`}
                toastMessage={`已复制 ${fullShortUrl}`}
              />
            )}

            {trashed ? (
              archivedBadge
            ) : (
              <LinkStatusBadge status={link.status} banReason={link.ban_reason} compact />
            )}

            {expiringIndicator}
          </div>

          {link.title && (
            <p className="truncate text-xs font-semibold text-ink" title={link.title}>
              {link.title}
            </p>
          )}

          {link.tags && link.tags.length > 0 && (
            <div className="flex flex-wrap items-center gap-1 pt-0.5">
              {link.tags.map((tag) => (
                <TagBadge
                  key={tag.id}
                  tag={tag}
                  active={selectedTagIds.includes(tag.id)}
                  onClick={onTagClick ? () => onTagClick(tag.id) : undefined}
                />
              ))}
            </div>
          )}

          <div className="flex min-w-0 items-center gap-2 text-xs text-ink-secondary">
            <span className="flex min-w-0 items-center gap-1">
              <CornerDownRight className="size-3 shrink-0 text-ink-secondary" />
              {isBanned || trashed ? (
                <span
                  title={link.url}
                  className={cn(
                    'min-w-0 truncate text-muted-foreground',
                    isBanned && 'line-through',
                  )}
                >
                  {link.url}
                </span>
              ) : (
                <a
                  href={link.url}
                  target="_blank"
                  rel="noreferrer"
                  title={link.url}
                  className="min-w-0 truncate hover:text-ink hover:underline"
                >
                  {link.url}
                </a>
              )}
            </span>

            <div className="flex shrink-0 items-center gap-1.5">
              <span className="text-ink/30">·</span>
              {timestampNode}
              {creatorLabel && (
                <>
                  <span className="hidden text-ink/30 sm:inline">·</span>
                  <span
                    className="hidden items-center gap-1 whitespace-nowrap text-muted-foreground sm:inline-flex"
                    title={link.created_by?.email || creatorLabel}
                  >
                    <User className="size-3" />
                    {creatorLabel}
                  </span>
                </>
              )}
              {!trashed && link.expires_at && link.status !== 'active' && (
                <>
                  <span className="hidden text-ink/30 md:inline">·</span>
                  <span className="hidden whitespace-nowrap text-muted-foreground md:inline">
                    过期 {formatDateTime(link.expires_at)}
                  </span>
                </>
              )}
            </div>
          </div>
        </div>
      </div>

      <div
        data-no-card-nav
        onClick={(e) => e.stopPropagation()}
        className="flex shrink-0 items-center justify-end gap-1.5 border-t border-border-soft/70 pt-2 sm:border-t-0 sm:pt-0"
      >
        {trashed ? renderTrashedActions() : renderActiveActions(true)}
      </div>
    </div>
  );
}
