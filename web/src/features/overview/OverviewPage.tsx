import { useEffect, useState } from 'react';
import {
  Activity,
  BarChart3,
  Bot,
  Compass,
  Globe,
  HelpCircle,
  Info,
  Link2,
  Monitor,
  MousePointerClick,
  RefreshCw,
  Smartphone,
  Tablet,
  Terminal,
  TrendingDown,
  TrendingUp,
  UserCheck,
  Users,
} from 'lucide-react';
import { useSearchParams } from 'react-router';
import { useCurrentOrg } from '@/app/org-context';
import { CountryStampGrid } from '@/components/CountryStampGrid';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
import { PaperDonutChart } from '@/components/PaperDonutChart';
import { TriggerSplitCard } from '@/components/TriggerSplitCard';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Switch } from '@/components/ui/switch';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { useCapabilities } from '@/features/auth/api';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';
import { useDocumentTitle } from '@/lib/use-document-title';
import { type OverviewRange, parseOverviewRange, rangeToDays, useOrgOverview } from './api';
import { ComparisonTrendChart } from './ComparisonTrendChart';
import { DimensionBreakdownCard } from './DimensionBreakdownCard';
import {
  computeChangePct,
  formatBrowserLabel,
  formatChangePct,
  formatCountryLabel,
  formatDeviceLabel,
  formatOSLabel,
  formatReferrerLabel,
  formatTriggerLabel,
} from './overview-labels';
import { TagAnalyticsCard } from './TagAnalyticsCard';
import { TopLinksCard } from './TopLinksCard';

type EnvDimTab = 'devices' | 'browsers' | 'os';

const RANGE_LABELS: Record<OverviewRange, string> = {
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

function GrowthPill({ pct }: { pct: number | undefined }) {
  if (pct === undefined) {
    return (
      <Badge variant="secondary" className="text-xs font-normal">
        暂无上期基线
      </Badge>
    );
  }
  const positive = pct >= 0;
  const Icon = positive ? TrendingUp : TrendingDown;
  return (
    <Badge
      variant={positive ? 'success' : 'destructive'}
      className="gap-1 font-mono text-xs tabular-nums"
    >
      <Icon className="size-3" />
      {formatChangePct(pct)}
    </Badge>
  );
}

export function OverviewPage() {
  const { org } = useCurrentOrg();
  const [searchParams, setSearchParams] = useSearchParams();
  const range = parseOverviewRange(searchParams.get('range'));
  const days = rangeToDays(range);

  const [hideBots, setHideBots] = useState(false);
  const [dimTab, setDimTab] = useState<EnvDimTab>('devices');

  useDocumentTitle(`数据概览 · ${org.name}`);

  const capabilitiesQuery = useCapabilities();
  const publicBaseUrl = capabilitiesQuery.data?.public_base_url;
  const analyticsEnabled = capabilitiesQuery.isSuccess && capabilitiesQuery.data.features.analytics;
  const analyticsDisabledByServer =
    capabilitiesQuery.isSuccess && !capabilitiesQuery.data.features.analytics;

  const overviewQuery = useOrgOverview(org.id, days, analyticsEnabled);
  const isRefreshing =
    capabilitiesQuery.isFetching || (analyticsEnabled && overviewQuery.isFetching);

  // 支持数字键 1 / 2 / 3 快速切换 7 天 / 30 天 / 90 天窗口。
  useEffect(() => {
    if (analyticsDisabledByServer || capabilitiesQuery.isError) return;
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
      const next: OverviewRange | null =
        e.key === '1' ? '7d' : e.key === '2' ? '30d' : e.key === '3' ? '90d' : null;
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
  }, [analyticsDisabledByServer, capabilitiesQuery.isError, setSearchParams]);

  function handleChangeRange(nextRange: OverviewRange) {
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

  return (
    <div className="space-y-6">
      <PageHeader
        title="数据概览"
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="outline"
                  size="sm"
                  aria-label="刷新概览数据"
                  disabled={isRefreshing}
                  onClick={() => {
                    void capabilitiesQuery.refetch();
                    if (analyticsEnabled) {
                      void overviewQuery.refetch();
                    }
                  }}
                  className="px-2.5"
                >
                  <RefreshCw className={cn('size-3.5', isRefreshing && 'animate-spin')} />
                </Button>
              </TooltipTrigger>
              <TooltipContent>刷新概览数据</TooltipContent>
            </Tooltip>
            {analyticsEnabled && (
              <>
                <label
                  htmlFor="overview-hide-bots"
                  className="inline-flex h-9 cursor-pointer items-center gap-2 rounded-lg border-[1.25px] border-ink/80 bg-card px-2.5 text-xs font-medium text-ink transition-colors hover:bg-paper-warm/50 select-none"
                >
                  <Switch
                    id="overview-hide-bots"
                    checked={hideBots}
                    onCheckedChange={setHideBots}
                  />
                  <span>隐藏爬虫</span>
                </label>
                <SegmentedControl<OverviewRange>
                  ariaLabel="概览统计时间窗口"
                  size="md"
                  value={range}
                  onChange={handleChangeRange}
                  options={[
                    { value: '7d', label: '近 7 天' },
                    { value: '30d', label: '近 30 天' },
                    { value: '90d', label: '近 90 天' },
                  ]}
                />
              </>
            )}
          </div>
        }
      />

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
          description="当前工作空间尚未开启访问统计功能，如需启用请联系管理员在服务端开启。"
        />
      ) : (
        <>
          {overviewQuery.isError && (
            <ErrorAlert
              message={`加载组织数据概览失败：${getErrorMessage(overviewQuery.error)}`}
              error={overviewQuery.error}
              onRetry={() => void overviewQuery.refetch()}
            />
          )}

          {overviewQuery.isPending ? (
            <div className="space-y-5" aria-label="正在加载组织数据概览">
              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
              </div>
              <Skeleton className="h-80 rounded-2xl" />
              <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
                <Skeleton className="h-72 rounded-2xl" />
                <Skeleton className="h-72 rounded-2xl" />
              </div>
            </div>
          ) : overviewQuery.data ? (
            (() => {
              const ov = overviewQuery.data;
              const sum = ov.summary;
              const displayedClicks = hideBots
                ? Math.max(0, sum.clicks - sum.bot_clicks)
                : sum.clicks;
              const displayedPrevClicks = hideBots
                ? Math.max(0, sum.previous_clicks - sum.previous_bot_clicks)
                : sum.previous_clicks;
              const clicksChangePct = hideBots
                ? (sum.human_clicks_change_pct ??
                  computeChangePct(displayedClicks, displayedPrevClicks))
                : sum.clicks_change_pct;

              const humanClicks = Math.max(0, sum.clicks - sum.bot_clicks);
              const humanPct =
                sum.clicks > 0 ? Math.round((humanClicks / sum.clicks) * 1000) / 10 : null;
              const prevHumanClicks = Math.max(0, sum.previous_clicks - sum.previous_bot_clicks);
              const prevHumanPct =
                sum.previous_clicks > 0
                  ? Math.round((prevHumanClicks / sum.previous_clicks) * 1000) / 10
                  : null;

              const visibleDevices = ov.dimensions.devices.filter(
                (d) => !(hideBots && d.value === 'bot'),
              );
              const botDeviceClicks =
                ov.dimensions.devices.find((d) => d.value === 'bot')?.clicks ?? 0;
              const visibleDevicesTotal = hideBots
                ? Math.max(0, ov.dimensions.devices_total - botDeviceClicks)
                : ov.dimensions.devices_total;

              return (
                <>
                  {/* 四大核心 KPI 卡 */}
                  <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
                    <Card className="min-w-0">
                      <CardHeader className="flex-row items-center justify-between pb-1">
                        <CardDescription className="text-xs font-medium text-ink-secondary">
                          {hideBots
                            ? `${RANGE_LABELS[range]}真人点击`
                            : `${RANGE_LABELS[range]}总点击`}
                        </CardDescription>
                        <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-yellow/75 text-ink">
                          <MousePointerClick className="size-3.5" />
                        </span>
                      </CardHeader>
                      <CardContent className="space-y-2">
                        <div className="flex flex-wrap items-baseline justify-between gap-2">
                          <span className="hl-swipe-yellow inline-block px-1 font-mono text-2xl font-bold tabular-nums text-ink">
                            {formatNumber(displayedClicks)}
                          </span>
                          <GrowthPill pct={clicksChangePct} />
                        </div>
                        <p className="text-xs text-muted-foreground">
                          上期 {formatNumber(displayedPrevClicks)}
                          {sum.bot_clicks > 0
                            ? hideBots
                              ? ` · 已过滤 ${formatNumber(sum.bot_clicks)} 次爬虫`
                              : ` · 含 ${formatNumber(sum.bot_clicks)} 次爬虫`
                            : ''}
                        </p>
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader className="flex-row items-center justify-between pb-1">
                        <CardDescription className="flex items-center gap-1 text-xs font-medium text-ink-secondary">
                          {RANGE_LABELS[range]}独立访客 (UV)
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="组织独立访客口径说明"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              每日按访客在全组织内跨短链去重后按天累加（已自动排除爬虫流量）。
                            </TooltipContent>
                          </Tooltip>
                        </CardDescription>
                        <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-mint/80 text-ink">
                          <Users className="size-3.5" />
                        </span>
                      </CardHeader>
                      <CardContent className="space-y-2">
                        <div className="flex flex-wrap items-baseline justify-between gap-2">
                          <span className="hl-swipe-mint inline-block px-1 font-mono text-2xl font-bold tabular-nums text-ink">
                            {formatNumber(sum.unique_visitors)}
                          </span>
                          <GrowthPill pct={sum.unique_visitors_change_pct} />
                        </div>
                        <p className="text-xs text-muted-foreground">
                          上期（{ov.previous_from.slice(5)} ~ {ov.previous_to.slice(5)}）：
                          {formatNumber(sum.previous_unique_visitors)}
                        </p>
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader className="flex-row items-center justify-between pb-1">
                        <CardDescription className="text-xs font-medium text-ink-secondary">
                          活跃短链数
                        </CardDescription>
                        <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-hl-peach/70 text-ink">
                          <Link2 className="size-3.5" />
                        </span>
                      </CardHeader>
                      <CardContent className="space-y-2">
                        <div className="flex items-baseline gap-1.5 font-mono tabular-nums">
                          <span className="hl-swipe-peach inline-block px-1 text-2xl font-bold text-ink">
                            {formatNumber(sum.active_links)}
                          </span>
                          <span className="text-xs text-muted-foreground">
                            / {formatNumber(sum.total_links)} 条在库
                          </span>
                        </div>
                        <p className="text-xs text-muted-foreground">
                          停用 {formatNumber(sum.disabled_links)} · 过期{' '}
                          {formatNumber(sum.expired_links)} · 封禁 {formatNumber(sum.banned_links)}
                        </p>
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader className="flex-row items-center justify-between pb-1">
                        <CardDescription className="flex items-center gap-1 text-xs font-medium text-ink-secondary">
                          真人访问占比
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="真人访问占比说明"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              {RANGE_LABELS[range]}
                              内真实访客（薄荷绿）与已知爬虫/抓取器（蜜桃橘）点击占比。
                            </TooltipContent>
                          </Tooltip>
                        </CardDescription>
                        <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-paper-warm text-ink">
                          <UserCheck className="size-3.5" />
                        </span>
                      </CardHeader>
                      <CardContent className="space-y-2">
                        <div className="flex items-baseline justify-between gap-2 font-mono tabular-nums">
                          <span className="text-2xl font-bold leading-none text-ink">
                            {humanPct !== null ? `${humanPct}%` : '—'}
                          </span>
                          {prevHumanPct !== null && (
                            <span className="text-xs text-muted-foreground">
                              上期 {prevHumanPct}%
                            </span>
                          )}
                        </div>
                        <div className="flex h-2.5 overflow-hidden rounded-full border border-ink bg-paper-warm">
                          {sum.clicks > 0 && (
                            <>
                              <div
                                className="h-full hachure-mint transition-all"
                                style={{ width: `${humanPct ?? 0}%` }}
                              />
                              {sum.bot_clicks > 0 && (
                                <div className="h-full flex-1 hachure-amber border-l border-ink/70 transition-all" />
                              )}
                            </>
                          )}
                        </div>
                        <p className="text-xs text-muted-foreground">
                          {sum.clicks > 0
                            ? `真人 ${formatNumber(humanClicks)} · 爬虫 ${formatNumber(sum.bot_clicks)}`
                            : '暂无点击记录'}
                        </p>
                      </CardContent>
                    </Card>
                  </div>

                  {/* 组织级对比趋势图 */}
                  <Card className="min-w-0">
                    <CardHeader className="flex-row flex-wrap items-center justify-between gap-4">
                      <div>
                        <CardTitle className="flex items-center gap-2">
                          <Activity className="size-4 text-ink-secondary" />
                          组织访问趋势对比
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="组织趋势图统计口径"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              按 UTC 自然日对齐（虚线末端表示当日统计中）；开启 90 天窗口时，90
                              天前的对比周期若已过期淘汰则自然按 0 展示。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                        <CardDescription className="text-xs">
                          {ov.from} ~ {ov.to}（对比 {ov.previous_from} ~ {ov.previous_to}）
                        </CardDescription>
                      </div>
                      <CourierCat pose="analytics" className="hidden h-11 w-14 shrink-0 sm:block" />
                    </CardHeader>
                    <CardContent>
                      <ComparisonTrendChart orgId={org.id} daily={ov.daily} hideBots={hideBots} />
                    </CardContent>
                  </Card>

                  {/* Top 5 热门短链 + 标签维度聚合（顶部对齐） */}
                  <div className="grid grid-cols-1 items-start gap-6 lg:grid-cols-2">
                    <Card className="min-w-0">
                      <CardHeader>
                        <CardTitle>Top 热门短链</CardTitle>
                      </CardHeader>
                      <CardContent>
                        <TopLinksCard
                          orgId={org.id}
                          items={ov.top_links}
                          hideBots={hideBots}
                          totalClicks={displayedClicks}
                          publicBaseUrl={publicBaseUrl}
                        />
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader>
                        <CardTitle className="flex items-center gap-1.5">
                          按标签聚合表现
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="标签聚合说明"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              单条短链可绑定多个标签，点击会同时计入所属标签；点击条目可跳转到对应筛选列表。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                      </CardHeader>
                      <CardContent>
                        <TagAnalyticsCard
                          orgId={org.id}
                          tags={ov.tags}
                          untagged={ov.untagged}
                          hideBots={hideBots}
                        />
                      </CardContent>
                    </Card>
                  </div>

                  {/* 来源域名（轨道条） + 设备/客户端分布（纸墨环形图） */}
                  <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
                    <Card className="min-w-0">
                      <CardHeader>
                        <CardTitle className="flex items-center gap-1.5">
                          Top 来源域名
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="来源域名统计口径"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              已自动排除爬虫流量，以组织全部来源点击为占比分母。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                      </CardHeader>
                      <CardContent>
                        <DimensionBreakdownCard
                          tone="mint"
                          emptyText="该时间范围内暂无来源记录。"
                          total={ov.dimensions.referrers_total}
                          items={ov.dimensions.referrers.map((r) => ({
                            key: r.value,
                            label: formatReferrerLabel(r.value),
                            clicks: r.clicks,
                            previousClicks: r.previous_clicks,
                            icon: Globe,
                          }))}
                        />
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader className="flex-row flex-wrap items-center justify-between gap-2">
                        <CardTitle className="flex items-center gap-1.5">
                          设备与客户端分布
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="设备与客户端口径说明"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              浏览器与系统维度已自动排除爬虫流量；设备维度包含爬虫占比，可通过顶部「隐藏爬虫」过滤。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                        <SegmentedControl<EnvDimTab>
                          ariaLabel="切换设备与客户端维度"
                          value={dimTab}
                          onChange={setDimTab}
                          options={[
                            { value: 'devices', label: '设备' },
                            { value: 'browsers', label: '浏览器' },
                            { value: 'os', label: '系统' },
                          ]}
                        />
                      </CardHeader>
                      <CardContent>
                        {dimTab === 'devices' ? (
                          <PaperDonutChart
                            centerLabel="分布合计"
                            emptyText="该时间范围内暂无设备分布数据。"
                            total={visibleDevicesTotal}
                            items={visibleDevices
                              .slice()
                              .sort((a, b) => b.clicks - a.clicks)
                              .map((d) => ({
                                key: d.value,
                                label: formatDeviceLabel(d.value),
                                value: d.clicks,
                                previousValue: d.previous_clicks,
                                icon: getDeviceIcon(d.value),
                              }))}
                          />
                        ) : dimTab === 'browsers' ? (
                          <PaperDonutChart
                            centerLabel="分布合计"
                            emptyText="该时间范围内暂无浏览器分布数据。"
                            total={ov.dimensions.browsers_total}
                            items={ov.dimensions.browsers.map((b) => ({
                              key: b.value,
                              label: formatBrowserLabel(b.value),
                              value: b.clicks,
                              previousValue: b.previous_clicks,
                              icon: getBrowserIcon(b.value),
                            }))}
                          />
                        ) : (
                          <PaperDonutChart
                            centerLabel="分布合计"
                            emptyText="该时间范围内暂无操作系统分布数据。"
                            total={ov.dimensions.os_total}
                            items={ov.dimensions.os
                              .slice()
                              .sort((a, b) => b.clicks - a.clicks)
                              .map((item) => ({
                                key: item.value,
                                label: formatOSLabel(item.value),
                                value: item.clicks,
                                previousValue: item.previous_clicks,
                                icon: getOSIcon(item.value),
                              }))}
                          />
                        )}
                      </CardContent>
                    </Card>
                  </div>

                  {/* 国家/地区分布（左 2 列邮戳格） + 访问方式分布（右直达 vs 扫码） */}
                  <div className="grid grid-cols-1 items-start gap-6 lg:grid-cols-2">
                    <Card className="min-w-0">
                      <CardHeader>
                        <CardTitle className="flex items-center gap-1.5">
                          主要国家 / 地区分布
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="国家地区口径说明"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              已自动排除爬虫流量，按访客 IP 归属地聚合统计。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                      </CardHeader>
                      <CardContent>
                        <CountryStampGrid
                          columns={2}
                          emptyText="该时间范围内暂无国家或地区记录。"
                          total={ov.dimensions.countries_total}
                          items={ov.dimensions.countries.map((c) => ({
                            code: c.value,
                            label: formatCountryLabel(c.value),
                            clicks: c.clicks,
                            previousClicks: c.previous_clicks,
                          }))}
                        />
                      </CardContent>
                    </Card>

                    <Card className="min-w-0">
                      <CardHeader>
                        <CardTitle className="flex items-center gap-1.5">
                          访问方式分布
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label="访问方式统计口径"
                                className="inline-flex text-ink-secondary hover:text-ink cursor-help"
                              >
                                <Info className="size-3.5" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent>
                              对比直接访问短链与扫描 Ori
                              生成二维码（?qr=1）的流量来源（已排除爬虫）。
                            </TooltipContent>
                          </Tooltip>
                        </CardTitle>
                      </CardHeader>
                      <CardContent>
                        <TriggerSplitCard
                          total={ov.dimensions.triggers_total}
                          emptyText="该时间范围内暂无访问方式数据。"
                          items={ov.dimensions.triggers
                            .slice()
                            .sort((a, b) => b.clicks - a.clicks)
                            .map((tr) => ({
                              key: tr.value,
                              label: formatTriggerLabel(tr.value),
                              clicks: tr.clicks,
                              previousClicks: tr.previous_clicks,
                            }))}
                        />
                      </CardContent>
                    </Card>
                  </div>
                </>
              );
            })()
          ) : null}
        </>
      )}
    </div>
  );
}
