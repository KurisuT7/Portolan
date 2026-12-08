"use client";

import { useEffect, useState } from "react";
import { ArrowUpCircle, RefreshCw } from "lucide-react";
import type { ApiCoreRelease, ApiServer, CoreName } from "../lib/api";
import { coreLabels, coreNames, coreSummary, coreTarget, serverCoreState } from "../lib/cores";
import { routeHref } from "../lib/routing";
import { api, errorText, useFleet } from "./data";
import { Dialog, ErrorText, Spinner, Status, toast, type Tone } from "./ui";

export function CoreDialog({ onClose }: { onClose: () => void }) {
  const { data, errors, refresh } = useFleet();
  const [releases, setReleases] = useState<Record<CoreName, ApiCoreRelease[] | null>>({ "sing-box": null, realm: null });
  const [selected, setSelected] = useState<Record<CoreName, string>>({ "sing-box": "", realm: "" });
  const [rowErrors, setRowErrors] = useState<Record<CoreName, string>>({ "sing-box": "", realm: "" });
  const [rowBusy, setRowBusy] = useState<Record<CoreName, "" | "target" | "rollout">>({ "sing-box": "", realm: "" });
  const [savingAll, setSavingAll] = useState(false);

  useEffect(() => {
    let cancelled = false;
    for (const core of coreNames) {
      api.coreReleases(core).then((items) => {
        if (!cancelled) setReleases((previous) => ({ ...previous, [core]: items }));
      }).catch((failure) => {
        if (cancelled) return;
        setReleases((previous) => ({ ...previous, [core]: [] }));
        setRowErrors((previous) => ({ ...previous, [core]: errorText(failure) }));
      });
    }
    return () => { cancelled = true; };
  }, []);

  const rows = coreNames.map((core) => {
    const target = coreTarget(data.cores, core)?.version ?? "";
    const list = releases[core];
    const versions = [...new Set([...(list ?? []).map((release) => release.version), ...(target ? [target] : [])])];
    const choice = selected[core] || target || versions[0] || "";
    const unsaved = !!choice && choice !== target;
    return { core, target, releases: list, versions, choice, unsaved };
  });

  const pending = rows.filter((row) => row.unsaved);
  const anyBusy = savingAll || coreNames.some((core) => !!rowBusy[core]);
  const activeCore = coreNames.find((core) => rowBusy[core] === "target");

  async function saveCore(core: CoreName, version: string) {
    setRowBusy((previous) => ({ ...previous, [core]: "target" }));
    setRowErrors((previous) => ({ ...previous, [core]: "" }));
    try {
      await api.setCoreTarget(core, version);
      toast(`${coreLabels[core]} 目标版本已设为 ${version}`);
      await refresh();
    } catch (failure) {
      setRowErrors((previous) => ({ ...previous, [core]: errorText(failure) }));
    } finally {
      setRowBusy((previous) => ({ ...previous, [core]: "" }));
    }
  }

  async function saveAllAndClose() {
    if (!pending.length) {
      onClose();
      return;
    }
    setSavingAll(true);
    let savedAny = false;
    let failed = false;
    for (const row of pending) {
      setRowBusy((previous) => ({ ...previous, [row.core]: "target" }));
      setRowErrors((previous) => ({ ...previous, [row.core]: "" }));
      try {
        await api.setCoreTarget(row.core, row.choice);
        savedAny = true;
        toast(`${coreLabels[row.core]} 目标版本已设为 ${row.choice}`);
      } catch (failure) {
        failed = true;
        setRowErrors((previous) => ({ ...previous, [row.core]: errorText(failure) }));
      } finally {
        setRowBusy((previous) => ({ ...previous, [row.core]: "" }));
      }
      if (failed) break;
    }
    if (savedAny) await refresh();
    setSavingAll(false);
    if (!failed) onClose();
  }

  return (
    <Dialog title="核心版本" onClose={onClose} busy={anyBusy}>
      <div className="dialog-body">
        {rows.map((row) => (
          <CoreTargetRow
            key={row.core}
            core={row.core}
            target={row.target}
            releases={row.releases}
            versions={row.versions}
            choice={row.choice}
            busy={rowBusy[row.core]}
            disabled={anyBusy}
            error={rowErrors[row.core]}
            onSelect={(value) => setSelected((previous) => ({ ...previous, [row.core]: value }))}
            onSave={() => void saveCore(row.core, row.choice)}
            onError={(message) => setRowErrors((previous) => ({ ...previous, [row.core]: message }))}
            onBusyChange={(next) => setRowBusy((previous) => ({ ...previous, [row.core]: next }))}
          />
        ))}
        <p className="hint">
          新装和重装的服务器使用目标版本。更新时 Agent 先用新的 sing-box 校验当前配置（Realm 没有校验命令），重启后服务没有正常运行就自动换回原版本。
          更新 sing-box 会短暂中断该服务器所有节点的连接，更新 Realm 会重启它的所有 Realm 转发。建议先更新一台试用。
        </p>
      </div>
      <div className="dialog-footer">
        {pending.length > 0 || savingAll ? (
          <>
            <button key="cancel" type="button" className="btn" disabled={anyBusy} onClick={onClose}>取消</button>
            <button key="save" type="button" className="btn btn-primary" disabled={anyBusy || !!errors.cores} onClick={() => void saveAllAndClose()}>
              {savingAll && <Spinner size={15} />}
              {savingAll ? `正在保存 ${activeCore ? coreLabels[activeCore] : ""}…` : "保存并完成"}
            </button>
          </>
        ) : (
          <button key="close" type="button" className="btn btn-primary" disabled={anyBusy} onClick={onClose}>关闭</button>
        )}
      </div>
    </Dialog>
  );
}

function CoreTargetRow({
  core,
  target,
  releases,
  versions,
  choice,
  busy,
  disabled,
  error,
  onSelect,
  onSave,
  onError,
  onBusyChange,
}: {
  core: CoreName;
  target: string;
  releases: ApiCoreRelease[] | null;
  versions: string[];
  choice: string;
  busy: "" | "target" | "rollout";
  disabled: boolean;
  error: string;
  onSelect: (value: string) => void;
  onSave: () => void;
  onError: (message: string) => void;
  onBusyChange: (busy: "" | "target" | "rollout") => void;
}) {
  const { data, errors, refresh } = useFleet();
  const [confirming, setConfirming] = useState(false);
  const summary = coreSummary(data.servers, core, data.cores);
  const label = coreLabels[core];

  async function rollout() {
    onBusyChange("rollout");
    onError("");
    try {
      const { queued } = await api.rolloutCore(core);
      toast(`已向 ${queued} 台服务器下发 ${label} 更新`);
      setConfirming(false);
      await refresh();
    } catch (failure) {
      onError(errorText(failure));
    } finally {
      onBusyChange("");
    }
  }

  return (
    <section className="core-row">
      <div className="core-row-head">
        <b>{label}</b>
        <span className="sub">{target ? `目标 ${target}` : "尚未选择目标版本"}</span>
      </div>
      <div className="core-row-controls">
        <select aria-label={`${label} 版本`} value={choice} disabled={!versions.length || disabled} onChange={(event) => onSelect(event.target.value)}>
          {!versions.length && <option value="">{releases ? "没有可用版本" : "正在读取 GitHub 版本…"}</option>}
          {versions.map((version) => <option key={version} value={version}>{version}{version === releases?.[0]?.version ? " · 最新" : ""}</option>)}
        </select>
        <button type="button" className="btn btn-sm" disabled={!choice || choice === target || disabled || !!errors.cores} onClick={onSave}>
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
              <button type="button" className="btn btn-sm" disabled={disabled} onClick={() => setConfirming(false)}>取消</button>
              <button type="button" className="btn btn-sm btn-primary" disabled={disabled} onClick={rollout}>
                {busy === "rollout" && <Spinner size={14} />}确认更新 {summary.outdated} 台
              </button>
            </span>
          ) : (
            <button type="button" className="btn btn-sm" disabled={!summary.outdated || disabled} onClick={() => setConfirming(true)}>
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
      <ErrorText>{error}</ErrorText>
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
