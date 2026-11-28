import { ArrowUpRight } from 'lucide-react';
import { Link, useLocation } from 'react-router';
import { routes } from '@/app/routes';
import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/cn';
import { extractHost, formatNumber } from '@/lib/format';
import { formatShortLabel } from '@/lib/short-url';
import type { OrgOverviewTopLink } from './api';
import {
  computeChangePct,
  formatChangePct,
  STATUS_BADGE_VARIANT,
  STATUS_LABELS,
  TAG_COLOR_BADGE_CLASS,
} from './overview-labels';

interface TopLinksCardProps {
  orgId: number;
  items: OrgOverviewTopLink[];
  hideBots: boolean;
  publicBaseUrl?: string;
}

export function TopLinksCard({ orgId, items, hideBots, publicBaseUrl }: TopLinksCardProps) {
  const location = useLocation();
  const fromState = { from: location.pathname + location.search };

  const rows = items
    .map((item) => {
      const clicks = hideBots ? Math.max(0, item.clicks - item.bot_clicks) : item.clicks;
      const previousClicks = hideBots
        ? Math.max(0, item.previous_clicks - item.previous_bot_clicks)
        : item.previous_clicks;
      const pct = hideBots ? computeChangePct(clicks, previousClicks) : item.clicks_change_pct;
      return { item, clicks, previousClicks, pct };
    })
    .filter((row) => row.clicks > 0);
  if (hideBots) {
    rows.sort((a, b) => b.clicks - a.clicks);
  }

  if (rows.length === 0) {
    return (
      <p className="py-8 text-center text-sm text-muted-foreground">
        该时间范围内暂无短链产生有效点击。
      </p>
    );
  }

  return (
    <ul className="divide-y divide-border-soft">
      {rows.map(({ item, clicks, pct }, idx) => {
        const shortLabel = formatShortLabel(item.code, publicBaseUrl);
        const host = extractHost(item.url);
        const visibleTags = item.tags.slice(0, 2);
        const extraTagCount = item.tags.length - visibleTags.length;

        return (
          <li key={item.code} className="py-2.5 first:pt-0 last:pb-0">
            <Link
              to={routes.linkStats(orgId, item.code)}
              state={fromState}
              className="group flex items-start justify-between gap-3 rounded-xl px-2 py-1.5 transition-colors hover:bg-paper-warm/70 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              <div className="flex min-w-0 flex-1 items-start gap-2.5">
                <span
                  className={cn(
                    'mt-0.5 inline-flex size-6 shrink-0 items-center justify-center rounded-md border border-ink/70 font-mono text-xs font-bold tabular-nums',
                    idx === 0
                      ? 'bg-hl-yellow/90 text-ink'
                      : idx === 1
                        ? 'bg-hl-mint/80 text-ink'
                        : idx === 2
                          ? 'bg-hl-peach/70 text-ink'
                          : 'bg-paper-warm text-ink-secondary',
                  )}
                >
                  {idx + 1}
                </span>

                <div className="min-w-0 flex-1 space-y-1">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="font-mono text-xs font-bold text-ink group-hover:underline">
                      {shortLabel}
                    </span>
                    <ArrowUpRight className="size-3 text-ink-secondary opacity-0 transition-opacity group-hover:opacity-100" />
                    {item.status !== 'active' && (
                      <Badge
                        variant={STATUS_BADGE_VARIANT[item.status]}
                        className="px-1.5 py-0 text-[10px]"
                      >
                        {STATUS_LABELS[item.status]}
                      </Badge>
                    )}
                    {visibleTags.map((tag) => (
                      <span
                        key={tag.id}
                        className={cn(
                          'inline-flex items-center rounded-full border px-1.5 py-0 text-[10px] font-medium',
                          TAG_COLOR_BADGE_CLASS[tag.color],
                        )}
                      >
                        {tag.name}
                      </span>
                    ))}
                    {extraTagCount > 0 && (
                      <span className="text-[10px] text-muted-foreground">+{extraTagCount}</span>
                    )}
                  </div>
                  <p className="truncate text-xs text-ink-secondary" title={item.title || item.url}>
                    {item.title ? `${item.title} · ${host}` : item.url}
                  </p>
                </div>
              </div>

              <div className="shrink-0 text-right font-mono tabular-nums">
                <div className="text-sm font-bold text-ink">{formatNumber(clicks)}</div>
                <div
                  className={cn(
                    'text-[11px]',
                    pct === undefined
                      ? 'text-muted-foreground'
                      : pct >= 0
                        ? 'text-emerald-700'
                        : 'text-stamp-red',
                  )}
                >
                  {pct === undefined
                    ? `累计 ${formatNumber(item.total_clicks)}`
                    : formatChangePct(pct)}
                </div>
              </div>
            </Link>
          </li>
        );
      })}
    </ul>
  );
}
