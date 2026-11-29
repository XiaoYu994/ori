import { useState } from 'react';
import { ChevronDown, ChevronUp, type LucideIcon } from 'lucide-react';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';

export interface OverviewBreakdownItem {
  key: string;
  label: string;
  clicks: number;
  previousClicks: number;
  icon?: LucideIcon;
}

interface DimensionBreakdownCardProps {
  items: OverviewBreakdownItem[];
  total: number;
  maxVisible?: number;
  emptyText?: string;
  tone?: 'mint' | 'peach' | 'yellow';
}

const BAR_TONES = {
  mint: 'bg-hl-mint',
  peach: 'bg-hl-peach',
  yellow: 'bg-hl-yellow',
} as const;

/*
  组织级维度分布轨道条：
  名称与等宽数字位于上方独立基线、彩铅进度轨置于下方；默认展示 Top 6，支持展开其余条目；
  以后端 GROUPING SETS 产出的真实维总计 total 作为占比分母，避免 Top N 截断后百分比虚高。
*/
export function DimensionBreakdownCard({
  items,
  total,
  maxVisible = 6,
  emptyText = '该时间范围内暂无数据。',
  tone = 'mint',
}: DimensionBreakdownCardProps) {
  const [expanded, setExpanded] = useState(false);

  const nonZero = items.filter((item) => item.clicks > 0);
  const shownSum = nonZero.reduce((sum, item) => sum + item.clicks, 0);
  const effectiveTotal = Math.max(total, shownSum);
  const maxClicks = Math.max(...nonZero.map((item) => item.clicks), 1);

  if (nonZero.length === 0 || effectiveTotal === 0) {
    return <p className="py-6 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  const canFold = nonZero.length > maxVisible;
  const visibleItems = !expanded && canFold ? nonZero.slice(0, maxVisible) : nonZero;
  const hiddenCount = nonZero.length - visibleItems.length;
  const longTailClicks = Math.max(0, effectiveTotal - shownSum);
  const hasDelta = nonZero.some(
    (item) => item.previousClicks > 0 && item.clicks !== item.previousClicks,
  );

  return (
    <div className="space-y-2.5">
      <div className="flex items-center justify-between gap-2 px-1 text-xs font-medium text-muted-foreground">
        <span>来源</span>
        <span className="flex shrink-0 items-center gap-2">
          {hasDelta && <span className="hidden w-14 text-right sm:inline">较上期</span>}
          <span className="min-w-[3.5rem] text-right">点击</span>
          <span className="w-10 text-right">占比</span>
        </span>
      </div>
      <ul className="space-y-2">
        {visibleItems.map((item) => {
          const Icon = item.icon;
          const barPct = Math.max(6, Math.round((item.clicks / maxClicks) * 100));
          const sharePct = Math.round((item.clicks / effectiveTotal) * 100);
          const delta = item.clicks - item.previousClicks;
          const showItemDelta = item.previousClicks > 0 && delta !== 0;
          return (
            <li key={item.key} className="space-y-1.5 rounded-lg px-1 py-0.5">
              <div className="flex items-center justify-between gap-3 text-sm">
                <span className="flex min-w-0 items-center gap-2 font-medium text-ink">
                  {Icon && <Icon className="size-3.5 shrink-0 text-ink-secondary" />}
                  <span className="truncate text-xs font-medium" title={item.label}>
                    {item.label}
                  </span>
                </span>
                <span className="flex shrink-0 items-center gap-2 font-mono text-xs tabular-nums">
                  {hasDelta && (
                    <span
                      className={cn(
                        'hidden w-14 text-right text-xs sm:inline',
                        showItemDelta
                          ? delta > 0
                            ? 'text-emerald-700'
                            : 'text-stamp-red'
                          : 'text-transparent',
                      )}
                      title={
                        showItemDelta ? `对比上期 ${formatNumber(item.previousClicks)}` : undefined
                      }
                    >
                      {showItemDelta
                        ? delta > 0
                          ? `+${formatNumber(delta)}`
                          : formatNumber(delta)
                        : '—'}
                    </span>
                  )}
                  <span className="min-w-[3.5rem] text-right font-bold text-ink">
                    {formatNumber(item.clicks)}
                  </span>
                  <span className="w-10 text-right text-muted-foreground">{sharePct}%</span>
                </span>
              </div>
              <div className="h-2 overflow-hidden rounded-full border border-ink/60 bg-paper-warm/80">
                <div
                  aria-hidden="true"
                  className={cn('h-full transition-all', BAR_TONES[tone])}
                  style={{ width: `${barPct}%` }}
                />
              </div>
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
                收起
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

      {longTailClicks > 0 && (
        <p className="px-1 text-xs text-muted-foreground">
          另有 {formatNumber(longTailClicks)} 次点击来自长尾归类（总计{' '}
          {formatNumber(effectiveTotal)} 次）
        </p>
      )}
    </div>
  );
}
