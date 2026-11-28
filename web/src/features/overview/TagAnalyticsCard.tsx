import { Tag as TagIcon } from 'lucide-react';
import { Link } from 'react-router';
import { routes } from '@/app/routes';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';
import type { OrgOverviewTagItem, OrgOverviewUntaggedSummary } from './api';
import { computeChangePct, formatChangePct, TAG_COLOR_BADGE_CLASS } from './overview-labels';

interface TagAnalyticsCardProps {
  orgId: number;
  tags: OrgOverviewTagItem[];
  untagged: OrgOverviewUntaggedSummary;
  hideBots: boolean;
}

export function TagAnalyticsCard({ orgId, tags, untagged, hideBots }: TagAnalyticsCardProps) {
  const tagRows = tags.map((tag) => {
    const clicks = hideBots ? Math.max(0, tag.clicks - tag.bot_clicks) : tag.clicks;
    const prevClicks = hideBots
      ? Math.max(0, tag.previous_clicks - tag.previous_bot_clicks)
      : tag.previous_clicks;
    const pct = hideBots ? computeChangePct(clicks, prevClicks) : tag.clicks_change_pct;
    return { tag, clicks, pct };
  });
  if (hideBots) {
    tagRows.sort((a, b) => b.clicks - a.clicks || b.tag.link_count - a.tag.link_count);
  }

  const untaggedClicks = hideBots
    ? Math.max(0, untagged.clicks - untagged.bot_clicks)
    : untagged.clicks;
  const untaggedPrev = hideBots
    ? Math.max(0, untagged.previous_clicks - untagged.previous_bot_clicks)
    : untagged.previous_clicks;
  const untaggedPct = hideBots
    ? computeChangePct(untaggedClicks, untaggedPrev)
    : untagged.clicks_change_pct;

  const hasContent = tagRows.length > 0 || untagged.link_count > 0;
  if (!hasContent) {
    return (
      <p className="py-8 text-center text-sm text-muted-foreground">
        尚未创建标签或短链，创建后即可在此按标签对比传播效果。
      </p>
    );
  }

  const maxClicks = Math.max(
    ...tagRows.map((r) => r.clicks),
    untagged.link_count > 0 ? untaggedClicks : 0,
    1,
  );

  return (
    <div className="space-y-3">
      <ul className="space-y-2">
        {tagRows.map(({ tag, clicks, pct }) => {
          const barPct = clicks > 0 ? Math.max(5, Math.round((clicks / maxClicks) * 100)) : 0;
          return (
            <li key={tag.id}>
              <Link
                to={`${routes.orgLinks(orgId)}?tag=${tag.id}`}
                className="group relative flex items-center justify-between gap-3 overflow-hidden rounded-xl border border-border-soft bg-paper/45 px-3 py-2 transition-colors hover:border-ink/60 hover:bg-paper-warm/70 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
              >
                {barPct > 0 && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute inset-y-0 left-0 bg-hl-yellow/45 transition-all"
                    style={{ width: `${barPct}%` }}
                  />
                )}
                <div className="relative z-10 flex min-w-0 items-center gap-2.5">
                  <span
                    className={cn(
                      'inline-flex shrink-0 items-center gap-1 rounded-full border px-2.5 py-0.5 text-xs font-semibold',
                      TAG_COLOR_BADGE_CLASS[tag.color],
                    )}
                  >
                    <TagIcon className="size-3" />
                    <span className="max-w-36 truncate">{tag.name}</span>
                  </span>
                  <span className="truncate text-xs text-muted-foreground">
                    {formatNumber(tag.active_link_count)} / {formatNumber(tag.link_count)} 条活跃
                  </span>
                </div>

                <div className="relative z-10 shrink-0 text-right font-mono tabular-nums">
                  <div className="text-xs font-bold text-ink">{formatNumber(clicks)} 点击</div>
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
                    {formatChangePct(pct)}
                  </div>
                </div>
              </Link>
            </li>
          );
        })}

        {untagged.link_count > 0 && (
          <li className="relative flex items-center justify-between gap-3 overflow-hidden rounded-xl border border-dashed border-ink/35 bg-paper-warm/35 px-3 py-2">
            {untaggedClicks > 0 && (
              <div
                aria-hidden="true"
                className="pointer-events-none absolute inset-y-0 left-0 bg-paper-warm/90 transition-all"
                style={{ width: `${Math.max(5, Math.round((untaggedClicks / maxClicks) * 100))}%` }}
              />
            )}
            <div className="relative z-10 flex min-w-0 items-center gap-2.5">
              <span className="inline-flex shrink-0 items-center rounded-full border border-ink/30 bg-card px-2.5 py-0.5 text-xs font-medium text-ink-secondary">
                未打标短链
              </span>
              <span className="truncate text-xs text-muted-foreground">
                {formatNumber(untagged.active_link_count)} / {formatNumber(untagged.link_count)}{' '}
                条活跃
              </span>
            </div>
            <div className="relative z-10 shrink-0 text-right font-mono tabular-nums">
              <div className="text-xs font-bold text-ink">{formatNumber(untaggedClicks)} 点击</div>
              <div
                className={cn(
                  'text-[11px]',
                  untaggedPct === undefined
                    ? 'text-muted-foreground'
                    : untaggedPct >= 0
                      ? 'text-emerald-700'
                      : 'text-stamp-red',
                )}
              >
                {formatChangePct(untaggedPct)}
              </div>
            </div>
          </li>
        )}
      </ul>

      <p className="px-1 text-[11px] leading-relaxed text-muted-foreground">
        注：单条短链可绑定多个标签，点击数会同时计入所属标签，因此各标签点击之和可能高于组织总点击。
      </p>
    </div>
  );
}
