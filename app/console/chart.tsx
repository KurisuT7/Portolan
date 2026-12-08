"use client";

import { useEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import type { ApiForwardProbeHistory } from "../lib/api";
import { formatHourMinute, formatMonthDayTime } from "../lib/format";
import { chartScale, formatProbeWindow, getProbePointWindow, hasLatency, latencyRuns, latencySegments, probeStatusLabel, sampleIndexAt } from "../lib/quality";

const height = 236;
const pad = { top: 24, right: 10, bottom: 46, left: 46 };
const plotHeight = height - pad.top - pad.bottom;
const stripY = pad.top + plotHeight + 10;

export function LatencyChart({ history, selected, onSelect }: {
  history: ApiForwardProbeHistory;
  selected: number | null;
  onSelect: (index: number | null) => void;
}) {
  const box = useRef<HTMLDivElement>(null);
  const boundsRef = useRef<DOMRect | null>(null);
  const lastDispatchedRef = useRef<number | null>(null);
  const [width, setWidth] = useState(0);
  useEffect(() => {
    const observer = new ResizeObserver(([entry]) => {
      boundsRef.current = null;
      setWidth(Math.floor(entry.contentRect.width));
    });
    observer.observe(box.current!);
    return () => observer.disconnect();
  }, []);

  const points = history.points;
  const count = points.length;
  const fromSummary = history.summary.from;
  const toSummary = history.summary.to;
  const active = selected != null && count > 0 ? Math.min(count - 1, Math.max(0, selected)) : null;

  useEffect(() => {
    lastDispatchedRef.current = active;
  }, [active]);

  const geometry = useMemo(() => {
    const plotWidth = Math.max(0, width - pad.left - pad.right);
    const bucket = count ? plotWidth / count : 0;
    let hasMeasured = false;
    let maxLatency = 20;
    for (const point of points) {
      if (hasLatency(point)) {
        hasMeasured = true;
        const scaled = point.latency * 1.1;
        if (scaled > maxLatency) maxLatency = scaled;
      }
    }
    const { step, maximum } = chartScale(maxLatency);
    const ticks = Array.from({ length: Math.round(maximum / step) + 1 }, (_, position) => position * step);
    const runs = latencyRuns(points);
    const yOffset = (latency: number) => plotHeight - Math.min(1, latency / maximum) * plotHeight;
    const areaPaths = runs
      .filter((run) => run.length > 1)
      .map((run) => ({
        key: `area-${run[0]}`,
        d: `M${((run[0] + 0.5) * bucket).toFixed(1)},${plotHeight} ${run.map((index) => `L${((index + 0.5) * bucket).toFixed(1)},${yOffset(points[index].latency).toFixed(1)}`).join(" ")} L${((run.at(-1)! + 0.5) * bucket).toFixed(1)},${plotHeight} Z`,
      }));
    const singleDots = runs
      .filter((run) => run.length === 1)
      .map((run) => ({
        key: run[0],
        cx: (run[0] + 0.5) * bucket,
        cy: yOffset(points[run[0]].latency),
      }));
    const linePaths = latencySegments(points, plotWidth, plotHeight, maximum, runs);
    const from = Date.parse(fromSummary);
    const to = Date.parse(toSummary);
    const timeTicks = width < 520 ? 3 : 5;
    const multiDay = to - from > 86_400_000;
    const xTicks = Array.from({ length: timeTicks }, (_, position) => {
      const fraction = position / (timeTicks - 1);
      const timestamp = from + (to - from) * fraction;
      const label = Number.isFinite(timestamp)
        ? (multiDay ? formatMonthDayTime(timestamp) : formatHourMinute(timestamp))
        : "";
      return {
        position,
        x: pad.left + plotWidth * fraction,
        anchor: (position === 0 ? "start" : position === timeTicks - 1 ? "end" : "middle") as "start" | "end" | "middle",
        label,
      };
    });
    return { plotWidth, bucket, hasMeasured, maximum, ticks, areaPaths, singleDots, linePaths, xTicks };
  }, [points, count, fromSummary, toSummary, width]);

  const { plotWidth, bucket, hasMeasured, maximum, ticks, areaPaths, singleDots, linePaths, xTicks } = geometry;
  const x = (index: number) => pad.left + (index + 0.5) * bucket;
  const y = (latency: number) => pad.top + plotHeight - Math.min(1, latency / maximum) * plotHeight;

  const staticLayers = useMemo(() => (
    <>
      {ticks.map((tick) => {
        const tickY = pad.top + plotHeight - Math.min(1, tick / maximum) * plotHeight;
        return (
          <g key={tick}>
            <line className="chart-grid" x1={pad.left} x2={pad.left + plotWidth} y1={tickY} y2={tickY} />
            <text className="chart-axis" x={pad.left - 8} y={tickY + 4} textAnchor="end">{tick}</text>
          </g>
        );
      })}
      <text className="chart-axis" x={pad.left - 8} y={11} textAnchor="end">ms</text>
      {points.map((point, index) => point.status === "down" && (
        <rect key={point.checked_at} className="chart-outage" x={pad.left + index * bucket} y={pad.top} width={Math.max(1, bucket)} height={plotHeight} />
      ))}
      {!hasMeasured && (
        <text className="chart-empty" x={pad.left + plotWidth / 2} y={pad.top + plotHeight / 2} textAnchor="middle">此时段没有成功的 TCP 建连</text>
      )}
      <defs>
        <linearGradient id="chart-fill" x1="0" x2="0" y1="0" y2="1">
          <stop offset="0" className="chart-fill-top" />
          <stop offset="1" className="chart-fill-bottom" />
        </linearGradient>
      </defs>
      <g transform={`translate(${pad.left} ${pad.top})`}>
        {areaPaths.map((area) => (
          <path key={area.key} className="chart-area" d={area.d} />
        ))}
        {singleDots.map((dot) => (
          <circle key={dot.key} className="chart-dot" cx={dot.cx} cy={dot.cy} r={2.2} />
        ))}
        {linePaths.map((path) => <path key={path} className="chart-line" d={path} />)}
      </g>
      {points.map((point, index) => (
        <rect
          key={point.checked_at}
          className={`chart-cell cell-${point.status}`}
          x={pad.left + index * bucket + (bucket > 3 ? 0.5 : 0)}
          y={stripY}
          width={Math.max(1, bucket - (bucket > 3 ? 1 : 0))}
          height={6}
          rx={1}
        />
      ))}
      {xTicks.map((tick) => (
        <text key={tick.position} className="chart-axis" x={tick.x} y={height - 10} textAnchor={tick.anchor}>
          {tick.label}
        </text>
      ))}
    </>
  ), [points, plotWidth, bucket, hasMeasured, maximum, ticks, areaPaths, singleDots, linePaths, xTicks]);

  const activePoint = active == null ? undefined : points[active];
  const activeWindow = active == null ? null : getProbePointWindow(points, active, toSummary);

  function selectAtPointer(event: PointerEvent<SVGSVGElement>, refreshBounds: boolean) {
    if (!count) return;
    const bounds = refreshBounds || !boundsRef.current
      ? (boundsRef.current = event.currentTarget.getBoundingClientRect())
      : boundsRef.current;
    const index = sampleIndexAt((event.clientX - bounds.left - pad.left) / Math.max(1, plotWidth), count);
    if (index < 0 || index === active || index === lastDispatchedRef.current) return;
    lastDispatchedRef.current = index;
    onSelect(index);
  }
  function handlePointerEnter(event: PointerEvent<SVGSVGElement>) {
    boundsRef.current = event.currentTarget.getBoundingClientRect();
  }
  function handlePointerMove(event: PointerEvent<SVGSVGElement>) {
    selectAtPointer(event, false);
  }
  function handlePointerDown(event: PointerEvent<SVGSVGElement>) {
    selectAtPointer(event, true);
  }
  function handlePointerLeave() {
    boundsRef.current = null;
    if (active == null && lastDispatchedRef.current == null) return;
    lastDispatchedRef.current = null;
    onSelect(null);
  }
  function handleBlur() {
    if (active == null && lastDispatchedRef.current == null) return;
    lastDispatchedRef.current = null;
    onSelect(null);
  }
  function keyboard(event: KeyboardEvent<SVGSVGElement>) {
    const moves: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1 };
    if (!count || !(event.key in moves || event.key === "Home" || event.key === "End")) return;
    event.preventDefault();
    const current = active ?? count - 1;
    const next = event.key === "Home"
      ? 0
      : event.key === "End"
        ? count - 1
        : Math.min(count - 1, Math.max(0, current + moves[event.key]));
    if (next === active && next === lastDispatchedRef.current) return;
    lastDispatchedRef.current = next;
    onSelect(next);
  }

  return (
    <div className="chart" ref={box}>
      {width > 0 && (
        <svg
          width={width}
          height={height}
          role="slider"
          tabIndex={0}
          aria-label="延迟历史，方向键选择时段"
          aria-valuemin={0}
          aria-valuemax={Math.max(0, count - 1)}
          aria-valuenow={active ?? Math.max(0, count - 1)}
          aria-valuetext={activePoint && activeWindow ? `${formatProbeWindow(activeWindow.start, activeWindow.end)} ${probeStatusLabel(activePoint.status)}` : "最近时段"}
          onPointerEnter={handlePointerEnter}
          onPointerMove={handlePointerMove}
          onPointerDown={handlePointerDown}
          onPointerLeave={handlePointerLeave}
          onKeyDown={keyboard}
          onBlur={handleBlur}
        >
          {staticLayers}
          {active != null && (
            <g className="chart-cursor">
              <line x1={x(active)} x2={x(active)} y1={pad.top} y2={stripY + 6} />
              {activePoint && hasLatency(activePoint) && <circle cx={x(active)} cy={y(activePoint.latency)} r={4} />}
            </g>
          )}
        </svg>
      )}
    </div>
  );
}
