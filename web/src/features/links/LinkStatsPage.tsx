import { useState } from 'react';
import {
  ArrowLeft,
  BarChart3,
  ExternalLink,
  Link2,
  Pencil,
  Power,
  QrCode,
  RefreshCw,
  ScrollText,
  ShieldAlert,
  Trash2,
} from 'lucide-react';
import { Link, useLocation, useNavigate, useParams, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { QRCodeDialog } from '@/components/QRCodeDialog';
import { ShortLinkLabel } from '@/components/ShortLinkLabel';
import { StampAvatar } from '@/components/StampAvatar';
import { Button } from '@/components/ui/button';
import { Card, CardContent } from '@/components/ui/card';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Switch } from '@/components/ui/switch';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useCapabilities } from '@/features/auth/api';
import { canReadAuditLogs, canWriteLinks } from '@/features/auth/permissions';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { extractHost, formatDateTime } from '@/lib/format';
import { buildShortUrl, formatShortLabel } from '@/lib/short-url';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  defaultCustomStatsWindow,
  type StatsCustomWindow,
  type StatsRange,
  useDeleteLink,
  useLinkDetail,
  useLinkStats,
  useRestoreLink,
  useUpdateLink,
  validateCustomStatsWindow,
} from './api';
import { formatBanReason } from './link-labels';
import { LinkFormDialog } from './LinkFormDialog';
import { LinkHistoryTab } from './LinkHistoryTab';
import { LinkStatsCustomRangeBar } from './LinkStatsCustomRangeBar';
import { LinkStatsTab } from './LinkStatsTab';
import { LinkStatusBadge } from './LinkStatusBadge';
import { TagBadge } from './TagBadge';

type DetailTab = 'stats' | 'history';

function backLabelFor(target: string): string {
  if (target.includes('/overview')) return '返回数据概览';
  if (target.includes('/audit')) return '返回审计日志';
  return '返回短链列表';
}

function parseRangeParam(raw: string | null): StatsRange {
  if (raw === '24h' || raw === '30d' || raw === '90d' || raw === 'custom') return raw;
  return '7d';
}

function parseDomainIDParam(raw: string | null): number | undefined {
  if (raw === null || raw.trim() === '') return undefined;
  const trimmed = raw.trim();
  if (trimmed === '0') return 0;
  if (!/^[1-9]\d*$/.test(trimmed)) return undefined;
  const n = Number(trimmed);
  return Number.isSafeInteger(n) ? n : undefined;
}

function readReturnFromState(state: unknown): string | null {
  if (
    state &&
    typeof state === 'object' &&
    'from' in state &&
    typeof (state as { from?: unknown }).from === 'string'
  ) {
    const candidate = (state as { from: string }).from;
    if (candidate.startsWith('/orgs/')) return candidate;
  }
  return null;
}

export function LinkStatsPage() {
  const { org } = useCurrentOrg();
  const { code = '' } = useParams();
  const navigate = useNavigate();
  const location = useLocation();
  const [searchParams, setSearchParams] = useSearchParams();

  const capabilitiesQuery = useCapabilities();
  const publicBaseUrl = capabilitiesQuery.data?.public_base_url;
  const analyticsEnabled = capabilitiesQuery.isSuccess && capabilitiesQuery.data.features.analytics;
  const domainsEnabled =
    capabilitiesQuery.isSuccess && Boolean(capabilitiesQuery.data.features.domains);
  const analyticsDisabledByServer =
    capabilitiesQuery.isSuccess && !capabilitiesQuery.data.features.analytics;
  const writable = canWriteLinks(org.role);
  const auditAllowed = canReadAuditLogs(org.role);

  const domainId = parseDomainIDParam(searchParams.get('domain_id'));
  const activeTab: DetailTab = searchParams.get('tab') === 'history' ? 'history' : 'stats';
  const range = parseRangeParam(searchParams.get('range'));
  const customWindow: StatsCustomWindow = {
    from: range === 'custom' ? (searchParams.get('from') ?? '') : '',
    to: range === 'custom' ? (searchParams.get('to') ?? '') : '',
  };
  const customRangeError = range === 'custom' ? validateCustomStatsWindow(customWindow) : null;
  const [hideBots, setHideBots] = useState(false);
  const [qrOpen, setQrOpen] = useState(false);
  const [editOpen, setEditOpen] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);

  const detailQuery = useLinkDetail(org.id, code, domainId);
  const detailNotFound =
    detailQuery.isError &&
    detailQuery.error instanceof APIError &&
    detailQuery.error.status === 404;
  const detailFailed = detailQuery.isError && !detailQuery.data;
  const link = detailQuery.data;

  useDocumentTitle(
    `${formatShortLabel(code, undefined, link?.domain_host)} ${activeTab === 'history' ? '操作历史' : '统计'} · ${org.name}`,
  );

  const statsQuery = useLinkStats(
    org.id,
    code,
    range,
    range === 'custom' ? customWindow : undefined,
    analyticsEnabled && !detailNotFound && activeTab === 'stats' && !customRangeError,
    domainId,
  );
  const updateLink = useUpdateLink(org.id);
  const deleteLink = useDeleteLink(org.id);
  const restoreLink = useRestoreLink(org.id);

  function handleChangeTab(nextTab: string) {
    const resolved: DetailTab = nextTab === 'history' ? 'history' : 'stats';
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (resolved === 'stats') next.delete('tab');
        else next.set('tab', 'history');
        return next;
      },
      { replace: true },
    );
  }

  const backTarget = readReturnFromState(location.state) ?? routes.orgLinks(org.id);
  const backLabel = backLabelFor(backTarget);
  const fullShortUrl = buildShortUrl(code, publicBaseUrl, link?.domain_host);
  const effectiveDomainId = domainId ?? link?.domain_id ?? (domainsEnabled ? 0 : undefined);
  const lastClickedAt = link?.last_clicked_at ?? statsQuery.data?.last_clicked_at;
  const host = link ? extractHost(link.url) : code;
  const isBanned = link?.status === 'banned';
  const isRefreshing = detailQuery.isFetching || (analyticsEnabled && statsQuery.isFetching);

  function handleChangeRange(nextRange: StatsRange) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (nextRange === 'custom') {
          const fallback = defaultCustomStatsWindow();
          next.set('range', 'custom');
          if (!next.get('from')) next.set('from', fallback.from);
          if (!next.get('to')) next.set('to', fallback.to);
          return next;
        }
        next.delete('from');
        next.delete('to');
        if (nextRange === '7d') next.delete('range');
        else next.set('range', nextRange);
        return next;
      },
      { replace: true },
    );
  }

  function handleApplyCustomRange(nextWindow: StatsCustomWindow) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        next.set('range', 'custom');
        next.set('from', nextWindow.from);
        next.set('to', nextWindow.to);
        return next;
      },
      { replace: true },
    );
  }

  async function handleToggleDisable() {
    if (!link) return;
    const nextDisabled = link.status !== 'disabled';
    const label = formatShortLabel(link.code, undefined, link.domain_host);
    try {
      await updateLink.mutateAsync({
        code: link.code,
        domainId: effectiveDomainId,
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
    }
  }

  async function handleConfirmDelete() {
    if (!link) return;
    const deletedCode = link.code;
    const label = formatShortLabel(deletedCode, undefined, link.domain_host);
    try {
      await deleteLink.mutateAsync({ code: deletedCode, domainId: effectiveDomainId });
      toast.success(`已将 ${label} 移入回收站`, {
        action: {
          label: '撤销',
          onClick: () => {
            void restoreLink
              .mutateAsync({ code: deletedCode, domainId: effectiveDomainId })
              .then(() => {
                toast.success(`已撤销删除，${label} 已恢复`);
              })
              .catch((err) => {
                toast.error(getErrorMessage(err));
              });
          },
        },
      });
      setDeleteOpen(false);
      void navigate(backTarget, { replace: true });
    } catch (err) {
      toast.error(getErrorMessage(err));
    }
  }

  if (detailNotFound) {
    return (
      <div className="space-y-6">
        <Link
          to={backTarget}
          className="inline-flex items-center gap-1.5 text-xs font-medium text-ink-secondary transition-colors hover:text-ink"
        >
          <ArrowLeft className="size-3.5" />
          {backLabel}
        </Link>
        <EmptyState
          icon={Link2}
          illustration={<CourierCat pose="empty" />}
          title="短链不存在或已被删除"
          description={`未在「${org.name}」中找到短码 /r/${code}，请确认短码是否正确或是否已被删除。`}
          action={
            <Button variant="outline" onClick={() => void navigate(backTarget, { replace: true })}>
              {backLabel}
            </Button>
          }
        />
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <div className="space-y-4">
        <Link
          to={backTarget}
          className="inline-flex items-center gap-1.5 text-xs font-medium text-ink-secondary transition-colors hover:text-ink"
        >
          <ArrowLeft className="size-3.5" />
          {backLabel}
        </Link>

        {/* 顶部邮票信息卡：集成页内完整闭环操作 */}
        {detailFailed ? (
          <ErrorAlert
            message={`加载短链详情失败：${getErrorMessage(detailQuery.error)}`}
            error={detailQuery.error}
            onRetry={() => void detailQuery.refetch()}
          />
        ) : (
          <Card className="border-[1.5px] border-ink ink-shadow-sm">
            <CardContent className="flex flex-col gap-4 p-4 sm:flex-row sm:items-start sm:justify-between">
              <div className="flex min-w-0 flex-1 items-start gap-3.5">
                <StampAvatar
                  seed={host}
                  label={isBanned ? '!' : host}
                  statusDot={isBanned ? 'banned' : link?.status === 'active' ? 'active' : undefined}
                />
                <div className="min-w-0 flex-1 space-y-1.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <h1 className="max-w-full min-w-0 text-lg tracking-tight sm:text-xl">
                      <ShortLinkLabel
                        code={code}
                        publicBaseUrl={publicBaseUrl}
                        domainHost={link?.domain_host}
                      />
                    </h1>
                    {link && <LinkStatusBadge status={link.status} banReason={link.ban_reason} />}
                  </div>
                  {link?.title && <p className="text-sm font-semibold text-ink">{link.title}</p>}
                  {link?.tags && link.tags.length > 0 && (
                    <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                      {link.tags.map((tag) => (
                        <TagBadge
                          key={tag.id}
                          tag={tag}
                          onClick={() => void navigate(`${routes.orgLinks(org.id)}?tag=${tag.id}`)}
                        />
                      ))}
                    </div>
                  )}
                  {detailQuery.isPending ? (
                    <div className="space-y-2 pt-1" aria-label="正在加载短链详情">
                      <Skeleton className="h-4 w-64" />
                      <Skeleton className="h-7 w-40" />
                    </div>
                  ) : link ? (
                    <>
                      <div className="flex flex-col gap-0.5 text-xs text-ink-secondary sm:flex-row sm:flex-wrap sm:items-center sm:gap-x-2 sm:gap-y-0.5">
                        <span className="flex min-w-0 items-center gap-1" title={link.url}>
                          <span className="shrink-0">指向</span>
                          {isBanned ? (
                            <span className="min-w-0 truncate font-medium text-ink line-through">
                              {link.url}
                            </span>
                          ) : (
                            <a
                              href={link.url}
                              target="_blank"
                              rel="noreferrer"
                              className="min-w-0 truncate font-medium text-ink hover:underline"
                            >
                              {link.url}
                            </a>
                          )}
                        </span>
                        {/* 窄屏允许自然换行，避免创建者/访问时间元数据撑破 390px 卡片右边界 */}
                        <span className="min-w-0 break-words text-muted-foreground sm:shrink-0">
                          <span className="hidden sm:inline">· </span>
                          创建于 {formatDateTime(link.created_at)}
                          {link.created_by
                            ? ` · 创建者 ${link.created_by.name || link.created_by.email || `#${link.created_by.id}`}`
                            : ''}
                          {lastClickedAt ? ` · 最近访问 ${formatDateTime(lastClickedAt)}` : ''}
                          {link.expires_at ? ` · 过期 ${formatDateTime(link.expires_at)}` : ''}
                        </span>
                      </div>
                      <div className="flex flex-wrap items-center gap-1.5 pt-1">
                        <CopyButton
                          value={fullShortUrl}
                          variant="pill"
                          size="xs"
                          label="复制短链"
                          toastMessage={`已复制 ${fullShortUrl}`}
                        />
                        <Button
                          variant="outline"
                          size="sm"
                          className="h-7 px-2.5 text-xs"
                          onClick={() => setQrOpen(true)}
                        >
                          <QrCode className="size-3.5" />
                          二维码
                        </Button>
                        {!isBanned && (
                          <a
                            href={fullShortUrl}
                            target="_blank"
                            rel="noreferrer"
                            className="inline-flex h-7 items-center gap-1 rounded-lg border border-transparent px-2 text-xs font-medium text-ink-secondary hover:border-ink/40 hover:bg-paper-warm hover:text-ink"
                          >
                            访问
                            <ExternalLink className="size-3" />
                          </a>
                        )}
                        {writable && !isBanned && (
                          <>
                            <Button
                              variant="outline"
                              size="sm"
                              className="h-7 px-2.5 text-xs"
                              onClick={() => setEditOpen(true)}
                            >
                              <Pencil className="size-3" />
                              编辑
                            </Button>
                            <Button
                              variant="outline"
                              size="sm"
                              className="h-7 px-2.5 text-xs"
                              disabled={updateLink.isPending}
                              onClick={() => void handleToggleDisable()}
                            >
                              <Power className="size-3" />
                              {link.status === 'disabled' ? '启用' : '停用'}
                            </Button>
                            <Button
                              variant="destructiveOutline"
                              size="sm"
                              className="h-7 px-2.5 text-xs"
                              onClick={() => setDeleteOpen(true)}
                            >
                              <Trash2 className="size-3" />
                              删除
                            </Button>
                          </>
                        )}
                      </div>
                    </>
                  ) : null}
                </div>
              </div>

              {activeTab === 'stats' && (
                <div className="flex shrink-0 flex-wrap items-center gap-2">
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <Button
                        variant="outline"
                        size="sm"
                        aria-label="刷新统计"
                        disabled={isRefreshing}
                        onClick={() => {
                          void detailQuery.refetch();
                          if (analyticsEnabled && !customRangeError) {
                            void statsQuery.refetch();
                          }
                        }}
                        className="px-2.5"
                      >
                        <RefreshCw className={cn('size-3.5', isRefreshing && 'animate-spin')} />
                      </Button>
                    </TooltipTrigger>
                    <TooltipContent>刷新统计</TooltipContent>
                  </Tooltip>
                  {analyticsEnabled && (
                    <>
                      <label
                        htmlFor="hide-bots-switch"
                        className="inline-flex h-9 cursor-pointer select-none items-center gap-2 rounded-lg border-[1.25px] border-ink/80 bg-card px-2.5 text-xs font-medium text-ink transition-colors hover:bg-paper-warm/50"
                      >
                        <Switch
                          id="hide-bots-switch"
                          checked={hideBots}
                          onCheckedChange={setHideBots}
                        />
                        <span>隐藏爬虫</span>
                      </label>
                      <SegmentedControl<StatsRange>
                        ariaLabel="统计时间窗口"
                        size="md"
                        value={range}
                        onChange={handleChangeRange}
                        options={[
                          { value: '24h', label: '24 小时' },
                          { value: '7d', label: '近 7 天' },
                          { value: '30d', label: '近 30 天' },
                          { value: '90d', label: '近 90 天' },
                          { value: 'custom', label: '自定义' },
                        ]}
                      />
                    </>
                  )}
                </div>
              )}
            </CardContent>
          </Card>
        )}
      </div>

      {/* 异常状态上下文横幅 */}
      {link?.status === 'banned' && (
        <div className="flex flex-col gap-3 rounded-2xl border-[1.5px] border-stamp-red bg-red-50/80 p-4 sm:flex-row sm:items-center sm:justify-between">
          <div className="flex items-start gap-3">
            <CourierCat pose="stamp" className="h-14 w-20 shrink-0" />
            <div className="space-y-1 text-xs text-[#991b1b]">
              <p className="flex items-center gap-1.5 text-sm font-bold">
                <ShieldAlert className="size-4" />
                该短链已被平台安全风控封禁
              </p>
              <p>
                封禁原因：{formatBanReason(link.ban_reason) || '触发安全策略'}
                {link.banned_at ? ` · 封禁时间：${formatDateTime(link.banned_at)}` : ''}
              </p>
              <p>
                封禁期间访客将无法打开目标网页，当前短链暂不可修改或删除；如需申诉恢复，请联系管理员处理。
              </p>
            </div>
          </div>
        </div>
      )}

      {link?.status === 'expired' && writable && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border-[1.25px] border-ink bg-hl-peach/35 px-4 py-3 text-xs text-ink">
          <span>该短链已于 {formatDateTime(link.expires_at)} 过期，当前访客无法访问。</span>
          <Button size="sm" variant="highlight" onClick={() => setEditOpen(true)}>
            延长或取消过期
          </Button>
        </div>
      )}

      {!detailNotFound && !detailFailed && (
        <Tabs value={activeTab} onValueChange={handleChangeTab} className="space-y-4">
          <TabsList aria-label="短链详情视图">
            <TabsTrigger value="stats" className="gap-1.5">
              <BarChart3 className="size-3.5" />
              数据统计
            </TabsTrigger>
            <TabsTrigger value="history" className="gap-1.5">
              <ScrollText className="size-3.5" />
              操作历史
            </TabsTrigger>
          </TabsList>

          <TabsContent value="stats" className="space-y-4">
            {analyticsEnabled && range === 'custom' && (
              <LinkStatsCustomRangeBar
                window={customWindow}
                urlError={customRangeError}
                onApply={handleApplyCustomRange}
              />
            )}
            <LinkStatsTab
              capabilitiesQuery={capabilitiesQuery}
              statsQuery={statsQuery}
              analyticsDisabledByServer={analyticsDisabledByServer}
              range={range}
              customWindow={range === 'custom' ? customWindow : undefined}
              customRangeError={customRangeError}
              hideBots={hideBots}
              fullShortUrl={fullShortUrl}
            />
          </TabsContent>

          <TabsContent value="history" className="space-y-4">
            <LinkHistoryTab
              orgId={org.id}
              orgName={org.name}
              orgRole={org.role}
              code={code}
              auditAllowed={auditAllowed}
            />
          </TabsContent>
        </Tabs>
      )}

      <QRCodeDialog
        open={qrOpen}
        onOpenChange={setQrOpen}
        code={code}
        shortUrl={fullShortUrl}
        targetUrl={link?.url}
      />

      {link && (
        <LinkFormDialog
          orgId={org.id}
          open={editOpen}
          onOpenChange={setEditOpen}
          editingLink={link}
          effectiveDomainId={effectiveDomainId}
        />
      )}

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={`移入回收站 ${formatShortLabel(code, undefined, link?.domain_host)}？`}
        description="移入回收站后该短链将立即停止跳转并保留 30 天，期间可随时恢复且历史统计不会丢失（不返还本月创建配额）。"
        confirmLabel="移入回收站"
        pending={deleteLink.isPending}
        onConfirm={handleConfirmDelete}
      />
    </div>
  );
}
