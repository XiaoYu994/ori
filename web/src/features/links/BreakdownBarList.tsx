import type { LucideIcon } from 'lucide-react';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';

export interface BreakdownItem {
  key: string;
  label: string;
  count: number;
  icon?: LucideIcon;
}

interface BreakdownBarListProps {
  items: BreakdownItem[];
  emptyText?: string;
  tone?: 'mint' | 'peach' | 'yellow';
}

const BAR_TONES = {
  mint: 'bg-hl-mint',
  peach: 'bg-hl-peach',
  yellow: 'bg-hl-yellow',
} as const;

/*
  手绘轨道占比条：
  将名称、等宽点击数与比例置于进度条上方，避免长域名跨越色条边界；自动收起 0 点击项。
*/
export function BreakdownBarList({
  items,
  emptyText = '该时间范围内暂无数据。',
  tone = 'mint',
}: BreakdownBarListProps) {
  const nonZero = items.filter((item) => item.count > 0);
  const total = nonZero.reduce((sum, item) => sum + item.count, 0);
  const max = Math.max(...nonZero.map((item) => item.count), 1);

  if (nonZero.length === 0 || total === 0) {
    return <p className="py-6 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  return (
    <ul className="space-y-2.5">
      {nonZero.map((item) => {
        const Icon = item.icon;
        const barPct = Math.max(6, Math.round((item.count / max) * 100));
        const sharePct = Math.round((item.count / total) * 100);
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
                <span className="font-bold text-ink">{formatNumber(item.count)}</span>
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
  );
}
