import type { ApiForward, ApiForwardProbeHistory, ProbeHistoryRange } from "./api";
import { targetsServer, type FleetIndex } from "./fleet.ts";
import type { Route } from "./routing.ts";

export const HISTORY_TTL_MS = 300_000;
export const HISTORY_BATCH_LIMIT = 200;

export type HistoryEntry = {
  history: ApiForwardProbeHistory;
  fetchedAt: number;
};

export type HistoryCache = Map<string, HistoryEntry>;

export function isMeasurableForward(forward: Pick<ApiForward, "enabled" | "networks">) {
  return forward.enabled && forward.networks.includes("tcp");
}

export function isPollingHistoryRoute(route: Route) {
  return route.page === "overview" || route.page === "forwards" || route.page === "server";
}

// Returns sorted enabled TCP forward IDs needed by the active route.
export function requiredHistoryIds(route: Route, forwards: ApiForward[], index: FleetIndex): string[] {
  if (route.page === "overview") {
    return forwards.filter(isMeasurableForward).map((forward) => forward.id).sort();
  }
  if (route.page === "forwards") {
    return forwards
      .filter((forward) => isMeasurableForward(forward) && (!route.server || forward.ingress_server_id === route.server))
      .map((forward) => forward.id)
      .sort();
  }
  if (route.page === "server") {
    const outgoing = index.forwardsByIngress.get(route.id) ?? [];
    const incoming = forwards.filter((forward) => forward.ingress_server_id !== route.id && targetsServer(forward, route.id, index));
    const ids = new Set<string>();
    for (const forward of outgoing) {
      if (isMeasurableForward(forward)) ids.add(forward.id);
    }
    for (const forward of incoming) {
      if (isMeasurableForward(forward)) ids.add(forward.id);
    }
    return [...ids].sort();
  }
  return [];
}

export function isHistoryFresh(entry: HistoryEntry | undefined, now: number, ttlMs = HISTORY_TTL_MS) {
  return !!entry && now - entry.fetchedAt < ttlMs;
}

export function staleHistoryIds(requiredIds: string[], cache: HistoryCache, now: number, ttlMs = HISTORY_TTL_MS): string[] {
  return requiredIds.filter((id) => !isHistoryFresh(cache.get(id), now, ttlMs));
}

export function pruneHistoryCache(cache: HistoryCache, validIds: ReadonlySet<string>): HistoryCache {
  let changed = false;
  for (const id of cache.keys()) {
    if (!validIds.has(id)) {
      changed = true;
      break;
    }
  }
  if (!changed) return cache;
  const next = new Map<string, HistoryEntry>();
  for (const [id, entry] of cache) {
    if (validIds.has(id)) next.set(id, entry);
  }
  return next;
}

export function mergeHistoryCache(
  cache: HistoryCache,
  fetched: Record<string, ApiForwardProbeHistory>,
  fetchedAt: number,
  allowedIds?: ReadonlySet<string>,
): HistoryCache {
  const keys = Object.keys(fetched);
  if (!keys.length) return cache;
  const next = new Map(cache);
  let changed = false;
  for (const id of keys) {
    if (allowedIds && !allowedIds.has(id)) continue;
    next.set(id, { history: fetched[id], fetchedAt });
    changed = true;
  }
  return changed ? next : cache;
}

export function shouldReuseCachedHistory(
  range: ProbeHistoryRange,
  version: number,
  reload: number,
  entry: HistoryEntry | undefined,
  now: number,
  ttlMs = HISTORY_TTL_MS,
) {
  return range === "24h" && version === 0 && reload === 0 && isHistoryFresh(entry, now, ttlMs);
}
