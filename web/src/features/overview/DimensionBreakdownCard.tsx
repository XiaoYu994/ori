import type { LucideIcon } from 'lucide-react';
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
  emptyText?: string;
  tone?: 'mint' | 'peach' | 'yellow';
}

const BAR_TONES = {
  mint: 'bg-hl-mint/65',
  peach: 'bg-hl-peach/55',
  yellow: 'bg-hl-yellow/70',
} as const;

/*
  组织级维度分布条形清单：
  以后端 GROUPING SETS 产出的真实维总计 total 作为占比分母，避免 Top N 截断后百分比虚高。
*/
export function DimensionBreakdownCard({
  items,
  total,
  emptyText = '该时间范围内暂无数据。',
  tone = 'mint',
}: DimensionBreakdownCardProps) {
  const nonZero = items.filter((item) => item.clicks > 0);
  const hiddenCount = items.length - nonZero.length;
  const shownSum = nonZero.reduce((sum, item) => sum + item.clicks, 0);
  const effectiveTotal = Math.max(total, shownSum);
  const maxClicks = Math.max(...nonZero.map((item) => item.clicks), 1);

  if (nonZero.length === 0 || effectiveTotal === 0) {
    return <p className="py-6 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  const longTailClicks = Math.max(0, effectiveTotal - shownSum);

  return (
    <div className="space-y-2.5">
      <ul className="space-y-1.5">
        {nonZero.map((item) => {
          const Icon = item.icon;
          const barPct = Math.max(5, Math.round((item.clicks / maxClicks) * 100));
          const sharePct = Math.round((item.clicks / effectiveTotal) * 100);
          const delta = item.clicks - item.previousClicks;
          return (
            <li
              key={item.key}
              className="relative flex items-center justify-between gap-3 overflow-hidden rounded-lg px-3 py-2 text-sm"
            >
              <div
                aria-hidden="true"
                className={cn(
                  'pointer-events-none absolute inset-y-0 left-0 rounded-lg transition-all',
                  BAR_TONES[tone],
                )}
                style={{ width: `${barPct}%` }}
              />
              <span className="relative z-10 flex min-w-0 items-center gap-2 font-medium text-ink">
                {Icon && <Icon className="size-3.5 shrink-0 text-ink-secondary" />}
                <span className="truncate text-xs font-medium">{item.label}</span>
              </span>
              <span className="relative z-10 flex shrink-0 items-center gap-2 font-mono text-xs tabular-nums">
                {item.previousClicks > 0 && delta !== 0 && (
                  <span
                    className={cn(
                      'hidden text-[11px] sm:inline',
                      delta > 0 ? 'text-emerald-700' : 'text-stamp-red',
                    )}
                    title={`对比上期 ${formatNumber(item.previousClicks)}`}
                  >
                    {delta > 0 ? `+${formatNumber(delta)}` : formatNumber(delta)}
                  </span>
                )}
                <span className="font-bold text-ink">{formatNumber(item.clicks)}</span>
                <span className="w-10 text-right text-muted-foreground">{sharePct}%</span>
              </span>
            </li>
          );
        })}
      </ul>

      {longTailClicks > 0 && (
        <p className="px-1 text-[11px] text-muted-foreground">
          另有 {formatNumber(longTailClicks)} 次点击来自长尾归类（总计{' '}
          {formatNumber(effectiveTotal)} 次）
        </p>
      )}
      {hiddenCount > 0 && (
        <p className="px-1 text-[11px] text-muted-foreground">
          另有 {hiddenCount} 个分类暂无点击记录
        </p>
      )}
    </div>
  );
}
