"use client";

import { createContext, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { ApiForward, ApiForwardProbeHistory } from "../lib/api";
import { api, errorText } from "./data";

const POLL_INTERVAL_MS = 300_000;

export type HistoryContextValue = {
  histories: Map<string, ApiForwardProbeHistory>;
  error: string | null;
};

const HistoryContext = createContext<HistoryContextValue>({
  histories: new Map(),
  error: null,
});

// 24-hour histories feed the route sparklines; they change slowly, so they refresh every five minutes
// on routes that render RouteGrid while the tab is visible.
export function HistoryProvider({ forwards, active, children }: { forwards: ApiForward[]; active: boolean; children: ReactNode }) {
  const [rawHistories, setRawHistories] = useState<Map<string, ApiForwardProbeHistory>>(new Map());
  const [rawError, setRawError] = useState<string | null>(null);
  const lastFetchedAt = useRef(0);
  const cachedIds = useRef<Set<string>>(new Set());
  const inflight = useRef<AbortController | null>(null);

  // Sorted so that rearranging the cards does not reload every history.
  const idsKey = forwards
    .filter((forward) => forward.enabled && forward.networks.includes("tcp"))
    .map((forward) => forward.id)
    .sort()
    .join(",");

  useEffect(() => {
    const allowed = new Set(idsKey ? idsKey.split(",") : []);
    for (const id of cachedIds.current) {
      if (!allowed.has(id)) cachedIds.current.delete(id);
    }
    if (!idsKey) {
      lastFetchedAt.current = 0;
    }
  }, [idsKey]);

  useEffect(() => {
    if (!active || !idsKey) return;
    const activeIds = idsKey.split(",");
    const allowed = new Set(activeIds);
    let disposed = false;

    async function load() {
      inflight.current?.abort();
      const controller = new AbortController();
      inflight.current = controller;
      try {
        const loaded = await api.probeHistories("24h", undefined, controller.signal);
        if (disposed || controller.signal.aborted) return;
        const next = new Map<string, ApiForwardProbeHistory>();
        for (const [id, history] of Object.entries(loaded)) {
          if (allowed.has(id)) next.set(id, history);
        }
        cachedIds.current = new Set(activeIds);
        lastFetchedAt.current = Date.now();
        setRawHistories(next);
        setRawError(null);
      } catch (failure) {
        if (disposed || controller.signal.aborted) return;
        setRawError(errorText(failure));
      } finally {
        if (inflight.current === controller) inflight.current = null;
      }
    }

    const isStale = () => lastFetchedAt.current === 0 || Date.now() - lastFetchedAt.current >= POLL_INTERVAL_MS;
    const hasMissingId = () => activeIds.some((id) => !cachedIds.current.has(id));

    const first = setTimeout(() => {
      if (document.visibilityState === "visible" && (isStale() || hasMissingId())) {
        void load();
      }
    }, 0);

    const timer = setInterval(() => {
      if (document.visibilityState === "visible") void load();
    }, POLL_INTERVAL_MS);

    const onVisibilityChange = () => {
      if (document.visibilityState === "visible" && (isStale() || hasMissingId())) {
        void load();
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);

    return () => {
      disposed = true;
      inflight.current?.abort();
      inflight.current = null;
      clearTimeout(first);
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [active, idsKey]);

  const histories = useMemo(() => {
    const allowed = new Set(idsKey ? idsKey.split(",") : []);
    let pruned = false;
    const next = new Map<string, ApiForwardProbeHistory>();
    for (const [id, history] of rawHistories) {
      if (allowed.has(id)) next.set(id, history);
      else pruned = true;
    }
    return pruned ? next : rawHistories;
  }, [rawHistories, idsKey]);

  const error = idsKey ? rawError : null;
  const value = useMemo(() => ({ histories, error }), [histories, error]);

  return <HistoryContext.Provider value={value}>{children}</HistoryContext.Provider>;
}

export function useHistory(id: string) {
  return useContext(HistoryContext).histories.get(id);
}

export function useHistoryState() {
  return useContext(HistoryContext);
}
