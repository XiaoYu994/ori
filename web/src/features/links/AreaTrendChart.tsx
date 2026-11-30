import { useEffect, useId, useRef, useState } from 'react';
import { CopyButton } from '@/components/CopyButton';
import { CourierCat } from '@/components/CourierCat';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { formatCompactNumber, formatNumber } from '@/lib/format';
import type { StatsGranularity } from './api';

interface AreaTrendChartProps {
  shortUrl: string;
  granularity: StatsGranularity;
  clicks?: Array<{ day: string; clicks: number }>;
  hourlyClicks?: Array<{ hour: string; clicks: number }>;
  visitors: Array<{ day: string; visitors: number }>;
}

type ChartMode = 'both' | 'clicks' | 'visitors';

interface ChartPoint {
  x: number;
  yClicks: number;
  yVisitors: number;
  key: string;
  tooltipLabel: string;
  clicks: number;
  visitors: number;
}

function formatLocalHourTick(iso: string, prevIso?: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso.slice(11, 16) || iso;
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMonth() + 1).padStart(2, '0');
  const dd = String(d.getDate()).padStart(2, '0');
  if (!prevIso) {
    return `${mm}-${dd} ${hh}:00`;
  }
  const prev = new Date(prevIso);
  if (
    Number.isNaN(prev.getTime()) ||
    prev.getDate() !== d.getDate() ||
    prev.getMonth() !== d.getMonth()
  ) {
    return `${mm}-${dd} ${hh}:00`;
  }
  return `${hh}:00`;
}

function formatLocalHourFull(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const mm = String(d.getMonth() + 1).padStart(2, '0');
  const dd = String(d.getDate()).padStart(2, '0');
  const hh = String(d.getHours()).padStart(2, '0');
  return `${mm}-${dd} ${hh}:00`;
}

/*
  手写平滑三次贝塞尔曲线路径：使用水平控制点 (midX, y0) -> (midX, y1)，
  保证曲线永远不会向下越过 0 轴（常见三次样条容易出现负数下冲）。
*/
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

export function AreaTrendChart({
  shortUrl,
  granularity,
  clicks,
  hourlyClicks,
  visitors,
}: AreaTrendChartProps) {
  const hatchId = useId();
  const containerRef = useRef<HTMLDivElement>(null);
  const [chartWidth, setChartWidth] = useState(760);
  const [mode, setMode] = useState<ChartMode>('both');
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
  const height = width < 480 ? 200 : 240;
  const padTop = 20;
  const padRight = width < 480 ? 14 : 22;
  const padBottom = 30;
  const padLeft = width < 480 ? 40 : 50;
  const plotW = width - padLeft - padRight;
  const plotH = height - padTop - padBottom;
  const baseY = padTop + plotH;

  const isHourly = granularity === 'hour';
  const effectiveMode: ChartMode = isHourly ? 'clicks' : mode;

  const series = isHourly
    ? (hourlyClicks ?? []).map((item) => ({
        key: item.hour,
        tooltipLabel: formatLocalHourFull(item.hour),
        clicks: item.clicks,
        visitors: 0,
      }))
    : (clicks ?? []).map((item, idx) => ({
        key: item.day,
        tooltipLabel: item.day,
        clicks: item.clicks,
        visitors: visitors[idx]?.visitors ?? 0,
      }));

  const maxVal = Math.max(
    ...series.map((s) => {
      if (effectiveMode === 'clicks') return s.clicks;
      if (effectiveMode === 'visitors') return s.visitors;
      return Math.max(s.clicks, s.visitors);
    }),
    0,
  );
  const niceAxis = computeNiceAxis(maxVal);
  const yCeiling = niceAxis.ceiling;
  const hasAnyTraffic =
    series.some((s) => s.clicks > 0) || (!isHourly && visitors.some((v) => v.visitors > 0));

  const points: ChartPoint[] = series.map((item, i) => {
    const x =
      series.length <= 1 ? padLeft + plotW / 2 : padLeft + (i / (series.length - 1)) * plotW;
    const yClicks = padTop + plotH - (item.clicks / yCeiling) * plotH;
    const yVisitors = padTop + plotH - (item.visitors / yCeiling) * plotH;
    return { ...item, x, yClicks, yVisitors };
  });

  const showClicks = effectiveMode === 'both' || effectiveMode === 'clicks';
  const showVisitors = !isHourly && (effectiveMode === 'both' || effectiveMode === 'visitors');

  const firstPt = points[0];
  const lastPt = points[points.length - 1];
  const utcToday = new Date().toISOString().slice(0, 10);
  const hasIncompleteLastDay = !isHourly && points.length >= 2 && lastPt?.key === utcToday;
  const solidPoints = hasIncompleteLastDay ? points.slice(0, -1) : points;
  const solidLastPt = solidPoints[solidPoints.length - 1];
  const tailPoints = hasIncompleteLastDay ? points.slice(-2) : [];

  const clicksLine = showClicks
    ? buildSmoothLinePath(solidPoints.map((p) => ({ x: p.x, y: p.yClicks })))
    : '';
  const clicksTailLine =
    showClicks && hasIncompleteLastDay
      ? buildSmoothLinePath(tailPoints.map((p) => ({ x: p.x, y: p.yClicks })))
      : '';
  const visitorsLine = showVisitors
    ? buildSmoothLinePath(solidPoints.map((p) => ({ x: p.x, y: p.yVisitors })))
    : '';
  const visitorsTailLine =
    showVisitors && hasIncompleteLastDay
      ? buildSmoothLinePath(tailPoints.map((p) => ({ x: p.x, y: p.yVisitors })))
      : '';

  const clicksArea =
    clicksLine && firstPt && solidLastPt
      ? `${clicksLine} L ${solidLastPt.x} ${baseY} L ${firstPt.x} ${baseY} Z`
      : '';
  const clicksTailArea =
    clicksTailLine && solidLastPt && lastPt
      ? `${clicksTailLine} L ${lastPt.x} ${baseY} L ${solidLastPt.x} ${baseY} Z`
      : '';
  const visitorsArea =
    effectiveMode === 'visitors' && visitorsLine && firstPt && solidLastPt
      ? `${visitorsLine} L ${solidLastPt.x} ${baseY} L ${firstPt.x} ${baseY} Z`
      : '';
  const visitorsTailArea =
    effectiveMode === 'visitors' && visitorsTailLine && solidLastPt && lastPt
      ? `${visitorsTailLine} L ${lastPt.x} ${baseY} L ${solidLastPt.x} ${baseY} Z`
      : '';

  const yTicks = niceAxis.ticks.map((value) => ({
    value,
    y: padTop + plotH * (1 - value / yCeiling),
  }));

  // 防止末两个时间刻度重叠：当倒数刻度与最后一个刻度间距过小时跳过，优先保留首尾时间标签。
  const maxXTickCount = isHourly ? (width < 480 ? 4 : 6) : width < 480 ? 5 : 7;
  const minTickGap = isHourly ? 56 : 48;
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
  const activeAnchorY = activePoint
    ? effectiveMode === 'visitors'
      ? activePoint.yVisitors
      : activePoint.yClicks
    : 0;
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
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-4 text-xs text-ink-secondary">
          {showClicks && (
            <span className="inline-flex items-center gap-1.5 font-medium text-ink">
              <span className="inline-block h-0.5 w-4 rounded bg-ink" />
              点击次数
            </span>
          )}
          {showVisitors && (
            <span className="inline-flex items-center gap-1.5 font-medium text-ink">
              <span className="inline-block h-0.5 w-4 border-t-2 border-dashed border-emerald-600" />
              独立访客 (UV)
            </span>
          )}
        </div>

        {!isHourly && (
          <SegmentedControl<ChartMode>
            ariaLabel="切换趋势指标"
            value={effectiveMode}
            onChange={setMode}
            options={[
              { value: 'both', label: '双线对比' },
              { value: 'clicks', label: '仅点击' },
              { value: 'visitors', label: '仅访客' },
            ]}
          />
        )}
      </div>

      <div ref={containerRef} className="relative">
        <svg
          tabIndex={0}
          viewBox={`0 0 ${width} ${height}`}
          style={{ width: '100%', height: `${height}px` }}
          className="block overflow-visible rounded-lg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink select-none"
          role="img"
          aria-label={
            isHourly
              ? '短链每小时点击趋势图，可用左右方向键查看整点详情'
              : '短链每日点击与访客趋势图，可用左右方向键查看每日详情'
          }
          onMouseLeave={() => setActiveIdx(null)}
          onKeyDown={handleKeyDown}
        >
          <defs>
            {/* 手绘斜线铅笔填充纹理 */}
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
                stroke={effectiveMode === 'visitors' ? '#059669' : '#1F1E1B'}
                strokeWidth="1.2"
                strokeOpacity="0.14"
              />
            </pattern>
          </defs>

          {/* 水平虚线网格 + Y 轴刻度 */}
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

          {/* 手绘斜线面积填充 */}
          {clicksArea && <path d={clicksArea} fill={`url(#${hatchId})`} />}
          {clicksTailArea && (
            <path d={clicksTailArea} fill={`url(#${hatchId})`} fillOpacity="0.45" />
          )}
          {visitorsArea && <path d={visitorsArea} fill={`url(#${hatchId})`} />}
          {visitorsTailArea && (
            <path d={visitorsTailArea} fill={`url(#${hatchId})`} fillOpacity="0.45" />
          )}

          {/* 点击实线 + UV 虚线（当日未完结时末端改为虚线 + 空心圆点） */}
          {visitorsLine && (
            <path
              d={visitorsLine}
              fill="none"
              stroke="#059669"
              strokeWidth="2.2"
              strokeDasharray="5 4"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}
          {visitorsTailLine && (
            <path
              d={visitorsTailLine}
              fill="none"
              stroke="#059669"
              strokeWidth="2"
              strokeDasharray="3 4"
              strokeOpacity="0.65"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}
          {clicksLine && (
            <path
              d={clicksLine}
              fill="none"
              stroke="#1F1E1B"
              strokeWidth="2.4"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}
          {clicksTailLine && (
            <path
              d={clicksTailLine}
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
              cy={effectiveMode === 'visitors' ? lastPt.yVisitors : lastPt.yClicks}
              r="3.8"
              fill="#FDFBF6"
              stroke={effectiveMode === 'visitors' ? '#059669' : '#1F1E1B'}
              strokeWidth="1.9"
            />
          )}
          {/* 单日查询仅有一个数据点，折线路径长度为零；补绘垂直虚线与纸墨圆点使其直观可见 */}
          {points.length === 1 && firstPt && safeActiveIdx !== 0 && (
            <g>
              <line
                x1={firstPt.x}
                x2={firstPt.x}
                y1={Math.min(
                  showClicks ? firstPt.yClicks : baseY,
                  showVisitors ? firstPt.yVisitors : baseY,
                )}
                y2={baseY}
                stroke="#1F1E1B"
                strokeDasharray="3 3"
                strokeOpacity="0.45"
                strokeWidth="1.2"
              />
              {showVisitors && (
                <circle
                  cx={firstPt.x}
                  cy={firstPt.yVisitors}
                  r="4.2"
                  fill="#A7F3D0"
                  stroke="#059669"
                  strokeWidth="2"
                />
              )}
              {showClicks && (
                <circle
                  cx={firstPt.x}
                  cy={firstPt.yClicks}
                  r="4.8"
                  fill="#FEF08A"
                  stroke="#1F1E1B"
                  strokeWidth="2.2"
                />
              )}
            </g>
          )}

          {/* X 轴时间刻度 */}
          {xLabels.map((pt, idx) => (
            <text
              key={pt.key}
              x={pt.x}
              y={height - 8}
              textAnchor="middle"
              className="fill-muted-foreground font-mono text-xs"
            >
              {isHourly ? formatLocalHourTick(pt.key, xLabels[idx - 1]?.key) : pt.key.slice(5)}
            </text>
          ))}

          {/* 激活日期垂直引导线与高亮点 */}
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
              {showVisitors && (
                <circle
                  cx={activePoint.x}
                  cy={activePoint.yVisitors}
                  r="4.5"
                  fill="#A7F3D0"
                  stroke="#1F1E1B"
                  strokeWidth="2"
                />
              )}
              {showClicks && (
                <circle
                  cx={activePoint.x}
                  cy={activePoint.yClicks}
                  r="5"
                  fill="#FEF08A"
                  stroke="#1F1E1B"
                  strokeWidth="2.2"
                />
              )}
            </g>
          )}

          {/* 透明交互列：支持鼠标悬停与移动端触摸/点击 */}
          {points.map((pt, i) => {
            const colW = points.length <= 1 ? plotW : plotW / (points.length - 1);
            const left = Math.max(padLeft, pt.x - colW / 2);
            const right = Math.min(width - padRight, pt.x + colW / 2);
            return (
              <rect
                key={pt.key}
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

        {/* 智能避让气泡 Tooltip（波峰处自动下方展示，避免遮挡与边界溢出） */}
        {activePoint && (
          <div
            style={tooltipStyle}
            className="pointer-events-none absolute z-10 max-w-[calc(100%-0.5rem)] rounded-xl border-[1.5px] border-ink bg-card px-3 py-2 text-xs text-ink ink-shadow-sm"
          >
            <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs font-semibold text-muted-foreground">
              <span>{activePoint.tooltipLabel}</span>
              {hasIncompleteLastDay && safeActiveIdx === points.length - 1 && (
                <span className="rounded bg-hl-peach/70 px-1.5 py-0.5 font-sans text-xs font-medium text-ink">
                  今日统计中
                </span>
              )}
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-2.5 gap-y-1 font-mono font-bold tabular-nums">
              <span className="hl-swipe-yellow px-1">{formatNumber(activePoint.clicks)} 点击</span>
              {!isHourly && (
                <>
                  <span className="text-ink/30">·</span>
                  <span className="hl-swipe-mint px-1">
                    {formatNumber(activePoint.visitors)} UV
                  </span>
                </>
              )}
            </div>
          </div>
        )}

        {/* 无障碍屏幕阅读器实时播报 */}
        <div className="sr-only" aria-live="polite">
          {activePoint
            ? isHourly
              ? `${activePoint.tooltipLabel}：${activePoint.clicks} 次点击`
              : `${activePoint.tooltipLabel}：${activePoint.clicks} 次点击，${activePoint.visitors} 独立访客`
            : ''}
        </div>

        {/* 零流量引导浮层 */}
        {!hasAnyTraffic && (
          <div className="absolute inset-0 flex flex-col items-center justify-center rounded-xl bg-paper/85 backdrop-blur-[1px]">
            <CourierCat pose="empty" className="mb-1 h-16 w-24" />
            <p className="text-sm font-semibold text-ink">该时间范围内暂无点击记录</p>
            <p className="mt-1 text-xs text-ink-secondary">
              复制并访问一次短链，稍候即可在这里看到点击趋势。
            </p>
            <div className="mt-3">
              <CopyButton
                value={shortUrl}
                variant="pill"
                size="sm"
                label="复制短链测试"
                toastMessage={`已复制 ${shortUrl}`}
              />
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
