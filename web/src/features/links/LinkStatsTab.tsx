import { useState } from 'react';
import type { UseQueryResult } from '@tanstack/react-query';
import {
  BarChart3,
  Bot,
  Compass,
  Globe,
  HelpCircle,
  Info,
  Monitor,
  MousePointerClick,
  Smartphone,
  Tablet,
  Terminal,
  TrendingUp,
  Users,
} from 'lucide-react';
import { CountryStampGrid } from '@/components/CountryStampGrid';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PaperDonutChart } from '@/components/PaperDonutChart';
import { TriggerSplitCard } from '@/components/TriggerSplitCard';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { Skeleton } from '@/components/ui/skeleton';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import type { Capabilities } from '@/features/auth/api';
import { getErrorMessage } from '@/lib/api-client';
import { formatNumber } from '@/lib/format';
import type { LinkStats, StatsCustomWindow, StatsPresetRange, StatsRange } from './api';
import { AreaTrendChart } from './AreaTrendChart';
import { BreakdownBarList } from './BreakdownBarList';
import {
  formatBrowserLabel,
  formatCountryLabel,
  formatDeviceLabel,
  formatOSLabel,
  formatReferrerLabel,
  formatTriggerLabel,
} from './link-labels';

type EnvDimTab = 'devices' | 'os' | 'browsers' | 'triggers';

const RANGE_DISPLAY_LABEL: Record<StatsPresetRange, string> = {
  '24h': '近 24 小时',
  '7d': '近 7 天',
  '30d': '近 30 天',
  '90d': '近 90 天',
};

function resolveRangeDisplayLabel(range: StatsRange, customWindow?: StatsCustomWindow): string {
  if (range !== 'custom') return RANGE_DISPLAY_LABEL[range];
  if (customWindow && customWindow.from && customWindow.from === customWindow.to) {
    return '所选日期';
  }
  return '所选区间';
}

function formatCustomWindowBadge(customWindow?: StatsCustomWindow): string | null {
  if (!customWindow || !customWindow.from || !customWindow.to) return null;
  if (customWindow.from === customWindow.to) {
    return `${customWindow.from} (UTC)`;
  }
  return `${customWindow.from} 至 ${customWindow.to} (UTC)`;
}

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

interface LinkStatsTabProps {
  capabilitiesQuery: UseQueryResult<Capabilities>;
  statsQuery: UseQueryResult<LinkStats>;
  analyticsDisabledByServer: boolean;
  range: StatsRange;
  customWindow?: StatsCustomWindow;
  customRangeError?: string | null;
  hideBots: boolean;
  fullShortUrl: string;
}

export function LinkStatsTab({
  capabilitiesQuery,
  statsQuery,
  analyticsDisabledByServer,
  range,
  customWindow,
  customRangeError,
  hideBots,
  fullShortUrl,
}: LinkStatsTabProps) {
  const [dimTab, setDimTab] = useState<EnvDimTab>('devices');

  if (capabilitiesQuery.isError) {
    return (
      <ErrorAlert
        message={`功能状态加载失败：${getErrorMessage(capabilitiesQuery.error)}`}
        error={capabilitiesQuery.error}
        onRetry={() => void capabilitiesQuery.refetch()}
      />
    );
  }

  if (analyticsDisabledByServer) {
    return (
      <EmptyState
        icon={BarChart3}
        illustration={<CourierCat pose="shield" />}
        title="访问统计暂未开启"
        description="当前工作空间尚未开启访问统计功能，如需启用请联系管理员。"
      />
    );
  }

  const stats = statsQuery.data;
  const rangeLabel = resolveRangeDisplayLabel(range, customWindow);
  const customBadge =
    range === 'custom' && !customRangeError ? formatCustomWindowBadge(customWindow) : null;
  const displayedRangeClicks = stats
    ? hideBots
      ? Math.max(0, stats.range_clicks - stats.range_bot_clicks)
      : stats.range_clicks
    : 0;
  const chartDailyClicks = (stats?.clicks ?? []).map((item) => ({
    day: item.day,
    clicks: hideBots ? Math.max(0, item.clicks - item.bot_clicks) : item.clicks,
  }));
  const chartHourlyClicks = (stats?.hourly_clicks ?? []).map((item) => ({
    hour: item.hour,
    clicks: hideBots ? Math.max(0, item.clicks - item.bot_clicks) : item.clicks,
  }));
  const visibleDevices = (stats?.devices ?? [])
    .filter((d) => !(hideBots && d.device === 'bot'))
    .slice()
    .sort((a, b) => b.clicks - a.clicks);

  return (
    <>
      {statsQuery.isError && (
        <ErrorAlert
          message={`加载统计失败：${getErrorMessage(statsQuery.error)}`}
          error={statsQuery.error}
          onRetry={() => void statsQuery.refetch()}
        />
      )}

      {statsQuery.isPending && !customRangeError ? (
        <div className="space-y-4">
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
            <Skeleton className="h-24 rounded-2xl" />
            <Skeleton className="h-24 rounded-2xl" />
            <Skeleton className="h-24 rounded-2xl" />
          </div>
          <Skeleton className="h-72 rounded-2xl" />
        </div>
      ) : stats ? (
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
                  {rangeLabel}点击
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
                  {rangeLabel}访客
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        aria-label="独立访客口径说明"
                        className="inline-flex cursor-help text-ink-secondary hover:text-ink"
                      >
                        <Info className="size-3.5" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent>
                      每日按独立访客匿名去重后累加（已自动排除爬虫访问）；同一访客在不同 UTC
                      日期访问会分别计入。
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
              <CardTitle className="flex flex-wrap items-center gap-2">
                <span>访问趋势</span>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <button
                      type="button"
                      aria-label="趋势统计口径说明"
                      className="inline-flex cursor-help text-ink-secondary hover:text-ink"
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
                {customBadge && (
                  <span className="rounded-md border border-ink/40 bg-paper-warm px-2 py-0.5 font-mono text-xs font-normal tabular-nums text-ink-secondary">
                    {customBadge}
                  </span>
                )}
              </CardTitle>
              <CourierCat pose="analytics" className="hidden h-11 w-14 shrink-0 sm:block" />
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
      ) : null}
    </>
  );
}
