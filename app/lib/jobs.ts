import type { ApiJob, ApiServer } from "./api";
import { parseTime } from "./format.ts";
import type { StatusTone } from "./status.ts";

export type JobTypeFilter = "all" | "sync" | "update-sing-box" | "update-realm" | "update-agent" | "probe";
export type JobStateFilter = "all" | ApiJob["state"];

export type JobFilters = {
  server?: string;
  type: JobTypeFilter;
  state: JobStateFilter;
  query: string;
};

export const jobTypeOptions: ReadonlyArray<{ value: JobTypeFilter; label: string }> = [
  { value: "all", label: "全部类型" },
  { value: "sync", label: "配置同步" },
  { value: "update-sing-box", label: "sing-box" },
  { value: "update-realm", label: "Realm" },
  { value: "update-agent", label: "Agent" },
  { value: "probe", label: "即时探测" },
];

export const jobStateOptions: ReadonlyArray<{ value: JobStateFilter; label: string }> = [
  { value: "all", label: "全部状态" },
  { value: "running", label: "执行中" },
  { value: "pending", label: "排队中" },
  { value: "succeeded", label: "成功" },
  { value: "failed", label: "失败" },
];

const typeLabels: Record<string, string> = {
  sync: "配置同步",
  "update-sing-box": "更新 sing-box",
  "update-realm": "更新 Realm",
  "update-agent": "更新 Agent",
  probe: "即时探测",
};

const stateLabels: Record<ApiJob["state"], string> = {
  pending: "排队中",
  running: "执行中",
  succeeded: "成功",
  failed: "失败",
};

const stateTones: Record<ApiJob["state"], StatusTone> = {
  pending: "neutral",
  running: "warn",
  succeeded: "good",
  failed: "bad",
};

const fallbackFailureMessage = "任务执行失败，请检查该服务器的 Agent 日志。";

export function jobTypeLabel(type: string) {
  return typeLabels[type] ?? (type || "未知任务");
}

export function jobStateLabel(state: ApiJob["state"]) {
  return stateLabels[state] ?? state;
}

export function jobStateTone(state: ApiJob["state"]): StatusTone {
  return stateTones[state] ?? "neutral";
}

function formatDurationMs(ms: number) {
  const clamped = Math.max(0, Math.round(ms));
  if (clamped < 1000) return `${clamped} ms`;
  if (clamped < 60_000) return `${(clamped / 1000).toFixed(1)} 秒`;
  if (clamped < 3_600_000) {
    const minutes = Math.floor(clamped / 60_000);
    const seconds = Math.floor((clamped % 60_000) / 1000);
    return seconds ? `${minutes} 分 ${seconds} 秒` : `${minutes} 分`;
  }
  const hours = Math.floor(clamped / 3_600_000);
  const minutes = Math.floor((clamped % 3_600_000) / 60_000);
  return minutes ? `${hours} 小时 ${minutes} 分` : `${hours} 小时`;
}

export function jobDuration(job: Pick<ApiJob, "state" | "started_at" | "finished_at">, now = Date.now()) {
  const started = parseTime(job.started_at);
  if (started == null) return "—";
  const finished = parseTime(job.finished_at);
  if (finished != null) return formatDurationMs(finished - started);
  if (job.state === "running") return formatDurationMs(now - started);
  return "—";
}

// Extracts only the structured "message" field; malformed or legacy raw output never renders.
export function jobResultMessage(job: Pick<ApiJob, "state" | "result">) {
  if (job.result) {
    try {
      const parsed: unknown = JSON.parse(job.result);
      if (parsed && typeof parsed === "object" && "message" in parsed && typeof parsed.message === "string" && parsed.message.trim()) {
        return parsed.message.trim();
      }
    } catch {
      /* Legacy or malformed result text is replaced with a fixed fallback below. */
    }
  }
  if (job.state === "failed") return fallbackFailureMessage;
  return "";
}

export function jobServerLabel(serverId: string, servers: Map<string, Pick<ApiServer, "id" | "name">>) {
  const server = servers.get(serverId);
  if (server) return { name: server.name, deleted: false };
  return { name: `已删除服务器 (${serverId})`, deleted: true };
}

export function filterJobs(
  jobs: ApiJob[],
  filters: JobFilters,
  servers: Map<string, Pick<ApiServer, "id" | "name">>,
) {
  const needle = filters.query.trim().toLowerCase();
  return jobs.filter((job) => {
    if (filters.server && job.server_id !== filters.server) return false;
    if (filters.type !== "all" && job.type !== filters.type) return false;
    if (filters.state !== "all" && job.state !== filters.state) return false;
    if (!needle) return true;
    const serverName = servers.get(job.server_id)?.name ?? "";
    const text = [
      job.id,
      job.server_id,
      serverName,
      job.type,
      jobTypeLabel(job.type),
      jobStateLabel(job.state),
      jobResultMessage(job),
    ].join(" ").toLowerCase();
    return text.includes(needle);
  });
}
