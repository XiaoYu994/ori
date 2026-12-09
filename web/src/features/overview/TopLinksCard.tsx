import { useState } from 'react';
import { ArrowUpRight, ChevronDown, ChevronUp } from 'lucide-react';
import { Link, useLocation } from 'react-router';
import { routes } from '@/app/routes';
import { ShortLinkLabel } from '@/components/ShortLinkLabel';
import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/cn';
import { extractHost, formatNumber } from '@/lib/format';
import type { OrgOverviewTopLink } from './api';
import {
  computeChangePct,
  formatChangePct,
  STATUS_BADGE_VARIANT,
  STATUS_LABELS,
} from './overview-labels';

interface TopLinksCardProps {
  orgId: number;
  items: OrgOverviewTopLink[];
  hideBots: boolean;
  totalClicks?: number;
  publicBaseUrl?: string;
  domainsEnabled?: boolean;
}

const RANK_BAR_CLASS = [
  'bg-hl-yellow',
  'bg-hl-mint',
  'bg-hl-peach',
  'bg-ink/25',
  'bg-ink/25',
] as const;

const DEFAULT_VISIBLE = 5;

export function TopLinksCard({
  orgId,
  items,
  hideBots,
  totalClicks,
  publicBaseUrl,
  domainsEnabled = false,
}: TopLinksCardProps) {
  const [expanded, setExpanded] = useState(false);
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

  const canFold = rows.length > DEFAULT_VISIBLE;
  const visibleRows = !expanded && canFold ? rows.slice(0, DEFAULT_VISIBLE) : rows;
  const hiddenCount = rows.length - visibleRows.length;
  const rowsSum = rows.reduce((sum, r) => sum + r.clicks, 0);
  const shareDenominator = Math.max(totalClicks ?? 0, rowsSum, 1);
  const maxRowClicks = Math.max(...visibleRows.map((r) => r.clicks), 1);

  const duplicateCodeSet = new Set<string>();
  const codeCounts = new Map<string, number>();
  for (const item of items) {
    const next = (codeCounts.get(item.code) ?? 0) + 1;
    codeCounts.set(item.code, next);
    if (next > 1) duplicateCodeSet.add(item.code);
  }

  return (
    <div className="space-y-3">
      <ul className="space-y-1">
        {visibleRows.map(({ item, clicks, pct }, idx) => {
          const host = extractHost(item.url);
          const sharePct = Math.round((clicks / shareDenominator) * 100);
          const barPct = Math.max(6, Math.round((clicks / maxRowClicks) * 100));
          const barClass = RANK_BAR_CLASS[idx] ?? 'bg-ink/25';
          const targetDomainId =
            item.domain_id !== undefined
              ? item.domain_id
              : domainsEnabled || duplicateCodeSet.has(item.code)
                ? 0
                : undefined;

          return (
            <li key={`${item.rank}-${item.domain_id ?? 0}-${item.code}`}>
              <Link
                to={routes.linkStats(
                  orgId,
                  item.code,
                  targetDomainId !== undefined ? { domainId: targetDomainId } : undefined,
                )}
                state={fromState}
                className="group block rounded-xl px-2 py-2 transition-colors hover:bg-paper-warm/70 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
              >
                <div className="flex items-start justify-between gap-3">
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

                    <div className="min-w-0 flex-1 space-y-0.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <ShortLinkLabel
                          code={item.code}
                          publicBaseUrl={publicBaseUrl}
                          domainHost={item.domain_host}
                          className="text-xs group-hover:underline"
                        />
                        <ArrowUpRight className="size-3 text-ink-secondary opacity-0 transition-opacity group-hover:opacity-100" />
                        {item.status !== 'active' && (
                          <Badge
                            variant={STATUS_BADGE_VARIANT[item.status]}
                            className="px-1.5 py-0 text-xs"
                          >
                            {STATUS_LABELS[item.status]}
                          </Badge>
                        )}
                      </div>
                      <p
                        className="truncate text-xs text-ink-secondary"
                        title={item.title ? `${item.title} — ${item.url}` : item.url}
                      >
                        {item.title ? `${item.title} · ${host}` : item.url}
                      </p>
                    </div>
                  </div>

                  <div className="shrink-0 text-right font-mono tabular-nums">
                    <div className="flex items-baseline justify-end gap-1.5">
                      <span className="text-sm font-bold text-ink">{formatNumber(clicks)}</span>
                      <span className="text-xs text-muted-foreground">{sharePct}%</span>
                    </div>
                    <div
                      className={cn(
                        'text-xs',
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
                </div>

                <div className="mt-1.5 pl-8.5">
                  <div className="h-1.5 overflow-hidden rounded-full border border-ink/50 bg-paper-warm">
                    <div
                      aria-hidden="true"
                      className={cn('h-full transition-all', barClass)}
                      style={{ width: `${barPct}%` }}
                    />
                  </div>
                </div>
              </Link>
            </li>
          );
        })}
      </ul>

      {canFold && (
        <div className="flex justify-center pt-0.5">
          <button
            type="button"
            onClick={() => setExpanded((prev) => !prev)}
            className="inline-flex items-center gap-1 rounded-lg border border-border-soft bg-paper-warm/75 px-2.5 py-1 text-xs font-medium text-ink-secondary transition-colors hover:border-ink/60 hover:bg-paper-warm hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink cursor-pointer"
          >
            {expanded ? (
              <>
                <ChevronUp className="size-3.5" />
                收起部分短链
              </>
            ) : (
              <>
                <ChevronDown className="size-3.5" />
                展开其余 {hiddenCount} 条
              </>
            )}
          </button>
        </div>
      )}

      <div className="flex items-center justify-between gap-2 border-t border-border-soft pt-2.5 text-xs">
        <span className="text-muted-foreground">
          {canFold && !expanded
            ? `展示头部 Top 5（共 ${rows.length} 条上榜）`
            : '按所选周期点击降序排行'}
        </span>
        <Link
          to={`${routes.orgLinks(orgId)}?sort=clicks`}
          className="inline-flex items-center gap-1 font-medium text-ink hover:underline"
        >
          查看全部短链排行
          <ArrowUpRight className="size-3.5" />
        </Link>
      </div>
    </div>
  );
}
