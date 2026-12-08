"use client";

import { useEffect, useMemo, useRef, useState, useSyncExternalStore, type KeyboardEvent, type PointerEvent, type RefObject } from "react";
import { clampChartIndex, nextChartIndex } from "../lib/chart";
import { sampleIndexAt } from "../lib/quality";
import { parseRoute, routeHref, type Route } from "../lib/routing";

export interface InteractiveChartOptions {
  count: number;
  selected: number | null;
  onSelect: (index: number | null) => void;
  padLeft: number;
  padRight: number;
}

export interface InteractiveChartSliderProps {
  role: "slider";
  tabIndex: number;
  "aria-valuemin": number;
  "aria-valuemax": number;
  "aria-valuenow": number;
  onPointerMove: (event: PointerEvent<SVGSVGElement>) => void;
  onPointerDown: (event: PointerEvent<SVGSVGElement>) => void;
  onPointerLeave: () => void;
  onKeyDown: (event: KeyboardEvent<SVGSVGElement>) => void;
  onBlur: () => void;
}

export interface InteractiveChartState {
  box: RefObject<HTMLDivElement | null>;
  width: number;
  plotWidth: number;
  bucket: number;
  active: number | null;
  sliderProps: InteractiveChartSliderProps;
}

export function useInteractiveChart({
  count,
  selected,
  onSelect,
  padLeft,
  padRight,
}: InteractiveChartOptions): InteractiveChartState {
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);

  useEffect(() => {
    const element = box.current;
    if (!element) return;
    const observer = new ResizeObserver(([entry]) => {
      if (entry) setWidth(Math.floor(entry.contentRect.width));
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  const plotWidth = Math.max(0, width - padLeft - padRight);
  const bucket = count ? plotWidth / count : 0;
  const active = clampChartIndex(selected, count);
  const max = Math.max(0, count - 1);

  function inspect(event: PointerEvent<SVGSVGElement>) {
    const bounds = event.currentTarget.getBoundingClientRect();
    onSelect(sampleIndexAt((event.clientX - bounds.left - padLeft) / Math.max(1, plotWidth), count));
  }

  function keyboard(event: KeyboardEvent<SVGSVGElement>) {
    const next = nextChartIndex(event.key, active, count);
    if (next == null) return;
    event.preventDefault();
    onSelect(next);
  }

  const clear = () => onSelect(null);

  const sliderProps: InteractiveChartSliderProps = {
    role: "slider",
    tabIndex: 0,
    "aria-valuemin": 0,
    "aria-valuemax": max,
    "aria-valuenow": active ?? max,
    onPointerMove: inspect,
    onPointerDown: inspect,
    onPointerLeave: clear,
    onKeyDown: keyboard,
    onBlur: clear,
  };

  return { box, width, plotWidth, bucket, active, sliderProps };
}

function subscribeHash(callback: () => void) {
  window.addEventListener("hashchange", callback);
  return () => window.removeEventListener("hashchange", callback);
}

export function useRoute() {
  const hash = useSyncExternalStore(subscribeHash, () => window.location.hash, () => "");
  return useMemo(() => parseRoute(hash), [hash]);
}

export function navigate(route: Route) {
  window.location.hash = routeHref(route);
}
