import { useState } from 'react';
import { ChevronDown, ChevronUp, Globe } from 'lucide-react';
import { cn } from '@/lib/cn';
import { formatNumber } from '@/lib/format';

export interface CountryStampItem {
  code: string;
  label: string;
  clicks: number;
  previousClicks?: number;
}

interface CountryStampGridProps {
  items: CountryStampItem[];
  total?: number;
  columns?: 2 | 3;
  maxVisible?: number;
  emptyText?: string;
}

const STAMP_ACCENTS = [
  'bg-hl-yellow/75',
  'bg-hl-mint/75',
  'bg-hl-peach/70',
  'bg-sky-100',
  'bg-violet-100',
  'bg-rose-100',
] as const;

const BAR_ACCENTS = [
  'bg-hl-yellow',
  'bg-hl-mint',
  'bg-hl-peach',
  'bg-sky-200',
  'bg-violet-200',
  'bg-rose-200',
] as const;

function formatStampCode(rawCode: string): string {
  const clean = rawCode.trim().toUpperCase();
  if (!clean || clean === 'UNKNOWN') return '?';
  return clean.slice(0, 3);
}

/*
  地区邮戳明信片网格：
  用紧凑的多列邮票卡片展示主要访问国家/地区，默认收起 6 项以外的长尾项并支持一键展开。
*/
export function CountryStampGrid({
  items,
  total,
  columns = 3,
  maxVisible = 6,
  emptyText = '该时间范围内暂无国家或地区记录。',
}: CountryStampGridProps) {
  const [expanded, setExpanded] = useState(false);

  const nonZero = items.filter((item) => item.clicks > 0);
  const shownSum = nonZero.reduce((sum, item) => sum + item.clicks, 0);
  const effectiveTotal = Math.max(total ?? shownSum, shownSum);
  const maxClicks = Math.max(...nonZero.map((item) => item.clicks), 1);

  if (nonZero.length === 0 || effectiveTotal === 0) {
    return <p className="py-6 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  const canFold = nonZero.length > maxVisible;
  const visibleItems = !expanded && canFold ? nonZero.slice(0, maxVisible) : nonZero;
  const hiddenCount = nonZero.length - visibleItems.length;
  const longTail = Math.max(0, effectiveTotal - shownSum);

  return (
    <div className="space-y-2.5">
      <div
        className={cn(
          'grid grid-cols-1 gap-2.5',
          columns === 3 ? 'sm:grid-cols-2 lg:grid-cols-3' : 'sm:grid-cols-2',
        )}
      >
        {visibleItems.map((item, idx) => {
          const sharePct = Math.round((item.clicks / effectiveTotal) * 100);
          const barPct = Math.max(6, Math.round((item.clicks / maxClicks) * 100));
          const delta =
            item.previousClicks !== undefined && item.previousClicks > 0
              ? item.clicks - item.previousClicks
              : 0;
          const stampText = formatStampCode(item.code);
          const stampBg = STAMP_ACCENTS[idx % STAMP_ACCENTS.length] ?? STAMP_ACCENTS[0];
          const barBg = BAR_ACCENTS[idx % BAR_ACCENTS.length] ?? BAR_ACCENTS[0];

          return (
            <div
              key={item.code}
              className="flex min-w-0 flex-col justify-between gap-2 rounded-xl border-[1.25px] border-ink/70 bg-paper/55 p-3 transition-all hover:border-ink hover:bg-card hover:shadow-[2px_2px_0_#1F1E1B]"
            >
              <div className="flex items-center justify-between gap-2">
                <div className="flex min-w-0 items-center gap-2">
                  <span
                    aria-hidden="true"
                    className={cn(
                      'inline-flex h-6 min-w-7 shrink-0 items-center justify-center rounded-md border border-dashed border-ink/75 px-1 font-mono text-xs font-bold text-ink',
                      stampText === '?' ? 'bg-paper-warm text-ink-secondary' : stampBg,
                    )}
                  >
                    {stampText === '?' ? <Globe className="size-3.5" /> : stampText}
                  </span>
                  <span className="truncate text-xs font-semibold text-ink" title={item.label}>
                    {item.label}
                  </span>
                </div>
                <span className="shrink-0 font-mono text-xs font-semibold text-ink-secondary tabular-nums">
                  {sharePct}%
                </span>
              </div>

              <div className="space-y-1.5">
                <div className="flex items-baseline justify-between gap-2 font-mono tabular-nums">
                  <span className="text-lg font-bold leading-none text-ink">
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
                <div className="h-1.5 overflow-hidden rounded-full border border-ink/60 bg-paper-warm">
                  <div
                    aria-hidden="true"
                    className={cn('h-full transition-all', barBg)}
                    style={{ width: `${barPct}%` }}
                  />
                </div>
              </div>
            </div>
          );
        })}
      </div>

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
                收起部分地区
              </>
            ) : (
              <>
                <ChevronDown className="size-3.5" />
                展开其余 {hiddenCount} 个地区
              </>
            )}
          </button>
        </div>
      )}

      {longTail > 0 && (
        <p className="px-1 text-xs text-muted-foreground">
          另有 {formatNumber(longTail)} 次点击来自长尾归类（总计 {formatNumber(effectiveTotal)} 次）
        </p>
      )}
    </div>
  );
}
