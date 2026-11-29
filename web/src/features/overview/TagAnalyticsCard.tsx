import { useState } from 'react';
import { ChevronDown, ChevronUp, Tag as TagIcon } from 'lucide-react';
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

type TagColorKey = keyof typeof TAG_COLOR_BADGE_CLASS;

const DEFAULT_VISIBLE_TILES = 6;

const TAG_BAR_CLASS: Record<TagColorKey, string> = {
  slate: 'bg-ink/35',
  yellow: 'bg-hl-yellow',
  mint: 'bg-hl-mint',
  peach: 'bg-hl-peach',
  sky: 'bg-sky-200',
  rose: 'bg-rose-200',
  violet: 'bg-violet-200',
};

export function TagAnalyticsCard({ orgId, tags, untagged, hideBots }: TagAnalyticsCardProps) {
  const [expanded, setExpanded] = useState(false);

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

  const hasUntagged = untagged.link_count > 0;
  const hasContent = tagRows.length > 0 || hasUntagged;
  if (!hasContent) {
    return (
      <p className="py-8 text-center text-sm text-muted-foreground">
        尚未创建标签或短链，创建后即可在此按标签对比传播效果。
      </p>
    );
  }

  const maxClicks = Math.max(...tagRows.map((r) => r.clicks), hasUntagged ? untaggedClicks : 0, 1);
  const totalTiles = tagRows.length + (hasUntagged ? 1 : 0);
  const canFold = totalTiles > DEFAULT_VISIBLE_TILES;
  const visibleTagRows = !expanded && canFold ? tagRows.slice(0, DEFAULT_VISIBLE_TILES) : tagRows;
  const showUntagged = hasUntagged && (expanded || tagRows.length < DEFAULT_VISIBLE_TILES);
  const hiddenCount = totalTiles - visibleTagRows.length - (showUntagged ? 1 : 0);

  return (
    <div className="space-y-3">
      <ul className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
        {visibleTagRows.map(({ tag, clicks, pct }) => {
          const barPct = clicks > 0 ? Math.max(6, Math.round((clicks / maxClicks) * 100)) : 0;
          const barClass = TAG_BAR_CLASS[tag.color] ?? TAG_BAR_CLASS.slate;
          return (
            <li key={tag.id} className="min-w-0">
              <Link
                to={`${routes.orgLinks(orgId)}?tag=${tag.id}`}
                className="group flex h-full min-w-0 flex-col justify-between gap-2.5 rounded-xl border-[1.25px] border-ink/70 bg-paper/55 p-3 transition-all hover:border-ink hover:bg-card hover:shadow-[2px_2px_0_#1F1E1B] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
              >
                <div className="flex items-center justify-between gap-2">
                  <span
                    className={cn(
                      'inline-flex min-w-0 items-center gap-1 rounded-full border px-2 py-0.5 text-xs font-semibold',
                      TAG_COLOR_BADGE_CLASS[tag.color],
                    )}
                  >
                    <TagIcon className="size-3 shrink-0" />
                    <span className="truncate" title={tag.name}>
                      {tag.name}
                    </span>
                  </span>
                  <span
                    className={cn(
                      'shrink-0 font-mono text-xs tabular-nums',
                      pct === undefined
                        ? 'text-muted-foreground'
                        : pct >= 0
                          ? 'text-emerald-700'
                          : 'text-stamp-red',
                    )}
                  >
                    {formatChangePct(pct)}
                  </span>
                </div>

                <div className="space-y-1.5">
                  <div className="flex items-baseline justify-between gap-2">
                    <span className="font-mono text-lg font-bold leading-none text-ink tabular-nums">
                      {formatNumber(clicks)}{' '}
                      <span className="text-xs font-medium text-ink-secondary">点击</span>
                    </span>
                    <span className="shrink-0 text-xs text-muted-foreground">
                      {formatNumber(tag.active_link_count)} / {formatNumber(tag.link_count)} 条活跃
                    </span>
                  </div>
                  <div className="h-1.5 overflow-hidden rounded-full border border-ink/60 bg-paper-warm">
                    {barPct > 0 && (
                      <div
                        aria-hidden="true"
                        className={cn('h-full transition-all', barClass)}
                        style={{ width: `${barPct}%` }}
                      />
                    )}
                  </div>
                </div>
              </Link>
            </li>
          );
        })}

        {showUntagged && (
          <li className="flex min-w-0 flex-col justify-between gap-2.5 rounded-xl border-[1.25px] border-dashed border-ink/50 bg-paper-warm/45 p-3">
            <div className="flex items-center justify-between gap-2">
              <span className="inline-flex shrink-0 items-center rounded-full border border-ink/35 bg-card px-2 py-0.5 text-xs font-medium text-ink-secondary">
                未打标短链
              </span>
              <span
                className={cn(
                  'shrink-0 font-mono text-xs tabular-nums',
                  untaggedPct === undefined
                    ? 'text-muted-foreground'
                    : untaggedPct >= 0
                      ? 'text-emerald-700'
                      : 'text-stamp-red',
                )}
              >
                {formatChangePct(untaggedPct)}
              </span>
            </div>

            <div className="space-y-1.5">
              <div className="flex items-baseline justify-between gap-2">
                <span className="font-mono text-lg font-bold leading-none text-ink tabular-nums">
                  {formatNumber(untaggedClicks)}{' '}
                  <span className="text-xs font-medium text-ink-secondary">点击</span>
                </span>
                <span className="shrink-0 text-xs text-muted-foreground">
                  {formatNumber(untagged.active_link_count)} / {formatNumber(untagged.link_count)}{' '}
                  条活跃
                </span>
              </div>
              <div className="h-1.5 overflow-hidden rounded-full border border-ink/50 bg-card/80">
                {untaggedClicks > 0 && (
                  <div
                    aria-hidden="true"
                    className="h-full bg-ink/25 transition-all"
                    style={{
                      width: `${Math.max(6, Math.round((untaggedClicks / maxClicks) * 100))}%`,
                    }}
                  />
                )}
              </div>
            </div>
          </li>
        )}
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
                收起部分标签
              </>
            ) : (
              <>
                <ChevronDown className="size-3.5" />
                展开其余 {hiddenCount} 项
              </>
            )}
          </button>
        </div>
      )}
    </div>
  );
}
