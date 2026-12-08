import type { ApiCores, ApiForward, ApiForwardProbe, ApiJob, ApiNode, ApiServer, ApiTraffic } from "./api";
import { agentUpdateState } from "./agent.ts";
import { coreLabels, coreNames, coresReady, coreTarget, missingCores, serverCoreState } from "./cores.ts";
import { formatEndpoint } from "./endpoints.ts";
import { relativeTime } from "./format.ts";
import { protocolLabels } from "./nodes.ts";
import { probeState } from "./quality.ts";
import { configurationState, forwardUnit, realmForwardId, serverState, stoppedUnits, unitDetail, unitState, type StatusTone } from "./status.ts";
import { indexTraffic } from "./traffic.ts";
import type { Route } from "./routing.ts";

export type Fleet = {
  servers: ApiServer[];
  nodes: ApiNode[];
  forwards: ApiForward[];
  probes: ApiForwardProbe[];
  config: ApiJob[];
  cores: ApiCores;
  traffic: ApiTraffic;
};

export type FleetIndex = ReturnType<typeof buildIndex>;

function groupBy<T>(items: T[], key: (item: T) => string) {
  const groups = new Map<string, T[]>();
  for (const item of items) {
    const list = groups.get(key(item));
    if (list) list.push(item);
    else groups.set(key(item), [item]);
  }
  return groups;
}

export function buildIndex(fleet: Fleet) {
  const config = new Map<string, ApiJob>();
  for (const job of fleet.config) if (!config.has(job.server_id)) config.set(job.server_id, job);
  return {
    servers: new Map(fleet.servers.map((server) => [server.id, server])),
    nodes: new Map(fleet.nodes.map((node) => [node.id, node])),
    forwards: new Map(fleet.forwards.map((forward) => [forward.id, forward])),
    probes: new Map(fleet.probes.map((probe) => [probe.forward_id, probe])),
    config,
    nodesByServer: groupBy(fleet.nodes, (node) => node.server_id),
    forwardsByIngress: groupBy(fleet.forwards, (forward) => forward.ingress_server_id),
    traffic: indexTraffic(fleet.traffic),
  };
}

export function forwardTarget(forward: ApiForward, index: FleetIndex) {
  const node = forward.target_node_id ? index.nodes.get(forward.target_node_id) : undefined;
  const server = index.servers.get(node?.server_id || forward.target_server_id || "");
  return {
    node,
    server,
    title: node?.name || server?.name || forward.target_host,
    kind: node ? protocolLabels[node.protocol] : server ? "服务器端口" : "自定义地址",
    endpoint: formatEndpoint(forward.target_host, forward.target_port),
  };
}

// The probe measures ingress-to-target reachability only; a route whose
// forwarding process is not running is down whatever the probe reports.
export function routeState(forward: ApiForward, index: FleetIndex, unavailable: boolean, now: number) {
  const probe = probeState(forward, index.probes.get(forward.id), unavailable, now);
  const engine = forward.enabled ? unitState(index.servers.get(forward.ingress_server_id), forwardUnit(forward), now) : null;
  const stopped = !!engine && !engine.running;
  return { probe, stopped, engineDetail: engine?.detail ?? "", tone: stopped ? ("bad" as StatusTone) : probe.tone };
}

export function targetsServer(forward: ApiForward, serverId: string, index: FleetIndex) {
  const node = forward.target_node_id ? index.nodes.get(forward.target_node_id) : undefined;
  return (node?.server_id || forward.target_server_id) === serverId;
}

export type Attention = { key: string; tone: StatusTone; title: string; detail: string; route: Route };

const sentence = (text: string) => text.replace(/。$/, "");

// agentVersion is the Agent release the panel serves.
export function attentionItems(fleet: Fleet, index: FleetIndex, unavailable: Partial<Record<keyof Fleet, unknown>>, now: number, agentVersion = "") {
  const items: Attention[] = [];
  if (!unavailable.cores) {
    const missing = missingCores(fleet.cores);
    if (missing.length) {
      items.push({
        key: "cores:missing",
        tone: "neutral",
        title: "核心版本",
        detail: `尚未选择 ${missing.map((core) => coreLabels[core]).join(" 和 ")} 目标版本`,
        route: { page: "servers" },
      });
    }
  }
  if (!unavailable.servers) {
    for (const server of fleet.servers) {
      const state = serverState(server, now);
      const route: Route = { page: "server", id: server.id };
      if (state.label === "离线") items.push({ key: `agent:${server.id}`, tone: "bad", title: server.name, detail: `Agent 离线 · 最近心跳 ${relativeTime(server.last_seen_at, now)}`, route });
      if (state.label === "待安装") items.push({ key: `agent:${server.id}`, tone: "neutral", title: server.name, detail: "尚未安装 Agent", route });
      for (const unit of stoppedUnits(server, now)) {
        const forwardId = realmForwardId(unit.name);
        const name = forwardId ? `转发「${index.forwards.get(forwardId)?.name ?? forwardId}」` : "sing-box ";
        items.push({ key: `unit:${server.id}:${unit.name}`, tone: "bad", title: server.name, detail: `${name}未运行 · ${unitDetail(unit)}`, route });
      }
      if (!unavailable.cores) {
        for (const core of coreNames) {
          const state = serverCoreState(server, core, fleet.cores);
          if (state.kind !== "failed") continue;
          // A failed rollback may leave the core stopped; otherwise the previous version still runs.
          const tone = state.detail.includes("换回原版本时也出错") ? "bad" : "warn";
          items.push({ key: `core:${server.id}:${core}`, tone, title: server.name, detail: `${coreLabels[core]} 更新到 ${state.target} 失败 · ${sentence(state.detail)}`, route });
        }
        const agent = agentUpdateState(server, agentVersion, fleet.cores.jobs);
        if (agent.kind === "failed") items.push({ key: `agent-update:${server.id}`, tone: "warn", title: server.name, detail: `Agent 更新到 ${agent.target} 失败 · ${sentence(agent.detail)}`, route });
      }
      if (unavailable.config) continue;
      const config = configurationState(index.config.get(server.id), false, now);
      if (config.tone === "bad" || config.label === "结果未确认") items.push({ key: `config:${server.id}`, tone: config.tone, title: server.name, detail: `配置${config.label}`, route });
    }
  }
  if (!unavailable.forwards && !unavailable.probes) {
    for (const forward of fleet.forwards) {
      const state = probeState(forward, index.probes.get(forward.id), false, now);
      if (state.tone === "bad") items.push({ key: `probe:${forward.id}`, tone: "bad", title: forward.name, detail: ["目标不可达", state.detail].filter(Boolean).join(" · "), route: { page: "forward", id: forward.id } });
    }
  }
  return items;
}

export function overviewHeroState(fleet: Fleet, attention: Attention[], errors: Partial<Record<keyof Fleet, unknown>>) {
  const unavailable = Object.keys(errors).length > 0;
  if (unavailable) return { tone: "neutral" as StatusTone, label: "数据未更新", unavailable: true, setupNeeded: false };
  const problems = attention.filter((item) => item.tone !== "neutral").length;
  if (problems > 0) {
    const tone: StatusTone = attention.some((item) => item.tone === "bad") ? "bad" : "warn";
    return { tone, label: `${problems} 项需要处理`, unavailable: false, setupNeeded: false };
  }
  const setupNeeded = !coresReady(fleet.cores) || fleet.servers.length === 0;
  if (setupNeeded) return { tone: "neutral" as StatusTone, label: "待完成设置", unavailable: false, setupNeeded: true };
  return { tone: "good" as StatusTone, label: "运行正常", unavailable: false, setupNeeded: false };
}

export type SetupStepId = "cores" | "server" | "node" | "forward";

export type SetupStep = {
  id: SetupStepId;
  title: string;
  detail: string;
  done: boolean;
  actionLabel: string;
  disabled: boolean;
  optional?: boolean;
  pendingServerId?: string;
};

export function onboardingChecklist(fleet: Fleet, index: FleetIndex, now: number) {
  const summary = fleetSummary(fleet, index, now);
  const ready = coresReady(fleet.cores);
  const missing = missingCores(fleet.cores);
  const singBox = coreTarget(fleet.cores, "sing-box");
  const realm = coreTarget(fleet.cores, "realm");
  const pendingServer = fleet.servers.find((server) => serverState(server, now).label === "待安装");
  const hasServers = fleet.servers.length > 0;

  const steps: SetupStep[] = [
    {
      id: "cores",
      title: "选择核心版本",
      detail: ready
        ? `sing-box ${singBox!.version} · Realm ${realm!.version}`
        : `需先选择并校验 ${missing.map((core) => coreLabels[core]).join(" 和 ")} 官方版本，安装命令才能生效。`,
      done: ready,
      actionLabel: ready ? "查看版本" : "选择核心版本",
      disabled: false,
    },
    {
      id: "server",
      title: "添加并接入服务器",
      detail: summary.online > 0
        ? `已有 ${summary.online} 台服务器在线`
        : pendingServer
          ? `已添加「${pendingServer.name}」，请在其主机上运行安装命令接入 Agent。`
          : hasServers
            ? `已添加 ${fleet.servers.length} 台服务器，等待 Agent 上线。`
            : "创建服务器记录并在主机上运行一次性安装命令。",
      done: summary.online > 0,
      actionLabel: "添加服务器",
      disabled: false,
      pendingServerId: summary.online === 0 ? pendingServer?.id : undefined,
    },
    {
      id: "node",
      title: "创建首个节点",
      detail: fleet.nodes.length > 0
        ? `已有 ${fleet.nodes.length} 个节点`
        : hasServers
          ? "在服务器上创建 VLESS Reality、Shadowsocks 或 Snell 节点。"
          : "请先添加至少一台服务器，再创建代理节点。",
      done: fleet.nodes.length > 0,
      actionLabel: "添加节点",
      disabled: !hasServers,
    },
    {
      id: "forward",
      title: "配置转发线路",
      detail: fleet.forwards.length > 0
        ? `已有 ${fleet.forwards.length} 条转发线路`
        : hasServers
          ? "可选。将入口服务器的端口转发到目标节点或自定义地址，并监控延迟。"
          : "可选。添加服务器后，可将入口端口转发到目标节点或地址。",
      done: fleet.forwards.length > 0,
      actionLabel: "添加转发",
      disabled: !hasServers,
      optional: true,
    },
  ];

  const incomplete = !ready || summary.online === 0 || fleet.nodes.length === 0;
  const completed = steps.filter((step) => step.done).length;
  const nextStepId = steps.find((step) => !step.done)?.id ?? null;

  return { incomplete, completed, total: steps.length, nextStepId, steps };
}

// GeoIP stores regions as "JP · 东京"; operators may also type "JP Tokyo".
export function regionParts(region: string | undefined) {
  const [first = "", ...rest] = (region || "").trim().split(/[\s·]+/).filter(Boolean);
  if (/^[A-Za-z]{2,3}$/.test(first)) return { code: first.toUpperCase(), place: rest.join(" ") };
  return { code: "", place: [first, ...rest].join(" ") };
}

export function fleetSummary(fleet: Fleet, index: FleetIndex, now: number) {
  const states = fleet.servers.map((server) => serverState(server, now).label);
  const routes = fleet.forwards.map((forward) => routeState(forward, index, false, now));
  return {
    servers: fleet.servers.length,
    online: states.filter((state) => state === "在线").length,
    measured: routes.filter((route) => route.tone !== "neutral").length,
    healthy: routes.filter((route) => route.tone === "good").length,
  };
}
