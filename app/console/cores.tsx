"use client";

import { useEffect, useState } from "react";
import { ArrowUpCircle, Check, RefreshCw } from "lucide-react";
import type { ApiCoreRelease, ApiServer, CoreName } from "../lib/api";
import { coreLabels, coreNames, coresReady, coreSummary, coreTarget, serverCoreState } from "../lib/cores";
import { routeHref } from "../lib/routing";
import { api, errorText, useFleet } from "./data";
import { Dialog, ErrorText, Spinner, Status, toast, type Tone } from "./ui";

export function CoreDialog({ onClose }: { onClose: () => void }) {
  const { data, errors, refresh } = useFleet();
  const [releases, setReleases] = useState<Partial<Record<CoreName, ApiCoreRelease[]>>>({});
  const [releaseErrors, setReleaseErrors] = useState<Partial<Record<CoreName, string>>>({});
  const [bulkBusy, setBulkBusy] = useState(false);
  const [bulkStep, setBulkStep] = useState("");
  const [bulkError, setBulkError] = useState("");

  useEffect(() => {
    let cancelled = false;
    for (const core of coreNames) {
      api.coreReleases(core).then(
        (list) => { if (!cancelled) setReleases((prev) => ({ ...prev, [core]: list })); },
        (failure) => {
          if (!cancelled) {
            setReleases((prev) => ({ ...prev, [core]: [] }));
            setReleaseErrors((prev) => ({ ...prev, [core]: errorText(failure) }));
          }
        },
      );
    }
    return () => { cancelled = true; };
  }, []);

  const latestSingBox = releases["sing-box"]?.[0]?.version ?? "";
  const latestRealm = releases.realm?.[0]?.version ?? "";
  const loadingReleases = coreNames.some((core) => releases[core] === undefined);
  const bothAvailable = !!(latestSingBox && latestRealm);
  const pendingCores = coreNames.filter((core) => {
    const latest = releases[core]?.[0]?.version;
    return !!latest && coreTarget(data.cores, core)?.version !== latest;
  });
  const ready = coresReady(data.cores);
  const allLatest = bothAvailable && pendingCores.length === 0;

  async function applyLatestAll() {
    if (!bothAvailable || !pendingCores.length) return;
    setBulkBusy(true);
    setBulkError("");
    try {
      for (const core of pendingCores) {
        const version = releases[core]![0].version;
        setBulkStep(`正在下载并校验 ${coreLabels[core]} ${version}…`);
        await api.setCoreTarget(core, version);
      }
      toast(`已选用并校验 sing-box ${latestSingBox} 与 Realm ${latestRealm}`);
    } catch (failure) {
      setBulkError(errorText(failure));
    } finally {
      await refresh();
      setBulkStep("");
      setBulkBusy(false);
    }
  }

  return (
    <Dialog title="核心版本" onClose={onClose} busy={bulkBusy}>
      <div className="dialog-body">
        <section className="core-bulk">
          <div className="core-bulk-copy">
            <b>{ready ? "一键同步最新官方版本" : "快速选用最新官方版本"}</b>
            <p className="sub">
              {loadingReleases
                ? "正在从 GitHub 读取 sing-box 与 Realm 最新官方正式版…"
                : bothAvailable
                  ? `sing-box ${latestSingBox} + Realm ${latestRealm}，由面板从 GitHub 官方发布下载并校验 SHA-256。`
                  : "未能读取全部官方版本列表，请检查下方单独设置。"}
            </p>
          </div>
          {allLatest ? (
            <span className="status tone-good"><Check size={14} aria-hidden="true" />已是最新官方版本</span>
          ) : (
            <button
              type="button"
              className="btn btn-sm btn-primary"
              disabled={loadingReleases || !bothAvailable || !pendingCores.length || bulkBusy || !!errors.cores}
              onClick={applyLatestAll}
            >
              {bulkBusy && <Spinner size={14} />}
              {bulkBusy ? (bulkStep || "下载并校验中…") : "选用并校验最新官方版本"}
            </button>
          )}
          <ErrorText>{bulkError}</ErrorText>
        </section>
        {coreNames.map((core) => (
          <CoreTargetRow
            key={core}
            core={core}
            releases={releases[core] ?? null}
            releaseError={releaseErrors[core] ?? ""}
            disabled={bulkBusy}
          />
        ))}
        <p className="hint">
          新装和重装的服务器使用目标版本。更新时 Agent 先用新的 sing-box 校验当前配置（Realm 没有校验命令），重启后服务没有正常运行就自动换回原版本。
          更新 sing-box 会短暂中断该服务器所有节点的连接，更新 Realm 会重启它的所有 Realm 转发。建议先更新一台试用。
        </p>
      </div>
      <div className="dialog-footer">
        <button className="btn btn-primary" disabled={bulkBusy} onClick={onClose}>完成</button>
      </div>
    </Dialog>
  );
}

function CoreTargetRow({ core, releases, releaseError, disabled }: {
  core: CoreName;
  releases: ApiCoreRelease[] | null;
  releaseError: string;
  disabled: boolean;
}) {
  const { data, errors, refresh } = useFleet();
  const target = coreTarget(data.cores, core)?.version;
  const [selected, setSelected] = useState("");
  const [busy, setBusy] = useState<"" | "target" | "rollout">("");
  const [confirming, setConfirming] = useState(false);
  const [error, setError] = useState("");
  const summary = coreSummary(data.servers, core, data.cores);
  const label = coreLabels[core];
  const versions = [...new Set([...(releases ?? []).map((release) => release.version), ...(target ? [target] : [])])];
  const choice = selected || target || versions[0] || "";
  const locked = disabled || !!busy;

  async function saveTarget() {
    setBusy("target");
    setError("");
    try {
      await api.setCoreTarget(core, choice);
      toast(`${label} 目标版本已设为 ${choice}`);
      await refresh();
    } catch (failure) {
      setError(errorText(failure));
    } finally {
      setBusy("");
    }
  }

  async function rollout() {
    setBusy("rollout");
    setError("");
    try {
      const { queued } = await api.rolloutCore(core);
      toast(`已向 ${queued} 台服务器下发 ${label} 更新`);
      setConfirming(false);
      await refresh();
    } catch (failure) {
      setError(errorText(failure));
    } finally {
      setBusy("");
    }
  }

  return (
    <section className="core-row">
      <div className="core-row-head">
        <b>{label}</b>
        <span className="sub">{target ? `目标 ${target}` : "尚未选择目标版本"}</span>
      </div>
      <div className="core-row-controls">
        <select aria-label={`${label} 版本`} value={choice} disabled={!versions.length || locked} onChange={(event) => setSelected(event.target.value)}>
          {!versions.length && <option value="">{releases ? "没有可用版本" : "正在读取 GitHub 版本…"}</option>}
          {versions.map((version) => <option key={version} value={version}>{version}{version === releases?.[0]?.version ? " · 最新" : ""}</option>)}
        </select>
        <button className="btn btn-sm" disabled={!choice || choice === target || locked || !!errors.cores} onClick={saveTarget}>
          {busy === "target" && <Spinner size={14} />}{busy === "target" ? "下载并校验中" : "设为目标"}
        </button>
      </div>
      {target && (
        <div className="core-row-foot">
          <span className="sub">
            {summary.current}/{summary.total} 台已是 {target}
            {summary.updating > 0 && ` · ${summary.updating} 台更新中`}
            {summary.failed.length > 0 && ` · ${summary.failed.length} 台失败`}
            {summary.unreported > 0 && ` · ${summary.unreported} 台尚未上报`}
          </span>
          {confirming ? (
            <span className="core-line">
              <button className="btn btn-sm" disabled={locked} onClick={() => setConfirming(false)}>取消</button>
              <button className="btn btn-sm btn-primary" disabled={locked} onClick={rollout}>
                {busy === "rollout" && <Spinner size={14} />}确认更新 {summary.outdated} 台
              </button>
            </span>
          ) : (
            <button className="btn btn-sm" disabled={!summary.outdated || locked} onClick={() => setConfirming(true)}>
              <ArrowUpCircle size={14} />全部更新
            </button>
          )}
        </div>
      )}
      {target && summary.failed.length > 0 && (
        <ul className="core-failures">
          {summary.failed.map((item) => (
            <li key={item.id}>
              <a className="text-link" href={routeHref({ page: "server", id: item.id })}>{item.name}</a>
              <span className="core-error">{item.detail}</span>
            </li>
          ))}
        </ul>
      )}
      <ErrorText>{error || releaseError}</ErrorText>
    </section>
  );
}

// One core of a server: installed version, service state and update action.
export function CoreLine({ server, core, tone, detail }: { server: ApiServer; core: CoreName; tone: Tone; detail?: string }) {
  const { data, errors, refresh } = useFleet();
  const [busy, setBusy] = useState(false);
  const state = serverCoreState(server, core, data.cores);
  const installed = state.kind === "unreported" ? "" : state.installed;
  async function update() {
    setBusy(true);
    try {
      await api.updateServerCore(server.id, core);
      toast(`已向 ${server.name} 下发 ${coreLabels[core]} 更新`);
      await refresh();
    } catch (failure) {
      toast(errorText(failure), "bad");
    } finally {
      setBusy(false);
    }
  }
  const action = state.kind === "outdated" || state.kind === "failed";
  return (
    <>
      <div className="core-line">
        <Status tone={state.kind === "updating" ? "warn" : tone}>
          {coreLabels[core]} {installed || "版本未知"}
          {detail && ` · ${detail}`}
          {state.kind === "updating" && (state.pending ? " · 等待更新" : " · 更新中")}
        </Status>
        {action && (
          <button className="btn btn-sm" disabled={busy || !!errors.cores} onClick={update}>
            {busy ? <Spinner size={14} /> : state.kind === "failed" ? <RefreshCw size={14} /> : <ArrowUpCircle size={14} />}
            {state.kind === "failed" ? "重试" : `更新到 ${state.target}`}
          </button>
        )}
      </div>
      {state.kind === "failed" && <span className="core-error">{state.detail}</span>}
    </>
  );
}
