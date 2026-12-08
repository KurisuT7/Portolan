"use client";

import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, PortolanApi, type ApiSession } from "../lib/api";
import type { Fleet, FleetIndex } from "../lib/fleet";
import { applyOrder } from "../lib/order";

export const api = new PortolanApi();

export type Resource = keyof Fleet;
export type Sortable = "servers" | "forwards";
export type ResourceErrors = Partial<Record<Resource, string>>;

const resources: Resource[] = ["servers", "nodes", "forwards", "probes", "config", "cores", "traffic"];
const empty: Fleet = { servers: [], nodes: [], forwards: [], probes: [], config: [], cores: { targets: [], jobs: [] }, traffic: { items: [] } };

export const resourceNames: Record<Resource, string> = {
  servers: "服务器",
  nodes: "节点",
  forwards: "转发",
  probes: "延迟检测",
  config: "配置状态",
  cores: "核心版本",
  traffic: "流量",
};

export function errorText(error: unknown) {
  return error instanceof Error ? error.message : "操作失败，请重试";
}

export type Session = "checking" | "login" | "ready" | "error";

export function useConsole() {
  const [data, setData] = useState<Fleet>(empty);
  const [errors, setErrors] = useState<ResourceErrors>({});
  const [lastSuccess, setLastSuccess] = useState<Partial<Record<Resource, number>>>({});
  const [session, setSession] = useState<Session>("checking");
  const [expired, setExpired] = useState(false);
  const [sessionEpoch, setSessionEpoch] = useState(0);
  const [info, setInfo] = useState<ApiSession | null>(null);
  const [connectionError, setConnectionError] = useState("");
  const [refreshing, setRefreshing] = useState(false);
  // fetchedAt is the reference clock for freshness checks; syncedAt marks the last complete read.
  const [fetchedAt, setFetchedAt] = useState(0);
  const [syncedAt, setSyncedAt] = useState(0);
  const sessionRef = useRef<Session>("checking");
  const inflight = useRef<AbortController | null>(null);
  // Orders not yet confirmed by the panel win over a refresh that read the previous one.
  const pendingOrder = useRef<Partial<Record<Sortable, string[]>>>({});
  const saving = useRef<Promise<unknown>>(Promise.resolve());

  useEffect(() => {
    sessionRef.current = session;
  }, [session]);

  const clear = useCallback(() => {
    setData(empty);
    setErrors({});
    setLastSuccess({});
    setSyncedAt(0);
  }, []);

  const refresh = useCallback(async () => {
    inflight.current?.abort();
    const controller = new AbortController();
    inflight.current = controller;
    setRefreshing(true);
    const results = await Promise.allSettled(resources.map((key) => api[key](controller.signal)));
    if (controller.signal.aborted) return false;
    setRefreshing(false);
    if (results.some((result) => result.status === "rejected" && result.reason instanceof ApiError && result.reason.status === 401)) {
      if (sessionRef.current === "ready") {
        setExpired(true);
      } else {
        clear();
        setSession("login");
      }
      return false;
    }
    const now = api.panelNow();
    const loaded: Partial<Fleet> = {};
    const failures: ResourceErrors = {};
    const succeeded: Partial<Record<Resource, number>> = {};
    results.forEach((result, position) => {
      const key = resources[position];
      if (result.status === "fulfilled") {
        Object.assign(loaded, { [key]: result.value });
        succeeded[key] = now;
      } else {
        failures[key] = errorText(result.reason);
      }
    });
    for (const [key, ids] of Object.entries(pendingOrder.current) as [Sortable, string[]][]) {
      if (loaded[key]) Object.assign(loaded, { [key]: applyOrder<{ id: string }>(loaded[key], ids) });
    }
    setData((previous) => ({ ...previous, ...loaded }));
    setErrors(failures);
    setLastSuccess((previous) => ({ ...previous, ...succeeded }));
    setFetchedAt(now);
    if (!Object.keys(failures).length) setSyncedAt(now);
    return true;
  }, [clear]);

  // Shows the new order at once and saves orders one at a time, so the last arrangement is the one kept.
  const reorder = useCallback(async (collection: Sortable, ids: string[]) => {
    pendingOrder.current[collection] = ids;
    setData((previous) => ({ ...previous, [collection]: applyOrder<{ id: string }>(previous[collection], ids) }));
    const save = saving.current.then(() => api.reorder(collection, ids));
    saving.current = save.catch(() => undefined);
    let authFailed = false;
    try {
      await save;
    } catch (failure) {
      authFailed = failure instanceof ApiError && failure.authExpired;
      throw failure;
    } finally {
      if (pendingOrder.current[collection] === ids) {
        delete pendingOrder.current[collection];
        if (!authFailed) await refresh();
      }
    }
  }, [refresh]);

  const connect = useCallback(async (signal?: AbortSignal) => {
    try {
      setInfo(await api.session(signal));
      if (await refresh()) {
        setConnectionError("");
        setExpired(false);
        setSession("ready");
      }
    } catch (error) {
      if (signal?.aborted) return;
      setConnectionError(errorText(error));
      setSession(error instanceof ApiError && error.status === 401 ? "login" : "error");
    }
  }, [refresh]);

  useEffect(() => {
    const controller = new AbortController();
    // Start after commit; connect only updates state once the session request settles.
    queueMicrotask(() => void connect(controller.signal));
    return () => {
      controller.abort();
      inflight.current?.abort();
    };
  }, [connect]);

  useEffect(() => {
    if (session !== "ready") return;
    return api.onAuthExpired(() => {
      inflight.current?.abort();
      setRefreshing(false);
      setExpired(true);
    });
  }, [session]);

  useEffect(() => {
    if (session !== "ready" || expired) return;
    const refreshVisible = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    const timer = setInterval(refreshVisible, 15_000);
    document.addEventListener("visibilitychange", refreshVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", refreshVisible);
    };
  }, [refresh, session, expired]);

  async function login(token: string, code = "") {
    setInfo(await api.login(token, code));
    const wasReady = sessionRef.current === "ready";
    setExpired(false);
    if (wasReady) setSessionEpoch((value) => value + 1);
    if (await refresh()) setSession("ready");
  }

  async function logout() {
    try {
      await api.logout();
    } catch (failure) {
      if (!(failure instanceof ApiError && failure.status === 401)) throw failure;
    }
    inflight.current?.abort();
    clear();
    setInfo(null);
    setExpired(false);
    setSession("login");
  }

  // Reads the session again after a security setting changed.
  async function reloadSession() {
    setInfo(await api.session());
  }

  return { data, errors, lastSuccess, session, expired, sessionEpoch, info, connectionError, refreshing, fetchedAt, syncedAt, refresh, reorder, connect, login, logout, reloadSession };
}

export type ConsoleControl = ReturnType<typeof useConsole>;

export type FleetContextValue = {
  data: Fleet;
  index: FleetIndex;
  errors: ResourceErrors;
  now: number;
  sessionEpoch: number;
  refresh: () => Promise<boolean>;
  reorder: (collection: Sortable, ids: string[]) => Promise<void>;
  // Version of the running panel.
  version: string;
  // Version of the Agent this panel installs, compared with the version each Agent reports.
  agentVersion: string;
};

const FleetContext = createContext<FleetContextValue | null>(null);

export function FleetProvider({ value, children }: { value: FleetContextValue; children: ReactNode }) {
  return <FleetContext.Provider value={value}>{children}</FleetContext.Provider>;
}

export function useFleet() {
  const value = useContext(FleetContext);
  if (!value) throw new Error("useFleet must be used inside FleetProvider");
  return value;
}
