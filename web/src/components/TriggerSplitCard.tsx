import { MousePointerClick, QrCode, Sparkles } from 'lucide-react';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';

export interface TriggerSplitItem {
  key: string;
  label: string;
  clicks: number;
  previousClicks?: number;
}

interface TriggerSplitCardProps {
  items: TriggerSplitItem[];
  total?: number;
  emptyText?: string;
}

function getTriggerStyle(key: string) {
  if (key === 'click') {
    return {
      icon: MousePointerClick,
      hachureClass: 'hachure-mint',
      chipClass: 'bg-hl-mint/75',
    };
  }
  if (key === 'qr') {
    return {
      icon: QrCode,
      hachureClass: 'hachure-amber',
      chipClass: 'bg-hl-peach/75',
    };
  }
  return {
    icon: Sparkles,
    hachureClass: 'bg-hl-yellow/80',
    chipClass: 'bg-hl-yellow/75',
  };
}

/*
  访问方式对比分流卡（直接访问 vs 二维码扫码）：
  上方使用双段彩铅斜线比例条直呈主次占比，下方并列卡片展示点击量与环比变化。
*/
export function TriggerSplitCard({
  items,
  total,
  emptyText = '该时间范围内暂无访问方式数据。',
}: TriggerSplitCardProps) {
  const nonZero = items.filter((item) => item.clicks > 0);
  const shownSum = nonZero.reduce((sum, item) => sum + item.clicks, 0);
  const effectiveTotal = Math.max(total ?? shownSum, shownSum);

  if (nonZero.length === 0 || effectiveTotal === 0) {
    return <p className="py-8 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  const longTail = Math.max(0, effectiveTotal - shownSum);

  return (
    <div className="space-y-4">
      <div
        role="img"
        aria-label={nonZero
          .map((item) => `${item.label} ${Math.round((item.clicks / effectiveTotal) * 100)}%`)
          .join('，')}
        className="flex h-8 overflow-hidden rounded-xl border-[1.5px] border-ink bg-paper-warm ink-shadow-sm"
      >
        {nonZero.map((item, idx) => {
          const pct = Math.round((item.clicks / effectiveTotal) * 100);
          const style = getTriggerStyle(item.key);
          return (
            <div
              key={item.key}
              style={{ width: `${Math.max(4, (item.clicks / effectiveTotal) * 100)}%` }}
              className={cn(
                'flex h-full items-center justify-center overflow-hidden transition-all',
                style.hachureClass,
                idx > 0 && 'border-l-[1.5px] border-ink',
              )}
              title={`${item.label}：${formatNumber(item.clicks)} 次（${pct}%）`}
            >
              {pct >= 14 && (
                <span className="font-mono text-xs font-bold text-ink tabular-nums">{pct}%</span>
              )}
            </div>
          );
        })}
        {longTail > 0 && (
          <div
            style={{ width: `${Math.max(4, (longTail / effectiveTotal) * 100)}%` }}
            className="h-full border-l-[1.5px] border-ink bg-paper-warm"
            title={`其他方式：${formatNumber(longTail)} 次`}
          />
        )}
      </div>

      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
        {nonZero.map((item) => {
          const pct = Math.round((item.clicks / effectiveTotal) * 100);
          const style = getTriggerStyle(item.key);
          const Icon = style.icon;
          const delta =
            item.previousClicks !== undefined && item.previousClicks > 0
              ? item.clicks - item.previousClicks
              : 0;

          return (
            <div
              key={item.key}
              className="flex min-w-0 flex-col justify-between gap-2 rounded-xl border-[1.25px] border-ink/70 bg-paper/55 p-3"
            >
              <div className="flex items-center justify-between gap-2">
                <span className="flex min-w-0 items-center gap-2">
                  <span
                    className={cn(
                      'flex size-6 shrink-0 items-center justify-center rounded-md border border-ink/60 text-ink',
                      style.chipClass,
                    )}
                  >
                    <Icon className="size-3.5" />
                  </span>
                  <span className="truncate text-xs font-semibold text-ink" title={item.label}>
                    {item.label}
                  </span>
                </span>
                <span className="shrink-0 font-mono text-xs font-semibold text-ink-secondary tabular-nums">
                  {pct}%
                </span>
              </div>

              <div className="flex items-baseline justify-between gap-2 font-mono tabular-nums">
                <span className="text-xl font-bold leading-none text-ink">
                  {formatNumber(item.clicks)}
                </span>
                {delta !== 0 && (
                  <span
                    className={cn(
                      'text-xs font-medium',
                      delta > 0 ? 'text-emerald-700' : 'text-stamp-red',
                    )}
                    title={`对比上期 ${formatNumber(item.previousClicks ?? 0)}`}
                  >
                    {delta > 0 ? `+${formatNumber(delta)}` : formatNumber(delta)}
                  </span>
                )}
              </div>
            </div>
          );
        })}
      </div>

      {longTail > 0 && (
        <p className="px-1 text-xs text-muted-foreground">
          另有 {formatNumber(longTail)} 次点击来自其他访问方式
        </p>
      )}
    </div>
  );
}
