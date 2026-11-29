import { useEffect, useId, useRef, useState } from 'react';
import { Link } from 'react-router';
import { routes } from '@/app/routes';
import { CourierCat } from '@/components/CourierCat';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { cn } from '@/lib/cn';
import { formatCompactNumber, formatNumber } from '@/lib/format';
import type { OrgOverviewDay } from './api';
import { computeChangePct, formatChangePct } from './overview-labels';

interface ComparisonTrendChartProps {
  orgId: number;
  daily: OrgOverviewDay[];
  hideBots: boolean;
}

type TrendMetric = 'clicks' | 'visitors';

interface ChartPoint {
  x: number;
  yCurrent: number;
  yPrevious: number;
  yMA7: number;
  day: string;
  previousDay: string;
  current: number;
  previous: number;
  ma7: number;
}

// 水平控制点三次贝塞尔曲线：保持单调性，避免曲线在零值附近下冲穿透 X 轴。
function buildSmoothLinePath(coords: Array<{ x: number; y: number }>): string {
  const first = coords[0];
  if (!first) return '';
  if (coords.length === 1) return `M ${first.x} ${first.y}`;
  let d = `M ${first.x} ${first.y}`;
  for (let i = 1; i < coords.length; i++) {
    const prev = coords[i - 1];
    const curr = coords[i];
    if (!prev || !curr) continue;
    const midX = (prev.x + curr.x) / 2;
    d += ` C ${midX} ${prev.y}, ${midX} ${curr.y}, ${curr.x} ${curr.y}`;
  }
  return d;
}

function computeNiceAxis(maxVal: number): { ceiling: number; ticks: number[] } {
  if (maxVal <= 0) {
    return { ceiling: 4, ticks: [0, 1, 2, 3, 4] };
  }
  const targetMin = maxVal * 1.08;
  if (maxVal <= 4) {
    const top = Math.max(2, Math.ceil(targetMin));
    return {
      ceiling: top,
      ticks: Array.from({ length: top + 1 }, (_, i) => i),
    };
  }
  let best: { ceiling: number; ticks: number[] } | null = null;
  const minExp = Math.max(0, Math.floor(Math.log10(maxVal)) - 1);
  const maxExp = Math.floor(Math.log10(maxVal)) + 1;
  for (let exp = minExp; exp <= maxExp; exp++) {
    const base = Math.pow(10, exp);
    for (const mult of [1, 2, 2.5, 5]) {
      const step = base * mult;
      if (!Number.isInteger(step) || step <= 0) continue;
      const count = Math.ceil(targetMin / step);
      if (count < 3 || count > 5) continue;
      const ceiling = step * count;
      if (!best || ceiling < best.ceiling) {
        best = {
          ceiling,
          ticks: Array.from({ length: count + 1 }, (_, i) => i * step),
        };
      }
    }
  }
  if (best) return best;
  const fallbackStep = Math.max(1, Math.ceil(targetMin / 4));
  return {
    ceiling: fallbackStep * 4,
    ticks: [0, fallbackStep, fallbackStep * 2, fallbackStep * 3, fallbackStep * 4],
  };
}

export function ComparisonTrendChart({ orgId, daily, hideBots }: ComparisonTrendChartProps) {
  const hatchId = useId();
  const containerRef = useRef<HTMLDivElement>(null);
  const [chartWidth, setChartWidth] = useState(760);
  const [metric, setMetric] = useState<TrendMetric>('clicks');
  const [showMA7, setShowMA7] = useState(true);
  const [activeIdx, setActiveIdx] = useState<number | null>(null);

  useEffect(() => {
    const el = containerRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    const updateWidth = (rawW: number) => {
      if (rawW <= 0) return;
      const clamped = Math.min(Math.max(Math.round(rawW), 300), 960);
      setChartWidth((prev) => (prev === clamped ? prev : clamped));
    };
    updateWidth(el.getBoundingClientRect().width);
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) updateWidth(entry.contentRect.width);
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  const width = chartWidth;
  const height = width < 480 ? 210 : 252;
  const padTop = 22;
  const padRight = width < 480 ? 14 : 22;
  const padBottom = 30;
  const padLeft = width < 480 ? 40 : 50;
  const plotW = width - padLeft - padRight;
  const plotH = height - padTop - padBottom;
  const baseY = padTop + plotH;

  const isClicksMode = metric === 'clicks';
  const renderMA7 = isClicksMode && showMA7;

  const series = daily.map((d) => {
    if (!isClicksMode) {
      return {
        day: d.day,
        previousDay: d.previous_day,
        current: d.visitors,
        previous: d.previous_visitors,
        ma7: 0,
      };
    }
    const curr = hideBots ? Math.max(0, d.clicks - d.bot_clicks) : d.clicks;
    const prev = hideBots
      ? Math.max(0, d.previous_clicks - d.previous_bot_clicks)
      : d.previous_clicks;
    const ma7 = hideBots ? d.ma7_human_clicks : d.ma7_clicks;
    return {
      day: d.day,
      previousDay: d.previous_day,
      current: curr,
      previous: prev,
      ma7,
    };
  });

  const maxVal = Math.max(
    ...series.map((s) => Math.max(s.current, s.previous, renderMA7 ? s.ma7 : 0)),
    0,
  );
  const niceAxis = computeNiceAxis(maxVal);
  const yCeiling = niceAxis.ceiling;
  const hasAnyTraffic = series.some((s) => s.current > 0 || s.previous > 0);

  const points: ChartPoint[] = series.map((item, i) => {
    const x =
      series.length <= 1 ? padLeft + plotW / 2 : padLeft + (i / (series.length - 1)) * plotW;
    const yCurrent = padTop + plotH - (item.current / yCeiling) * plotH;
    const yPrevious = padTop + plotH - (item.previous / yCeiling) * plotH;
    const yMA7 = padTop + plotH - (item.ma7 / yCeiling) * plotH;
    return { ...item, x, yCurrent, yPrevious, yMA7 };
  });

  const firstPt = points[0];
  const lastPt = points[points.length - 1];
  const utcToday = new Date().toISOString().slice(0, 10);
  const hasIncompleteLastDay = points.length >= 2 && lastPt?.day === utcToday;
  const solidPoints = hasIncompleteLastDay ? points.slice(0, -1) : points;
  const solidLastPt = solidPoints[solidPoints.length - 1];
  const tailPoints = hasIncompleteLastDay ? points.slice(-2) : [];

  const currentLine = buildSmoothLinePath(solidPoints.map((p) => ({ x: p.x, y: p.yCurrent })));
  const currentTailLine = hasIncompleteLastDay
    ? buildSmoothLinePath(tailPoints.map((p) => ({ x: p.x, y: p.yCurrent })))
    : '';
  const previousLine = buildSmoothLinePath(points.map((p) => ({ x: p.x, y: p.yPrevious })));
  const ma7Line = renderMA7 ? buildSmoothLinePath(points.map((p) => ({ x: p.x, y: p.yMA7 }))) : '';

  const currentArea =
    currentLine && firstPt && solidLastPt
      ? `${currentLine} L ${solidLastPt.x} ${baseY} L ${firstPt.x} ${baseY} Z`
      : '';
  const currentTailArea =
    currentTailLine && solidLastPt && lastPt
      ? `${currentTailLine} L ${lastPt.x} ${baseY} L ${solidLastPt.x} ${baseY} Z`
      : '';

  const yTicks = niceAxis.ticks.map((value) => ({
    value,
    y: padTop + plotH * (1 - value / yCeiling),
  }));

  const maxXTickCount = width < 480 ? 5 : 7;
  const minTickGap = 48;
  const xStep = Math.max(1, Math.ceil(points.length / maxXTickCount));
  const xLabels: ChartPoint[] = [];
  for (let i = 0; i < points.length; i++) {
    const pt = points[i];
    if (!pt) continue;
    const isLast = i === points.length - 1;
    if (i % xStep === 0 || isLast) {
      const prev = xLabels[xLabels.length - 1];
      if (isLast && prev && pt.x - prev.x < minTickGap) {
        xLabels.pop();
      }
      xLabels.push(pt);
    }
  }

  const safeActiveIdx = activeIdx !== null && activeIdx < points.length ? activeIdx : null;
  const activePoint = safeActiveIdx !== null ? (points[safeActiveIdx] ?? null) : null;
  const activeAnchorY = activePoint ? Math.min(activePoint.yCurrent, activePoint.yPrevious) : 0;
  const tooltipBelow = activeAnchorY < padTop + plotH * 0.42;
  const tooltipXRatio = activePoint ? activePoint.x / width : 0.5;
  const tooltipStyle = activePoint
    ? {
        ...(tooltipXRatio < 0.25
          ? { left: '4px' }
          : tooltipXRatio > 0.75
            ? { right: '4px' }
            : {
                left: `${(activePoint.x / width) * 100}%`,
                transform: 'translateX(-50%)',
              }),
        top: tooltipBelow ? `${((activeAnchorY + 18) / height) * 100}%` : undefined,
        bottom: !tooltipBelow ? `${((height - activeAnchorY + 14) / height) * 100}%` : undefined,
      }
    : undefined;

  const activeDeltaPct = activePoint
    ? computeChangePct(activePoint.current, activePoint.previous)
    : undefined;

  function handleKeyDown(e: React.KeyboardEvent<SVGSVGElement>) {
    if (points.length === 0) return;
    if (e.key === 'ArrowRight') {
      e.preventDefault();
      setActiveIdx((prev) => (prev === null ? 0 : Math.min(points.length - 1, prev + 1)));
    } else if (e.key === 'ArrowLeft') {
      e.preventDefault();
      setActiveIdx((prev) => (prev === null ? points.length - 1 : Math.max(0, prev - 1)));
    } else if (e.key === 'Escape') {
      setActiveIdx(null);
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-4 text-xs text-ink-secondary">
          <span className="inline-flex items-center gap-1.5 font-medium text-ink">
            <span className="inline-block h-0.5 w-4 rounded bg-ink" />
            {isClicksMode ? (hideBots ? '当期真人点击' : '当期总点击') : '当期独立访客'}
          </span>
          <span className="inline-flex items-center gap-1.5 font-medium text-ink-secondary">
            <span className="inline-block h-0.5 w-4 border-t-2 border-dashed border-[#9A7B4F]" />
            对比上期同日
          </span>
          {isClicksMode && (
            <button
              type="button"
              aria-pressed={showMA7}
              onClick={() => setShowMA7((prev) => !prev)}
              className={cn(
                'inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-xs font-medium transition-colors cursor-pointer',
                showMA7
                  ? 'border-emerald-700/60 bg-hl-mint/50 text-ink'
                  : 'border-border-soft bg-paper-warm text-muted-foreground hover:text-ink',
              )}
            >
              <span className="inline-block h-0.5 w-3.5 rounded bg-emerald-600" />7 日均线 (MA7)
            </button>
          )}
        </div>

        <SegmentedControl<TrendMetric>
          ariaLabel="切换对比趋势指标"
          value={metric}
          onChange={setMetric}
          options={[
            { value: 'clicks', label: '点击对比' },
            { value: 'visitors', label: '独立访客 (UV)' },
          ]}
        />
      </div>

      <div ref={containerRef} className="relative">
        <svg
          tabIndex={0}
          viewBox={`0 0 ${width} ${height}`}
          style={{ width: '100%', height: `${height}px` }}
          className="block overflow-visible rounded-lg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink select-none"
          role="img"
          aria-label="组织当期与上一周期每日访问对比趋势图，可用左右方向键查看逐日明细"
          onMouseLeave={() => setActiveIdx(null)}
          onKeyDown={handleKeyDown}
        >
          <defs>
            <pattern
              id={hatchId}
              width="7"
              height="7"
              patternUnits="userSpaceOnUse"
              patternTransform="rotate(40)"
            >
              <line
                x1="0"
                y1="0"
                x2="0"
                y2="7"
                stroke={isClicksMode ? '#1F1E1B' : '#059669'}
                strokeWidth="1.2"
                strokeOpacity="0.14"
              />
            </pattern>
          </defs>

          {yTicks.map((tick) => (
            <g key={tick.y}>
              <line
                x1={padLeft}
                x2={width - padRight}
                y1={tick.y}
                y2={tick.y}
                stroke={tick.value === 0 ? '#1F1E1B' : '#E5DFD3'}
                strokeDasharray={tick.value === 0 ? undefined : '4 4'}
                strokeWidth={tick.value === 0 ? '1.25' : '1'}
              />
              <text
                x={padLeft - 8}
                y={tick.y + 4}
                textAnchor="end"
                className="fill-muted-foreground font-mono text-xs"
              >
                {formatCompactNumber(tick.value)}
              </text>
            </g>
          ))}

          {currentArea && <path d={currentArea} fill={`url(#${hatchId})`} />}
          {currentTailArea && (
            <path d={currentTailArea} fill={`url(#${hatchId})`} fillOpacity="0.45" />
          )}

          {previousLine && (
            <path
              d={previousLine}
              fill="none"
              stroke="#9A7B4F"
              strokeWidth="1.9"
              strokeDasharray="5 4"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}

          {ma7Line && (
            <path
              d={ma7Line}
              fill="none"
              stroke="#059669"
              strokeWidth="2"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}

          {currentLine && (
            <path
              d={currentLine}
              fill="none"
              stroke="#1F1E1B"
              strokeWidth="2.4"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}

          {currentTailLine && (
            <path
              d={currentTailLine}
              fill="none"
              stroke="#1F1E1B"
              strokeWidth="2.2"
              strokeDasharray="5 4"
              strokeOpacity="0.7"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}

          {hasIncompleteLastDay && lastPt && safeActiveIdx !== points.length - 1 && (
            <circle
              cx={lastPt.x}
              cy={lastPt.yCurrent}
              r="3.8"
              fill="#FDFBF6"
              stroke="#1F1E1B"
              strokeWidth="1.9"
            />
          )}

          {xLabels.map((pt) => (
            <text
              key={pt.day}
              x={pt.x}
              y={height - 8}
              textAnchor="middle"
              className="fill-muted-foreground font-mono text-xs"
            >
              {pt.day.slice(5)}
            </text>
          ))}

          {activePoint && (
            <g>
              <line
                x1={activePoint.x}
                x2={activePoint.x}
                y1={padTop}
                y2={baseY}
                stroke="#1F1E1B"
                strokeDasharray="3 3"
                strokeWidth="1.2"
              />
              <circle
                cx={activePoint.x}
                cy={activePoint.yPrevious}
                r="4"
                fill="#FDBA74"
                stroke="#1F1E1B"
                strokeWidth="1.8"
              />
              {renderMA7 && (
                <circle
                  cx={activePoint.x}
                  cy={activePoint.yMA7}
                  r="4"
                  fill="#A7F3D0"
                  stroke="#059669"
                  strokeWidth="1.8"
                />
              )}
              <circle
                cx={activePoint.x}
                cy={activePoint.yCurrent}
                r="5"
                fill="#FEF08A"
                stroke="#1F1E1B"
                strokeWidth="2.2"
              />
            </g>
          )}

          {points.map((pt, i) => {
            const colW = points.length <= 1 ? plotW : plotW / (points.length - 1);
            const left = Math.max(padLeft, pt.x - colW / 2);
            const right = Math.min(width - padRight, pt.x + colW / 2);
            return (
              <rect
                key={pt.day}
                x={left}
                y={padTop}
                width={Math.max(6, right - left)}
                height={plotH}
                fill="transparent"
                className="cursor-crosshair"
                onMouseEnter={() => setActiveIdx(i)}
                onPointerDown={(e) =>
                  setActiveIdx((prev) => (e.pointerType === 'touch' && prev === i ? null : i))
                }
              />
            );
          })}
        </svg>

        {activePoint && (
          <div
            style={tooltipStyle}
            className="pointer-events-none absolute z-10 max-w-[calc(100%-0.5rem)] rounded-xl border-[1.5px] border-ink bg-card px-3 py-2 text-xs text-ink ink-shadow-sm"
          >
            <div className="flex flex-wrap items-center justify-between gap-2 font-mono text-xs font-semibold text-muted-foreground">
              <span className="flex items-center gap-1.5">
                <span>{activePoint.day}</span>
                {hasIncompleteLastDay && safeActiveIdx === points.length - 1 && (
                  <span className="rounded bg-hl-peach/70 px-1.5 py-0.5 font-sans text-xs font-medium text-ink">
                    今日统计中
                  </span>
                )}
              </span>
              {activeDeltaPct !== undefined && (
                <span className={activeDeltaPct >= 0 ? 'text-emerald-700' : 'text-stamp-red'}>
                  {formatChangePct(activeDeltaPct)}
                </span>
              )}
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 font-mono font-bold tabular-nums">
              <span className="hl-swipe-yellow px-1">当期 {formatNumber(activePoint.current)}</span>
              <span className="text-ink/30">vs</span>
              <span className="hl-swipe-peach px-1">
                上期 ({activePoint.previousDay.slice(5)}) {formatNumber(activePoint.previous)}
              </span>
            </div>
            {renderMA7 && (
              <div className="mt-1 font-mono text-xs text-emerald-700 tabular-nums">
                7 日均线：{activePoint.ma7.toFixed(1)} 次/天
              </div>
            )}
          </div>
        )}

        <div className="sr-only" aria-live="polite">
          {activePoint
            ? `${activePoint.day}：当期 ${activePoint.current}，上期 ${activePoint.previousDay} 为 ${activePoint.previous}`
            : ''}
        </div>

        {!hasAnyTraffic && (
          <div className="absolute inset-0 flex flex-col items-center justify-center rounded-xl bg-paper/85 backdrop-blur-[1px]">
            <CourierCat pose="empty" className="mb-1 h-16 w-24" />
            <p className="text-sm font-semibold text-ink">当期与对比周期均暂无访问数据</p>
            <p className="mt-1 text-xs text-ink-secondary">
              创建并分享组织短链后，即可在此对比每日趋势变化。
            </p>
            <Link
              to={routes.orgLinks(orgId)}
              className="mt-3 inline-flex h-8 items-center justify-center rounded-lg border-[1.25px] border-ink/85 bg-card px-3 text-xs font-medium text-ink transition-colors hover:border-ink hover:bg-paper-warm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink"
            >
              前往短链管理
            </Link>
          </div>
        )}
      </div>
    </div>
  );
}
