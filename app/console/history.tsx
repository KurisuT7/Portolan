"use client";

import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { ApiForward, ApiForwardProbeHistory } from "../lib/api";
import {
  HISTORY_BATCH_LIMIT,
  HISTORY_TTL_MS,
  isHistoryFresh,
  isMeasurableForward,
  isPollingHistoryRoute,
  mergeHistoryCache,
  pruneHistoryCache,
  staleHistoryIds,
  type HistoryCache,
} from "../lib/history";
import type { Route } from "../lib/routing";
import { api } from "./data";

export type HistoryContextValue = {
  entries: HistoryCache;
  getFresh: (id: string, now?: number) => ApiForwardProbeHistory | undefined;
  setHistory: (id: string, history: ApiForwardProbeHistory, fetchedAt?: number) => void;
};

const emptyEntries: HistoryCache = new Map();

const HistoryContext = createContext<HistoryContextValue>({
  entries: emptyEntries,
  getFresh: () => undefined,
  setHistory: () => undefined,
});

// 24-hour histories feed the route sparklines and initial forward detail view;
// they refresh every five minutes only on route views while the tab is visible.
export function HistoryProvider({
  route,
  forwards,
  requiredIds,
  children,
}: {
  route: Route;
  forwards: ApiForward[];
  requiredIds: string[];
  children: ReactNode;
}) {
  const [entries, setEntries] = useState<HistoryCache>(() => new Map());
  const entriesRef = useRef<HistoryCache>(entries);
  const validIdsRef = useRef<Set<string>>(new Set());
  const inFlightRef = useRef<Set<string>>(new Set());
  const controllersRef = useRef<Set<AbortController>>(new Set());
  const mountedRef = useRef(true);

  const validIdKey = useMemo(
    () => forwards.filter(isMeasurableForward).map((forward) => forward.id).sort().join(","),
    [forwards],
  );
  const requiredKey = requiredIds.join(",");
  const polling = isPollingHistoryRoute(route);

  useEffect(() => {
    mountedRef.current = true;
    const controllers = controllersRef.current;
    return () => {
      mountedRef.current = false;
      for (const controller of controllers) controller.abort();
      controllers.clear();
    };
  }, []);

  useEffect(() => {
    const valid = new Set(validIdKey ? validIdKey.split(",") : []);
    validIdsRef.current = valid;
    const pruned = pruneHistoryCache(entriesRef.current, valid);
    if (pruned !== entriesRef.current) {
      entriesRef.current = pruned;
      queueMicrotask(() => {
        if (mountedRef.current) setEntries(entriesRef.current);
      });
    }
  }, [validIdKey]);

  const fetchBatch = useCallback(async (ids: string[]) => {
    const pending = ids.filter((id) => !inFlightRef.current.has(id));
    if (!pending.length) return;
    for (let offset = 0; offset < pending.length; offset += HISTORY_BATCH_LIMIT) {
      const chunk = pending.slice(offset, offset + HISTORY_BATCH_LIMIT);
      for (const id of chunk) inFlightRef.current.add(id);
      const controller = new AbortController();
      controllersRef.current.add(controller);
      void api.probeHistories("24h", chunk, controller.signal)
        .then((fetched) => {
          if (!mountedRef.current || controller.signal.aborted) return;
          const next = mergeHistoryCache(entriesRef.current, fetched, Date.now(), validIdsRef.current);
          if (next !== entriesRef.current) {
            entriesRef.current = next;
            setEntries(next);
          }
        })
        .catch(() => undefined)
        .finally(() => {
          controllersRef.current.delete(controller);
          for (const id of chunk) inFlightRef.current.delete(id);
        });
    }
  }, []);

  useEffect(() => {
    if (!polling || !requiredKey) return;
    const list = requiredKey.split(",");
    const refreshVisible = () => {
      if (document.visibilityState !== "visible") return;
      const missing = staleHistoryIds(list, entriesRef.current, Date.now(), HISTORY_TTL_MS);
      if (missing.length > 0) void fetchBatch(missing);
    };
    const first = setTimeout(refreshVisible, 0);
    const timer = setInterval(refreshVisible, HISTORY_TTL_MS);
    document.addEventListener("visibilitychange", refreshVisible);
    return () => {
      clearTimeout(first);
      clearInterval(timer);
      document.removeEventListener("visibilitychange", refreshVisible);
    };
  }, [polling, requiredKey, fetchBatch]);

  const getFresh = useCallback((id: string, now = Date.now()) => {
    const entry = entriesRef.current.get(id);
    return isHistoryFresh(entry, now, HISTORY_TTL_MS) ? entry!.history : undefined;
  }, []);

  const setHistory = useCallback((id: string, history: ApiForwardProbeHistory, fetchedAt = Date.now()) => {
    const next = new Map(entriesRef.current);
    next.set(id, { history, fetchedAt });
    entriesRef.current = next;
    setEntries(next);
  }, []);

  const value = useMemo<HistoryContextValue>(
    () => ({ entries, getFresh, setHistory }),
    [entries, getFresh, setHistory],
  );

  return <HistoryContext.Provider value={value}>{children}</HistoryContext.Provider>;
}

export function useHistory(id: string) {
  return useContext(HistoryContext).entries.get(id)?.history;
}

export function useHistoryStore() {
  return useContext(HistoryContext);
}
