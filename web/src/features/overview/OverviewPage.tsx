import { useState } from 'react';
import {
  Activity,
  BarChart3,
  Bot,
  Compass,
  Gauge,
  Globe,
  HelpCircle,
  Info,
  Link2,
  MapPin,
  Monitor,
  MousePointerClick,
  QrCode,
  RefreshCw,
  Smartphone,
  Tablet,
  Terminal,
  TrendingDown,
  TrendingUp,
  Users,
} from 'lucide-react';
import { useSearchParams } from 'react-router';
import { useCurrentOrg } from '@/app/org-context';
import { CourierCat } from '@/components/CourierCat';
import { EmptyState } from '@/components/EmptyState';
import { ErrorAlert } from '@/components/ErrorAlert';
import { PageHeader } from '@/components/PageHeader';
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

type EnvDimTab = 'devices' | 'browsers' | 'os' | 'triggers';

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

function getTriggerIcon(trigger: string) {
  return trigger === 'qr' ? QrCode : MousePointerClick;
}

function GrowthPill({ pct }: { pct: number | undefined }) {
  if (pct === undefined) {
    return (
      <Badge variant="secondary" className="text-[11px] font-normal">
        暂无上期基线
      </Badge>
    );
  }
  const positive = pct >= 0;
  const Icon = positive ? TrendingUp : TrendingDown;
  return (
    <Badge
      variant={positive ? 'success' : 'destructive'}
      className="gap-1 font-mono text-[11px] tabular-nums"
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
        description={`查看「${org.name}」在${RANGE_LABELS[range]}的点击走势、热门短链、标签效果与访客来源分布。`}
        actions={
          <div className="flex flex-wrap items-center gap-2">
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
            >
              <RefreshCw className={cn('size-3.5', isRefreshing && 'animate-spin')} />
              刷新
            </Button>
            {!analyticsDisabledByServer && !capabilitiesQuery.isError && (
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
          description="当前工作空间尚未开启访问统计功能，如需启用请联系管理员开启 FEATURE_ANALYTICS。"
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
              <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
                <Skeleton className="h-32 rounded-2xl" />
              </div>
              <Skeleton className="h-80 rounded-2xl" />
              <div className="grid gap-6 lg:grid-cols-2">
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

              const quotaDisabled = sum.link_quota === 0;
              const quotaExceeded = !quotaDisabled && sum.link_usage >= sum.link_quota;
              const quotaPct = quotaDisabled
                ? 100
                : Math.min(100, Math.round((sum.link_usage / sum.link_quota) * 100));
              const quotaNearLimit = !quotaDisabled && !quotaExceeded && quotaPct >= 80;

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
                  <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
                    <Card>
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
                        <p className="text-[11px] text-muted-foreground">
                          上期 {formatNumber(displayedPrevClicks)}
                          {sum.bot_clicks > 0
                            ? hideBots
                              ? ` · 已过滤 ${formatNumber(sum.bot_clicks)} 次爬虫`
                              : ` · 含 ${formatNumber(sum.bot_clicks)} 次爬虫`
                            : ''}
                        </p>
                      </CardContent>
                    </Card>

                    <Card>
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
                              每日按访客在全组织内跨短链去重后按天累加（已自动排除机器人流量）。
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
                        <p className="text-[11px] text-muted-foreground">
                          对比上期（{ov.previous_from.slice(5)} ~ {ov.previous_to.slice(5)}）：
                          {formatNumber(sum.previous_unique_visitors)}
                        </p>
                      </CardContent>
                    </Card>

                    <Card>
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
                        <p className="text-[11px] text-muted-foreground">
                          停用 {formatNumber(sum.disabled_links)} · 过期{' '}
                          {formatNumber(sum.expired_links)} · 封禁 {formatNumber(sum.banned_links)}
                        </p>
                      </CardContent>
                    </Card>

                    <Card>
                      <CardHeader className="flex-row items-center justify-between pb-1">
                        <CardDescription className="text-xs font-medium text-ink-secondary">
                          本月配额水位
                        </CardDescription>
                        <span className="flex size-7 items-center justify-center rounded-lg border border-ink/50 bg-paper-warm text-ink">
                          <Gauge className="size-3.5" />
                        </span>
                      </CardHeader>
                      <CardContent className="space-y-2">
                        <div className="flex items-baseline justify-between gap-2 font-mono tabular-nums">
                          <span className="text-lg font-bold text-ink">
                            {formatNumber(sum.link_usage)} / {formatNumber(sum.link_quota)}
                          </span>
                          <span
                            className={cn(
                              'text-xs font-bold',
                              quotaDisabled || quotaExceeded
                                ? 'text-stamp-red'
                                : quotaNearLimit
                                  ? 'text-amber-800'
                                  : 'text-emerald-700',
                            )}
                          >
                            {quotaDisabled ? '未开放' : `${quotaPct}%`}
                          </span>
                        </div>
                        <div className="h-2.5 overflow-hidden rounded-full border border-ink bg-paper-warm">
                          <div
                            className={cn(
                              'h-full transition-all',
                              quotaDisabled || quotaExceeded
                                ? 'hachure-red'
                                : quotaNearLimit
                                  ? 'hachure-amber'
                                  : 'hachure-mint',
                            )}
                            style={{ width: `${quotaPct}%` }}
                          />
                        </div>
                        <p className="text-[11px] text-muted-foreground">
                          {quotaDisabled
                            ? '创建配额为 0，请联系平台管理员调整'
                            : quotaExceeded
                              ? '本月创建配额已满，下月 1 日 UTC 重置'
                              : '按 UTC 自然月创建条数计算，删除不返还'}
                        </p>
                      </CardContent>
                    </Card>
                  </div>

                  {/* 组织级对比趋势图 */}
                  <Card>
                    <CardHeader className="flex-row flex-wrap items-center justify-between gap-4">
                      <div>
                        <CardTitle className="flex items-center gap-2">
                          <Activity className="size-4 text-ink-secondary" />
                          组织访问趋势对比
                        </CardTitle>
                        <CardDescription className="text-xs">
                          当期（{ov.from} ~ {ov.to}）对比上期（{ov.previous_from} ~ {ov.previous_to}
                          ）
                        </CardDescription>
                      </div>
                      <div className="flex items-center gap-4">
                        <label
                          htmlFor="overview-hide-bots"
                          className="inline-flex cursor-pointer items-center gap-2 text-xs font-medium text-ink-secondary select-none"
                        >
                          <Switch
                            id="overview-hide-bots"
                            checked={hideBots}
                            onCheckedChange={setHideBots}
                          />
                          <span>隐藏机器人</span>
                        </label>
                        <CourierCat
                          pose="analytics"
                          className="hidden h-11 w-14 shrink-0 sm:block"
                        />
                      </div>
                    </CardHeader>
                    <CardContent className="space-y-3">
                      <ComparisonTrendChart orgId={org.id} daily={ov.daily} hideBots={hideBots} />
                      {ov.days === 90 && (
                        <p className="text-xs text-muted-foreground">
                          注：系统默认保留最近 90 天日统计分区；查看 90 天窗口时，90
                          天前的对比上期分区若已过期淘汰则自然按 0 展示。
                        </p>
                      )}
                    </CardContent>
                  </Card>

                  {/* Top 热门短链 + 标签维度聚合 */}
                  <div className="grid gap-6 lg:grid-cols-2">
                    <Card>
                      <CardHeader>
                        <CardTitle>Top 热门短链</CardTitle>
                        <CardDescription className="text-xs">
                          按{RANGE_LABELS[range]}点击降序排名（不含回收站短链，点击查看单链详情）
                        </CardDescription>
                      </CardHeader>
                      <CardContent>
                        <TopLinksCard
                          orgId={org.id}
                          items={ov.top_links}
                          hideBots={hideBots}
                          publicBaseUrl={publicBaseUrl}
                        />
                      </CardContent>
                    </Card>

                    <Card>
                      <CardHeader>
                        <CardTitle>按标签聚合表现</CardTitle>
                        <CardDescription className="text-xs">
                          结合短链标签统计点击贡献与活跃数量（点击标签可筛选对应短链）
                        </CardDescription>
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

                  {/* 来源域名 + 设备/客户端分布 */}
                  <div className="grid gap-6 lg:grid-cols-2">
                    <Card>
                      <CardHeader>
                        <CardTitle>Top 来源域名</CardTitle>
                        <CardDescription className="text-xs">
                          已自动排除爬虫流量，以组织全部来源点击为占比分母
                        </CardDescription>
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

                    <Card>
                      <CardHeader className="flex-row flex-wrap items-center justify-between gap-2">
                        <div>
                          <CardTitle>设备与客户端分布</CardTitle>
                          <CardDescription className="text-xs">
                            支持切换设备、浏览器、系统与访问方式
                          </CardDescription>
                        </div>
                        <SegmentedControl<EnvDimTab>
                          ariaLabel="切换设备与客户端维度"
                          value={dimTab}
                          onChange={setDimTab}
                          options={[
                            { value: 'devices', label: '设备' },
                            { value: 'browsers', label: '浏览器' },
                            { value: 'os', label: '系统' },
                            { value: 'triggers', label: '方式' },
                          ]}
                        />
                      </CardHeader>
                      <CardContent>
                        {dimTab === 'devices' ? (
                          <DimensionBreakdownCard
                            tone="peach"
                            emptyText="该时间范围内暂无设备分布数据。"
                            total={visibleDevicesTotal}
                            items={visibleDevices
                              .slice()
                              .sort((a, b) => b.clicks - a.clicks)
                              .map((d) => ({
                                key: d.value,
                                label: formatDeviceLabel(d.value),
                                clicks: d.clicks,
                                previousClicks: d.previous_clicks,
                                icon: getDeviceIcon(d.value),
                              }))}
                          />
                        ) : dimTab === 'browsers' ? (
                          <DimensionBreakdownCard
                            tone="mint"
                            emptyText="该时间范围内暂无浏览器分布数据。"
                            total={ov.dimensions.browsers_total}
                            items={ov.dimensions.browsers.map((b) => ({
                              key: b.value,
                              label: formatBrowserLabel(b.value),
                              clicks: b.clicks,
                              previousClicks: b.previous_clicks,
                              icon: getBrowserIcon(b.value),
                            }))}
                          />
                        ) : dimTab === 'os' ? (
                          <DimensionBreakdownCard
                            tone="yellow"
                            emptyText="该时间范围内暂无操作系统分布数据。"
                            total={ov.dimensions.os_total}
                            items={ov.dimensions.os
                              .slice()
                              .sort((a, b) => b.clicks - a.clicks)
                              .map((item) => ({
                                key: item.value,
                                label: formatOSLabel(item.value),
                                clicks: item.clicks,
                                previousClicks: item.previous_clicks,
                                icon: getOSIcon(item.value),
                              }))}
                          />
                        ) : (
                          <DimensionBreakdownCard
                            tone="peach"
                            emptyText="该时间范围内暂无访问方式数据。"
                            total={ov.dimensions.triggers_total}
                            items={ov.dimensions.triggers
                              .slice()
                              .sort((a, b) => b.clicks - a.clicks)
                              .map((tr) => ({
                                key: tr.value,
                                label: formatTriggerLabel(tr.value),
                                clicks: tr.clicks,
                                previousClicks: tr.previous_clicks,
                                icon: getTriggerIcon(tr.value),
                              }))}
                          />
                        )}
                      </CardContent>
                    </Card>
                  </div>

                  {/* 国家/地区分布 */}
                  <Card>
                    <CardHeader>
                      <CardTitle>主要国家 / 地区分布</CardTitle>
                    </CardHeader>
                    <CardContent>
                      <DimensionBreakdownCard
                        tone="yellow"
                        emptyText="该时间范围内暂无国家或地区记录。"
                        total={ov.dimensions.countries_total}
                        items={ov.dimensions.countries.map((c) => ({
                          key: c.value,
                          label: formatCountryLabel(c.value),
                          clicks: c.clicks,
                          previousClicks: c.previous_clicks,
                          icon: MapPin,
                        }))}
                      />
                    </CardContent>
                  </Card>
                </>
              );
            })()
          ) : null}
        </>
      )}
    </div>
  );
}
