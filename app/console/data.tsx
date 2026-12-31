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

type SessionSyncEvent = { type: "reauth" | "logout" };
const sessionChannelName = "portolan:session";

function openSessionChannel(): BroadcastChannel | null {
  if (typeof BroadcastChannel === "undefined") return null;
  try {
    return new BroadcastChannel(sessionChannelName);
  } catch {
    return null;
  }
}

export function useConsole() {
  const [data, setData] = useState<Fleet>(empty);
  const [errors, setErrors] = useState<ResourceErrors>({});
  const [lastSuccess, setLastSuccess] = useState<Partial<Record<Resource, number>>>({});
  const [session, setSession] = useState<Session>("checking");
  const [expired, setExpired] = useState(false);
  const [info, setInfo] = useState<ApiSession | null>(null);
  const [connectionError, setConnectionError] = useState("");
  const [refreshing, setRefreshing] = useState(false);
  // fetchedAt is the reference clock for freshness checks; syncedAt marks the last complete read.
  const [fetchedAt, setFetchedAt] = useState(0);
  const [syncedAt, setSyncedAt] = useState(0);
  const sessionRef = useRef<Session>("checking");
  const inflight = useRef<AbortController | null>(null);
  const channelRef = useRef<BroadcastChannel | null>(null);
  // Orders not yet confirmed by the panel win over a refresh that read the previous one.
  const pendingOrder = useRef<Partial<Record<Sortable, string[]>>>({});
  const saving = useRef<Promise<unknown>>(Promise.resolve());

  const clear = useCallback(() => {
    setData(empty);
    setErrors({});
    setLastSuccess({});
    setSyncedAt(0);
  }, []);

  const exitToLogin = useCallback(() => {
    inflight.current?.abort();
    clear();
    setInfo(null);
    setExpired(false);
    setSession("login");
  }, [clear]);

  const broadcastSession = useCallback((type: SessionSyncEvent["type"]) => {
    try {
      channelRef.current?.postMessage({ type } satisfies SessionSyncEvent);
    } catch { /* Ignore closed or unavailable cross-tab channels. */ }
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
        return false;
      }
      clear();
      setSession("login");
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
    try {
      await save;
    } finally {
      if (pendingOrder.current[collection] === ids) {
        delete pendingOrder.current[collection];
        await refresh();
      }
    }
  }, [refresh]);

  const connect = useCallback(async (signal?: AbortSignal) => {
    try {
      setInfo(await api.session(signal));
      if (await refresh()) {
        setConnectionError("");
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
    sessionRef.current = session;
  }, [session]);

  useEffect(() => {
    api.onUnauthorized = () => {
      if (sessionRef.current === "ready") setExpired(true);
    };
    return () => {
      api.onUnauthorized = undefined;
    };
  }, []);

  useEffect(() => {
    const channel = openSessionChannel();
    if (!channel) return;
    channelRef.current = channel;
    let active = true;
    const onMessage = (event: MessageEvent<SessionSyncEvent>) => {
      const kind = event.data?.type;
      if (kind === "logout") {
        exitToLogin();
        return;
      }
      if (kind === "reauth") {
        void api.session().then((nextInfo) => {
          if (!active) return;
          setInfo(nextInfo);
          setExpired(false);
          setConnectionError("");
          if (sessionRef.current !== "ready") setSession("ready");
          void refresh();
        }).catch(() => undefined);
      }
    };
    channel.addEventListener("message", onMessage);
    return () => {
      active = false;
      channel.removeEventListener("message", onMessage);
      channel.close();
      if (channelRef.current === channel) channelRef.current = null;
    };
  }, [exitToLogin, refresh]);

  useEffect(() => {
    if (session !== "ready") return;
    if (expired) {
      let active = true;
      const checkRecovered = () => {
        if (document.visibilityState !== "visible") return;
        void api.session().then((nextInfo) => {
          if (!active) return;
          setInfo(nextInfo);
          setExpired(false);
          void refresh();
        }).catch(() => undefined);
      };
      document.addEventListener("visibilitychange", checkRecovered);
      return () => {
        active = false;
        document.removeEventListener("visibilitychange", checkRecovered);
      };
    }
    const refreshVisible = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    const timer = setInterval(refreshVisible, 15_000);
    document.addEventListener("visibilitychange", refreshVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", refreshVisible);
    };
  }, [expired, refresh, session]);

  async function login(token: string, code = "") {
    setInfo(await api.login(token, code));
    setExpired(false);
    broadcastSession("reauth");
    if (await refresh()) setSession("ready");
  }

  async function relogin(token: string, code = "") {
    setInfo(await api.login(token, code));
    setExpired(false);
    broadcastSession("reauth");
    await refresh();
  }

  async function logout() {
    try {
      await api.logout();
    } catch (error) {
      if (!(error instanceof ApiError && error.status === 401)) throw error;
    }
    broadcastSession("logout");
    exitToLogin();
  }

  // Reads the session again after a security setting changed.
  async function reloadSession() {
    setInfo(await api.session());
  }

  return { data, errors, lastSuccess, session, expired, info, connectionError, refreshing, fetchedAt, syncedAt, refresh, reorder, connect, login, relogin, exitToLogin, logout, reloadSession };
}

export type ConsoleControl = ReturnType<typeof useConsole>;

export type FleetContextValue = {
  data: Fleet;
  index: FleetIndex;
  errors: ResourceErrors;
  now: number;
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
