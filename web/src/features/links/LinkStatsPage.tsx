import { useEffect, useState } from 'react';
import {
  ArrowLeft,
  BarChart3,
  Bot,
  Compass,
  ExternalLink,
  Globe,
  HelpCircle,
  Info,
  Link2,
  Lock,
  Monitor,
  MousePointerClick,
  Pencil,
  Power,
  QrCode,
  RefreshCw,
  ScrollText,
  ShieldAlert,
  Smartphone,
  Tablet,
  Terminal,
  Trash2,
  TrendingUp,
  Users,
} from 'lucide-react';
import { Link, useLocation, useNavigate, useParams, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { useCurrentOrg } from '@/app/org-context';
import { routes } from '@/app/routes';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { CopyButton } from '@/components/CopyButton';
import { CountryStampGrid } from '@/components/CountryStampGrid';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PaperDonutChart } from '@/components/PaperDonutChart';
import { QRCodeDialog } from '@/components/QRCodeDialog';
import { ShortLinkLabel } from '@/components/ShortLinkLabel';
import { StampAvatar } from '@/components/StampAvatar';
import { TriggerSplitCard } from '@/components/TriggerSplitCard';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Switch } from '@/components/ui/switch';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { type AuditAction, type AuditTimeRange, useInfiniteAuditLogs } from '@/features/audit/api';
import { ACTION_META, LINK_ACTIONS } from '@/features/audit/audit-display';
import { AuditTimeline } from '@/features/audit/AuditTimeline';
import { useCapabilities } from '@/features/auth/api';
import { canReadAuditLogs, canWriteLinks, ROLE_LABELS } from '@/features/auth/permissions';
import { APIError, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { extractHost, formatDateTime, formatNumber } from '@/lib/format';
import { buildShortUrl } from '@/lib/short-url';
import { useDocumentTitle } from '@/lib/use-document-title';
import {
  type StatsRange,
  useDeleteLink,
  useLinkDetail,
  useLinkStats,
  useRestoreLink,
  useUpdateLink,
} from './api';
import { AreaTrendChart } from './AreaTrendChart';
import { BreakdownBarList } from './BreakdownBarList';
import {
  formatBanReason,
  formatBrowserLabel,
  formatCountryLabel,
  formatDeviceLabel,
  formatOSLabel,
  formatReferrerLabel,
  formatTriggerLabel,
} from './link-labels';
import { LinkFormDialog } from './LinkFormDialog';
import { LinkStatusBadge } from './LinkStatusBadge';
import { TagBadge } from './TagBadge';

type DetailTab = 'stats' | 'history';
type HistoryWindow = Extract<AuditTimeRange, '30d' | '90d' | '180d'>;
type EnvDimTab = 'devices' | 'os' | 'browsers' | 'triggers';

const RANGE_DISPLAY_LABEL: Record<StatsRange, string> = {
  '24h': '近 24 小时',
  '7d': '近 7 天',
  '30d': '近 30 天',
  '90d': '近 90 天',
};

function getDeviceIcon(device: string) {
  switch (device) {
    case 'desktop':
      return Monitor;
    case 'mobile':
      return Smartphone;
    case 'tablet':
      return Tablet;
    case 'bot':
      return Bot;
    default:
      return HelpCircle;
  }
}

function getOSIcon(os: string) {
  switch (os) {
    case 'ios':
    case 'android':
      return Smartphone;
    case 'windows':
    case 'macos':
    case 'chromeos':
      return Monitor;
    case 'linux':
      return Terminal;
    default:
      return HelpCircle;
  }
}

function getBrowserIcon(browser: string) {
  switch (browser) {
    case 'cli':
      return Terminal;
    case 'other':
      return HelpCircle;
    default:
      return Compass;
  }
}

function backLabelFor(target: string): string {
  if (target.includes('/overview')) return '返回数据概览';
  if (target.includes('/audit')) return '返回审计日志';
  return '返回短链列表';
}

function parseRangeParam(raw: string | null): StatsRange {
  if (raw === '24h' || raw === '30d' || raw === '90d') return raw;
  return '7d';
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
  const analyticsDisabledByServer =
    capabilitiesQuery.isSuccess && !capabilitiesQuery.data.features.analytics;
  const writable = canWriteLinks(org.role);
  const auditAllowed = canReadAuditLogs(org.role);

  const activeTab: DetailTab = searchParams.get('tab') === 'history' ? 'history' : 'stats';
  const range = parseRangeParam(searchParams.get('range'));
  const [historyRange, setHistoryRange] = useState<HistoryWindow>('30d');
  const [historyAction, setHistoryAction] = useState<AuditAction | ''>('');
  const [hideBots, setHideBots] = useState(false);
  const [dimTab, setDimTab] = useState<EnvDimTab>('devices');
  const [qrOpen, setQrOpen] = useState(false);
  const [editOpen, setEditOpen] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);

  useDocumentTitle(`/r/${code} ${activeTab === 'history' ? '操作历史' : '统计'} · ${org.name}`);

  const detailQuery = useLinkDetail(org.id, code);
  const detailNotFound =
    detailQuery.isError &&
    detailQuery.error instanceof APIError &&
    detailQuery.error.status === 404;
  const detailFailed = detailQuery.isError && !detailQuery.data;
  const statsQuery = useLinkStats(
    org.id,
    code,
    range,
    analyticsEnabled && !detailNotFound && activeTab === 'stats',
  );
  const historyQuery = useInfiniteAuditLogs(
    org.id,
    {
      range: historyRange,
      action: historyAction,
      targetType: 'link',
      targetId: code,
    },
    Boolean(code) && !detailNotFound && activeTab === 'history' && auditAllowed,
  );
  const historyEvents = historyQuery.data?.pages.flatMap((page) => page.items) ?? [];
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

  const fullAuditParams = new URLSearchParams({
    target_type: 'link',
    target_id: code,
  });
  if (historyRange !== '30d') {
    fullAuditParams.set('range', historyRange);
  }
  if (historyAction) {
    fullAuditParams.set('action', historyAction);
  }
  const fullAuditHref = `${routes.orgAuditLogs(org.id)}?${fullAuditParams.toString()}`;

  const backTarget = readReturnFromState(location.state) ?? routes.orgLinks(org.id);
  const backLabel = backLabelFor(backTarget);
  const fullShortUrl = buildShortUrl(code, publicBaseUrl);
  const link = detailQuery.data;
  const lastClickedAt = link?.last_clicked_at ?? statsQuery.data?.last_clicked_at;
  const host = link ? extractHost(link.url) : code;
  const isBanned = link?.status === 'banned';
  const isRefreshing = detailQuery.isFetching || (analyticsEnabled && statsQuery.isFetching);

  // 统计视图下支持数字键 1-4 快速切换时间窗。
  useEffect(() => {
    if (activeTab !== 'stats' || analyticsDisabledByServer || capabilitiesQuery.isError) return;
    function onKeyDown(e: KeyboardEvent) {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable ||
          target.closest('[role="dialog"], [role="alertdialog"]'))
      ) {
        return;
      }
      const next: StatsRange | null =
        e.key === '1'
          ? '24h'
          : e.key === '2'
            ? '7d'
            : e.key === '3'
              ? '30d'
              : e.key === '4'
                ? '90d'
                : null;
      if (!next) return;
      e.preventDefault();
      setSearchParams(
        (prev) => {
          const params = new URLSearchParams(prev);
          if (next === '7d') params.delete('range');
          else params.set('range', next);
          return params;
        },
        { replace: true },
      );
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [activeTab, analyticsDisabledByServer, capabilitiesQuery.isError, setSearchParams]);

  function handleChangeRange(nextRange: StatsRange) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (nextRange === '7d') next.delete('range');
        else next.set('range', nextRange);
        return next;
      },
      { replace: true },
    );
  }

  async function handleToggleDisable() {
    if (!link) return;
    const nextDisabled = link.status !== 'disabled';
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
    }
  }

  async function handleConfirmDelete() {
    if (!link) return;
    const deletedCode = link.code;
    try {
      await deleteLink.mutateAsync(deletedCode);
      toast.success(`已将 /r/${deletedCode} 移入回收站`, {
        action: {
          label: '撤销',
          onClick: () => {
            void restoreLink
              .mutateAsync(deletedCode)
              .then(() => {
                toast.success(`已撤销删除，/r/${deletedCode} 已恢复`);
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
                    <h1 className="min-w-0 text-xl tracking-tight">
                      <ShortLinkLabel code={code} publicBaseUrl={publicBaseUrl} />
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
                        <span className="shrink-0 whitespace-nowrap text-muted-foreground">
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
                          if (analyticsEnabled) {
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
                        className="inline-flex h-9 cursor-pointer items-center gap-2 rounded-lg border-[1.25px] border-ink/80 bg-card px-2.5 text-xs font-medium text-ink transition-colors hover:bg-paper-warm/50 select-none"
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
            {capabilitiesQuery.isError ? (
              <ErrorAlert
                message={`功能状态加载失败：${getErrorMessage(capabilitiesQuery.error)}`}
                error={capabilitiesQuery.error}
                onRetry={() => void capabilitiesQuery.refetch()}
              />
            ) : analyticsDisabledByServer ? (
              <EmptyState
                icon={BarChart3}
                illustration={<CourierCat pose="shield" />}
                title="访问统计暂未开启"
                description="当前工作空间尚未开启访问统计功能，如需启用请联系管理员。"
              />
            ) : (
              <>
                {statsQuery.isError && (
                  <ErrorAlert
                    message={`加载统计失败：${getErrorMessage(statsQuery.error)}`}
                    error={statsQuery.error}
                    onRetry={() => void statsQuery.refetch()}
                  />
                )}

                {statsQuery.isPending ? (
                  <div className="space-y-4">
                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
                      <Skeleton className="h-24 rounded-2xl" />
                      <Skeleton className="h-24 rounded-2xl" />
                      <Skeleton className="h-24 rounded-2xl" />
                    </div>
                    <Skeleton className="h-72 rounded-2xl" />
                  </div>
                ) : statsQuery.data ? (
                  (() => {
                    const stats = statsQuery.data;
                    const displayedRangeClicks = hideBots
                      ? Math.max(0, stats.range_clicks - stats.range_bot_clicks)
                      : stats.range_clicks;
                    const chartDailyClicks = (stats.clicks ?? []).map((item) => ({
                      day: item.day,
                      clicks: hideBots ? Math.max(0, item.clicks - item.bot_clicks) : item.clicks,
                    }));
                    const chartHourlyClicks = (stats.hourly_clicks ?? []).map((item) => ({
                      hour: item.hour,
                      clicks: hideBots ? Math.max(0, item.clicks - item.bot_clicks) : item.clicks,
                    }));
                    const visibleDevices = stats.devices
                      .filter((d) => !(hideBots && d.device === 'bot'))
                      .slice()
                      .sort((a, b) => b.clicks - a.clicks);

                    return (
                      <>
                        <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
                          <Card className="min-w-0">
                            <CardHeader className="flex-row items-center justify-between pb-1">
                              <CardDescription className="text-xs font-medium text-ink-secondary">
                                历史总点击
                              </CardDescription>
                              <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-yellow/75 text-ink">
                                <MousePointerClick className="size-3.5" />
                              </span>
                            </CardHeader>
                            <CardContent>
                              <span className="hl-swipe-yellow inline-block px-1 font-mono text-2xl font-bold tabular-nums text-ink">
                                {formatNumber(stats.total_clicks)}
                              </span>
                            </CardContent>
                          </Card>
                          <Card className="min-w-0">
                            <CardHeader className="flex-row items-center justify-between pb-1">
                              <CardDescription className="text-xs font-medium text-ink-secondary">
                                {RANGE_DISPLAY_LABEL[range]}点击
                              </CardDescription>
                              <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-mint/80 text-ink">
                                <TrendingUp className="size-3.5" />
                              </span>
                            </CardHeader>
                            <CardContent>
                              <span className="hl-swipe-mint inline-block px-1 font-mono text-2xl font-bold tabular-nums text-ink">
                                {formatNumber(displayedRangeClicks)}
                              </span>
                              {stats.range_bot_clicks > 0 && (
                                <p className="mt-1 text-xs text-muted-foreground">
                                  {hideBots
                                    ? `已过滤 ${formatNumber(stats.range_bot_clicks)} 次爬虫访问`
                                    : `含 ${formatNumber(stats.range_bot_clicks)} 次爬虫访问`}
                                </p>
                              )}
                            </CardContent>
                          </Card>
                          <Card className="min-w-0">
                            <CardHeader className="flex-row items-center justify-between pb-1">
                              <CardDescription className="flex items-center gap-1 text-xs font-medium text-ink-secondary">
                                {range === '24h'
                                  ? '近 24 小时访客'
                                  : `${RANGE_DISPLAY_LABEL[range]}访客`}
                                <Tooltip>
                                  <TooltipTrigger asChild>
                                    <button
                                      type="button"
                                      aria-label="独立访客口径说明"
                                      className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                                    >
                                      <Info className="size-3.5" />
                                    </button>
                                  </TooltipTrigger>
                                  <TooltipContent>
                                    每日按独立访客匿名去重后累加（已自动排除爬虫访问）；同一访客在不同
                                    UTC 日期访问会分别计入。
                                  </TooltipContent>
                                </Tooltip>
                              </CardDescription>
                              <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-peach/70 text-ink">
                                <Users className="size-3.5" />
                              </span>
                            </CardHeader>
                            <CardContent>
                              <span className="hl-swipe-peach inline-block px-1 font-mono text-2xl font-bold tabular-nums text-ink">
                                {formatNumber(stats.unique_visitors)}
                              </span>
                            </CardContent>
                          </Card>
                        </div>

                        <Card className="min-w-0">
                          <CardHeader className="flex-row flex-wrap items-center justify-between gap-4">
                            <CardTitle className="flex items-center gap-1.5">
                              访问趋势
                              <Tooltip>
                                <TooltipTrigger asChild>
                                  <button
                                    type="button"
                                    aria-label="趋势统计口径说明"
                                    className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                                  >
                                    <Info className="size-3.5" />
                                  </button>
                                </TooltipTrigger>
                                <TooltipContent>
                                  {stats.granularity === 'hour'
                                    ? '趋势图按本地整点小时统计；访客数、来源、国家/地区与访问环境按所覆盖 UTC 自然日口径聚合（已自动排除爬虫，设备栏单独统计）。'
                                    : '按每日零点（UTC）统计；独立访客、来源、国家/地区与系统/浏览器/访问方式口径已自动排除爬虫，设备栏单独统计。'}
                                </TooltipContent>
                              </Tooltip>
                            </CardTitle>
                            <CourierCat
                              pose="analytics"
                              className="hidden h-11 w-14 shrink-0 sm:block"
                            />
                          </CardHeader>
                          <CardContent>
                            <AreaTrendChart
                              shortUrl={fullShortUrl}
                              granularity={stats.granularity}
                              clicks={chartDailyClicks}
                              hourlyClicks={chartHourlyClicks}
                              visitors={stats.daily_visitors}
                            />
                          </CardContent>
                        </Card>

                        <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
                          <Card className="min-w-0">
                            <CardHeader>
                              <CardTitle>主要来源网站</CardTitle>
                            </CardHeader>
                            <CardContent>
                              <BreakdownBarList
                                tone="mint"
                                emptyText="该时间范围内暂无来源记录。"
                                items={stats.referrers.map((r) => ({
                                  key: r.referrer,
                                  label: formatReferrerLabel(r.referrer),
                                  count: r.clicks,
                                  icon: Globe,
                                }))}
                              />
                            </CardContent>
                          </Card>

                          <Card className="min-w-0">
                            <CardHeader>
                              <CardTitle>主要国家 / 地区</CardTitle>
                            </CardHeader>
                            <CardContent>
                              <CountryStampGrid
                                columns={2}
                                emptyText="该时间范围内暂无国家或地区记录。"
                                items={stats.countries.map((c) => ({
                                  code: c.country,
                                  label: formatCountryLabel(c.country),
                                  clicks: c.clicks,
                                }))}
                              />
                            </CardContent>
                          </Card>
                        </div>

                        <Card>
                          <CardHeader className="flex-row flex-wrap items-center justify-between gap-2">
                            <CardTitle>访问环境分布</CardTitle>
                            <SegmentedControl<EnvDimTab>
                              ariaLabel="切换访问环境维度"
                              value={dimTab}
                              onChange={setDimTab}
                              options={[
                                { value: 'devices', label: '设备' },
                                { value: 'os', label: '系统' },
                                { value: 'browsers', label: '浏览器' },
                                { value: 'triggers', label: '访问方式' },
                              ]}
                            />
                          </CardHeader>
                          <CardContent>
                            {dimTab === 'devices' ? (
                              <PaperDonutChart
                                centerLabel="分布合计"
                                emptyText="该时间范围内暂无设备分布数据。"
                                items={visibleDevices.map((d) => ({
                                  key: d.device,
                                  label: formatDeviceLabel(d.device),
                                  value: d.clicks,
                                  icon: getDeviceIcon(d.device),
                                }))}
                              />
                            ) : dimTab === 'os' ? (
                              <PaperDonutChart
                                centerLabel="分布合计"
                                emptyText="该时间范围内暂无操作系统分布数据。"
                                items={stats.os
                                  .slice()
                                  .sort((a, b) => b.clicks - a.clicks)
                                  .map((item) => ({
                                    key: item.os,
                                    label: formatOSLabel(item.os),
                                    value: item.clicks,
                                    icon: getOSIcon(item.os),
                                  }))}
                              />
                            ) : dimTab === 'browsers' ? (
                              <PaperDonutChart
                                centerLabel="分布合计"
                                emptyText="该时间范围内暂无浏览器分布数据。"
                                items={stats.browsers.map((b) => ({
                                  key: b.browser,
                                  label: formatBrowserLabel(b.browser),
                                  value: b.clicks,
                                  icon: getBrowserIcon(b.browser),
                                }))}
                              />
                            ) : (
                              <TriggerSplitCard
                                emptyText="该时间范围内暂无访问方式数据。"
                                items={stats.triggers
                                  .slice()
                                  .sort((a, b) => b.clicks - a.clicks)
                                  .map((tr) => ({
                                    key: tr.trigger,
                                    label: formatTriggerLabel(tr.trigger),
                                    clicks: tr.clicks,
                                  }))}
                              />
                            )}
                          </CardContent>
                        </Card>
                      </>
                    );
                  })()
                ) : null}
              </>
            )}
          </TabsContent>

          <TabsContent value="history" className="space-y-4">
            {!auditAllowed ? (
              <EmptyState
                icon={Lock}
                illustration={<CourierCat pose="shield" />}
                title="仅所有者与管理员可查看操作历史"
                description={`你在「${org.name}」的当前角色是 ${ROLE_LABELS[org.role]}，无权查看该短链的审计操作轨迹。`}
              />
            ) : (
              <>
                <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border-soft bg-paper-warm/50 px-3.5 py-2.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <SegmentedControl<HistoryWindow>
                      ariaLabel="操作历史时间范围"
                      size="sm"
                      value={historyRange}
                      onChange={setHistoryRange}
                      options={[
                        { value: '30d', label: '近 30 天' },
                        { value: '90d', label: '近 90 天' },
                        { value: '180d', label: '近 180 天' },
                      ]}
                    />

                    <Select
                      value={historyAction}
                      onValueChange={(next) => setHistoryAction(next as AuditAction | '')}
                    >
                      <SelectTrigger aria-label="筛选短链操作">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="">全部短链操作</SelectItem>
                        {LINK_ACTIONS.map((act) => (
                          <SelectItem key={act} value={act}>
                            {ACTION_META[act].label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>

                  <div className="flex items-center gap-2">
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <Button
                          variant="outline"
                          size="sm"
                          aria-label="刷新操作历史"
                          disabled={historyQuery.isFetching}
                          onClick={() => void historyQuery.refetch()}
                          className="px-2.5"
                        >
                          <RefreshCw
                            className={cn('size-3.5', historyQuery.isFetching && 'animate-spin')}
                          />
                        </Button>
                      </TooltipTrigger>
                      <TooltipContent>刷新操作历史</TooltipContent>
                    </Tooltip>
                    <Link
                      to={fullAuditHref}
                      className="inline-flex h-8 items-center gap-1.5 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-all hover:border-ink hover:bg-paper-warm"
                    >
                      在审计日志中查看
                      <ExternalLink className="size-3" />
                    </Link>
                  </div>
                </div>

                {historyQuery.isError && (
                  <ErrorAlert
                    message={`加载操作历史失败：${getErrorMessage(historyQuery.error)}`}
                    error={historyQuery.error}
                    onRetry={() => void historyQuery.refetch()}
                  />
                )}

                {historyQuery.isPending ? (
                  <div className="space-y-2.5">
                    <Skeleton className="h-[74px] w-full rounded-2xl" />
                    <Skeleton className="h-[74px] w-full rounded-2xl" />
                  </div>
                ) : !historyQuery.isError && historyEvents.length === 0 ? (
                  <EmptyState
                    icon={ScrollText}
                    illustration={<CourierCat pose="empty" />}
                    title="该时间窗内暂无操作记录"
                    description="可尝试切换到近 90 天 / 近 180 天，或前往完整审计日志页自定义更早时间段。"
                    action={
                      historyAction ? (
                        <Button variant="outline" onClick={() => setHistoryAction('')}>
                          清除操作筛选
                        </Button>
                      ) : undefined
                    }
                  />
                ) : (
                  <AuditTimeline
                    orgId={org.id}
                    events={historyEvents}
                    hideTarget
                    hasNextPage={historyQuery.hasNextPage}
                    isFetchingNextPage={historyQuery.isFetchingNextPage}
                    onLoadMore={() => void historyQuery.fetchNextPage()}
                  />
                )}
              </>
            )}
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
        />
      )}

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={`移入回收站 /r/${code}？`}
        description="移入回收站后该短链将立即停止跳转并保留 30 天，期间可随时恢复且历史统计不会丢失（不返还本月创建配额）。"
        confirmLabel="移入回收站"
        pending={deleteLink.isPending}
        onConfirm={handleConfirmDelete}
      />
    </div>
  );
}
