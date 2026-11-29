import { useId, useState } from 'react';
import type { LucideIcon } from 'lucide-react';
import { cn } from '@/lib/cn';
import { formatCompactNumber, formatNumber } from '@/lib/format';

export interface DonutDatum {
  key: string;
  label: string;
  value: number;
  previousValue?: number;
  icon?: LucideIcon;
}

interface PaperDonutChartProps {
  items: DonutDatum[];
  total?: number;
  centerLabel?: string;
  emptyText?: string;
}

const SLICE_PALETTE = [
  '#FEF08A', // 柠檬黄
  '#A7F3D0', // 薄荷绿
  '#FDBA74', // 蜜桃橘
  '#BAE6FD', // 天空蓝
  '#DDD6FE', // 淡紫罗兰
  '#FECDD3', // 樱花粉
] as const;

const LONG_TAIL_COLOR = '#F4EFE4';
const MAX_NAMED_SLICES = 6;
const FOLDED_OTHERS_COLOR = '#E7E2D6';

const SIZE = 180;
const CX = SIZE / 2;
const CY = SIZE / 2;
const OUTER_R = 72;
const INNER_R = 44;

function describeDonutArc(
  cx: number,
  cy: number,
  outerR: number,
  innerR: number,
  startAngle: number,
  endAngle: number,
): string {
  const sweep = endAngle - startAngle;
  const largeArc = sweep > Math.PI ? 1 : 0;
  const x1 = cx + outerR * Math.cos(startAngle);
  const y1 = cy + outerR * Math.sin(startAngle);
  const x2 = cx + outerR * Math.cos(endAngle);
  const y2 = cy + outerR * Math.sin(endAngle);
  const x3 = cx + innerR * Math.cos(endAngle);
  const y3 = cy + innerR * Math.sin(endAngle);
  const x4 = cx + innerR * Math.cos(startAngle);
  const y4 = cy + innerR * Math.sin(startAngle);

  return [
    `M ${x1.toFixed(2)} ${y1.toFixed(2)}`,
    `A ${outerR} ${outerR} 0 ${largeArc} 1 ${x2.toFixed(2)} ${y2.toFixed(2)}`,
    `L ${x3.toFixed(2)} ${y3.toFixed(2)}`,
    `A ${innerR} ${innerR} 0 ${largeArc} 0 ${x4.toFixed(2)} ${y4.toFixed(2)}`,
    'Z',
  ].join(' ');
}

interface DonutSegment {
  key: string;
  label: string;
  titleDetail?: string;
  value: number;
  previousValue?: number;
  icon?: LucideIcon;
  color: string;
  sharePct: number;
  startAngle: number;
  endAngle: number;
  midAngle: number;
  isLongTail: boolean;
}

/*
  纸墨手绘环形分布图：
  以炭墨描边与柔和荧光笔色块呈现占比结构，支持环片与右侧图例双向悬停联动；
  超过 6 个可见项时自动保留前 5 名并将余下项归并为单一「其他」切片，防止图例色彩循环与拉长。
*/
export function PaperDonutChart({
  items,
  total,
  centerLabel = '点击',
  emptyText = '该时间范围内暂无数据。',
}: PaperDonutChartProps) {
  const patternId = useId();
  const [hoveredKey, setHoveredKey] = useState<string | null>(null);

  const nonZero = items.filter((item) => item.value > 0);
  const shownSum = nonZero.reduce((sum, item) => sum + item.value, 0);
  const effectiveTotal = Math.max(total ?? shownSum, shownSum);

  if (nonZero.length === 0 || effectiveTotal === 0) {
    return <p className="py-8 text-center text-sm text-muted-foreground">{emptyText}</p>;
  }

  const longTail = Math.max(0, effectiveTotal - shownSum);
  const hasFoldedOthers = nonZero.length > MAX_NAMED_SLICES;
  const primaryItems = hasFoldedOthers ? nonZero.slice(0, MAX_NAMED_SLICES - 1) : nonZero;
  const foldedItems = hasFoldedOthers ? nonZero.slice(MAX_NAMED_SLICES - 1) : [];

  const rawList: Array<{
    key: string;
    label: string;
    titleDetail?: string;
    value: number;
    previousValue?: number;
    icon?: LucideIcon;
    color: string;
    isLongTail: boolean;
  }> = primaryItems.map((item, idx) => ({
    ...item,
    color: SLICE_PALETTE[idx % SLICE_PALETTE.length] ?? SLICE_PALETTE[0],
    isLongTail: false,
  }));

  if (foldedItems.length > 0) {
    const foldedPrev = foldedItems.some((item) => item.previousValue !== undefined)
      ? foldedItems.reduce((sum, item) => sum + (item.previousValue ?? 0), 0)
      : undefined;
    rawList.push({
      key: '__folded_others__',
      label: `其他（${foldedItems.length} 项）`,
      titleDetail: foldedItems
        .map((item) => `${item.label} ${formatNumber(item.value)}`)
        .join(' · '),
      value: foldedItems.reduce((sum, item) => sum + item.value, 0),
      previousValue: foldedPrev,
      color: FOLDED_OTHERS_COLOR,
      isLongTail: false,
    });
  }

  if (longTail > 0) {
    rawList.push({
      key: '__long_tail__',
      label: '其他长尾',
      value: longTail,
      color: LONG_TAIL_COLOR,
      isLongTail: true,
    });
  }

  const segments: DonutSegment[] = [];
  let cursorAngle = -Math.PI / 2;
  for (const item of rawList) {
    const sweep = (item.value / effectiveTotal) * Math.PI * 2;
    const startAngle = cursorAngle;
    const endAngle = cursorAngle + sweep;
    segments.push({
      ...item,
      sharePct: Math.round((item.value / effectiveTotal) * 100),
      startAngle,
      endAngle,
      midAngle: (startAngle + endAngle) / 2,
    });
    cursorAngle = endAngle;
  }

  const activeSegment = hoveredKey ? (segments.find((s) => s.key === hoveredKey) ?? null) : null;
  const isSingleFullCircle = segments.length === 1;
  const centerValue = activeSegment ? activeSegment.value : effectiveTotal;
  const centerSubLabel = activeSegment ? activeSegment.label : centerLabel;
  const centerPctLabel = activeSegment ? `${activeSegment.sharePct}%` : null;

  return (
    <div className="space-y-2.5">
      <div className="flex flex-col items-center gap-4 sm:flex-row sm:items-center">
        <div
          className="relative size-36 shrink-0 sm:size-40"
          onMouseLeave={() => setHoveredKey(null)}
          role="img"
          aria-label={`分布环形图，总计 ${formatNumber(effectiveTotal)} 次${centerLabel}`}
        >
          <svg viewBox={`0 0 ${SIZE} ${SIZE}`} className="size-full overflow-visible">
            <defs>
              <pattern
                id={patternId}
                width="6"
                height="6"
                patternTransform="rotate(42)"
                patternUnits="userSpaceOnUse"
              >
                <line
                  x1="0"
                  y1="0"
                  x2="0"
                  y2="6"
                  stroke="#1F1E1B"
                  strokeWidth="1.2"
                  strokeOpacity="0.18"
                />
              </pattern>
            </defs>

            {/* 底层纸模微偏移投影，增加层次感 */}
            <circle
              cx={CX + 2.5}
              cy={CY + 2.5}
              r={(OUTER_R + INNER_R) / 2}
              fill="none"
              stroke="#1F1E1B"
              strokeOpacity="0.1"
              strokeWidth={OUTER_R - INNER_R}
            />

            {isSingleFullCircle && segments[0] ? (
              <g
                onMouseEnter={() => setHoveredKey(segments[0]?.key ?? null)}
                onClick={() =>
                  setHoveredKey((prev) =>
                    prev === segments[0]?.key ? null : (segments[0]?.key ?? null),
                  )
                }
                className="cursor-pointer"
              >
                <circle
                  cx={CX}
                  cy={CY}
                  r={(OUTER_R + INNER_R) / 2}
                  fill="none"
                  stroke={segments[0].color}
                  strokeWidth={OUTER_R - INNER_R}
                />
                {activeSegment && (
                  <circle
                    cx={CX}
                    cy={CY}
                    r={(OUTER_R + INNER_R) / 2}
                    fill="none"
                    stroke={`url(#${patternId})`}
                    strokeWidth={OUTER_R - INNER_R}
                  />
                )}
                <circle
                  cx={CX}
                  cy={CY}
                  r={OUTER_R}
                  fill="none"
                  stroke="#1F1E1B"
                  strokeWidth={1.6}
                />
                <circle
                  cx={CX}
                  cy={CY}
                  r={INNER_R}
                  fill="#FFFFFF"
                  stroke="#1F1E1B"
                  strokeWidth={1.6}
                />
              </g>
            ) : (
              segments.map((seg) => {
                const isActive = activeSegment?.key === seg.key;
                const dimmed = activeSegment !== null && !isActive;
                const offsetDist = isActive ? 4.5 : 0;
                const dx = Math.cos(seg.midAngle) * offsetDist;
                const dy = Math.sin(seg.midAngle) * offsetDist;
                const path = describeDonutArc(
                  CX,
                  CY,
                  OUTER_R,
                  INNER_R,
                  seg.startAngle,
                  seg.endAngle,
                );
                return (
                  <g
                    key={seg.key}
                    onMouseEnter={() => setHoveredKey(seg.key)}
                    onClick={() => setHoveredKey((prev) => (prev === seg.key ? null : seg.key))}
                    style={{
                      transform: `translate(${dx.toFixed(2)}px, ${dy.toFixed(2)}px)`,
                    }}
                    className={cn(
                      'cursor-pointer transition-all duration-150',
                      dimmed && 'opacity-60',
                    )}
                  >
                    <path
                      d={path}
                      fill={seg.color}
                      stroke="#1F1E1B"
                      strokeWidth={1.5}
                      strokeLinejoin="round"
                    />
                    {isActive && (
                      <path
                        d={path}
                        fill={`url(#${patternId})`}
                        stroke="#1F1E1B"
                        strokeWidth={1.5}
                        strokeLinejoin="round"
                        pointerEvents="none"
                      />
                    )}
                  </g>
                );
              })
            )}
          </svg>

          {/* 环心读数区 */}
          <div className="pointer-events-none absolute inset-0 flex flex-col items-center justify-center px-9 text-center sm:px-10">
            <span className="max-w-full truncate text-xs text-ink-secondary" title={centerSubLabel}>
              {centerSubLabel}
            </span>
            <span
              className="font-mono text-base font-bold leading-tight text-ink tabular-nums"
              title={formatNumber(centerValue)}
            >
              {centerValue >= 10_000 ? formatCompactNumber(centerValue) : formatNumber(centerValue)}
            </span>
            {centerPctLabel && (
              <span className="font-mono text-xs font-semibold text-emerald-800 tabular-nums">
                {centerPctLabel}
              </span>
            )}
          </div>
        </div>

        {/* 右侧交互图例清单 */}
        <ul className="w-full min-w-0 flex-1 space-y-1.5">
          {segments
            .filter((seg) => !seg.isLongTail)
            .map((seg) => {
              const Icon = seg.icon;
              const isActive = activeSegment?.key === seg.key;
              const delta =
                seg.previousValue !== undefined && seg.previousValue > 0
                  ? seg.value - seg.previousValue
                  : 0;
              return (
                <li
                  key={seg.key}
                  tabIndex={0}
                  onMouseEnter={() => setHoveredKey(seg.key)}
                  onMouseLeave={() => setHoveredKey(null)}
                  onFocus={() => setHoveredKey(seg.key)}
                  onBlur={() => setHoveredKey(null)}
                  onClick={() => setHoveredKey((prev) => (prev === seg.key ? null : seg.key))}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' || e.key === ' ') {
                      e.preventDefault();
                      setHoveredKey((prev) => (prev === seg.key ? null : seg.key));
                    }
                  }}
                  className={cn(
                    'flex items-center justify-between gap-2 rounded-lg border px-2 py-1.5 transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                    isActive
                      ? 'border-ink bg-paper-warm/80'
                      : 'border-transparent hover:border-border-soft hover:bg-paper-warm/45',
                  )}
                >
                  <span className="flex min-w-0 items-center gap-1.5">
                    <span
                      aria-hidden="true"
                      className="size-3 shrink-0 rounded-[4px] border border-ink/85"
                      style={{ backgroundColor: seg.color }}
                    />
                    {Icon && <Icon className="size-3.5 shrink-0 text-ink-secondary" />}
                    <span
                      className="truncate text-xs font-medium text-ink"
                      title={seg.titleDetail ?? seg.label}
                    >
                      {seg.label}
                    </span>
                  </span>
                  <span className="flex shrink-0 items-center gap-1.5 font-mono text-xs tabular-nums">
                    {delta !== 0 && (
                      <span
                        className={cn(
                          'hidden text-xs sm:inline',
                          delta > 0 ? 'text-emerald-700' : 'text-stamp-red',
                        )}
                        title={`对比上期 ${formatNumber(seg.previousValue ?? 0)}`}
                      >
                        {delta > 0 ? `+${formatNumber(delta)}` : formatNumber(delta)}
                      </span>
                    )}
                    <span className="font-bold text-ink">{formatNumber(seg.value)}</span>
                    <span className="w-8 text-right text-muted-foreground">{seg.sharePct}%</span>
                  </span>
                </li>
              );
            })}
        </ul>
      </div>

      {longTail > 0 && (
        <p className="px-1 text-xs text-muted-foreground">
          另有 {formatNumber(longTail)} 次点击来自长尾归类（总计 {formatNumber(effectiveTotal)} 次）
        </p>
      )}
    </div>
  );
}
