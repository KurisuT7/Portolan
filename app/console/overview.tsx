"use client";

import { useState } from "react";
import { ArrowRight, Check, ChevronRight } from "lucide-react";
import { attentionItems, fleetSummary, onboardingChecklist, overviewHeroState, type SetupStepId } from "../lib/fleet";
import { routeHref } from "../lib/routing";
import { byteParts, fleetTraffic, formatBytes } from "../lib/traffic";
import { CoreDialog } from "./cores";
import { useFleet } from "./data";
import { ForwardForm, RouteGrid } from "./forwards";
import { NodeForm } from "./nodes";
import { ServerForm, ServerGrid } from "./servers";
import { Empty, Status } from "./ui";

export function OverviewPage() {
  const { agentVersion, data, errors, index, now } = useFleet();
  const [dialog, setDialog] = useState<SetupStepId | null>(null);
  const summary = fleetSummary(data, index, now);
  const attention = attentionItems(data, index, errors, now, agentVersion);
  const hero = overviewHeroState(data, attention, errors);
  const checklist = onboardingChecklist(data, index, now);
  const traffic = errors.traffic ? null : fleetTraffic(data.traffic);
  const trafficParts = traffic ? byteParts(traffic.rx + traffic.tx) : null;
  return (
    <>
      <div className="overview-top">
        <section className={`hero tone-${hero.tone}`}>
          <span className="hero-state">
            <i aria-hidden="true" />
            {hero.label}
          </span>
          <div className="hero-figures">
            <div>
              <strong>{summary.online}<small>/{summary.servers}</small></strong>
              <span>服务器在线</span>
            </div>
            <div>
              <strong>{summary.healthy}<small>/{summary.measured}</small></strong>
              <span>线路正常</span>
            </div>
            <div title={traffic ? `接收 ${formatBytes(traffic.rx)} · 发送 ${formatBytes(traffic.tx)}` : undefined}>
              <strong>{trafficParts ? <>{trafficParts.value}<small>{trafficParts.unit}</small></> : "—"}</strong>
              <span>{!traffic || traffic.calendar ? "本月流量" : "本期流量"}</span>
            </div>
          </div>
        </section>
        <section className="attention">
          <h2>需要处理</h2>
          {attention.length ? (
            <ul>
              {attention.map((item) => (
                <li key={item.key}>
                  <a href={routeHref(item.route)}>
                    <Status tone={item.tone}>{item.title}</Status>
                    <span>{item.detail}</span>
                    <ChevronRight size={15} aria-hidden="true" />
                  </a>
                </li>
              ))}
            </ul>
          ) : Object.keys(errors).length ? (
            <p className="attention-clear muted">数据未更新，暂时无法判断。</p>
          ) : (
            <p className="attention-clear"><Check size={16} aria-hidden="true" />没有需要处理的事项</p>
          )}
        </section>
      </div>
      {!hero.unavailable && checklist.incomplete && (
        <section className="checklist" aria-label="初始设置清单">
          <div className="checklist-head">
            <div>
              <h2>开始使用</h2>
              <p className="sub">按步骤完成核心配置、服务器接入与首个节点部署，状态会随实时数据自动更新。</p>
            </div>
            <span className="count">已完成 {checklist.completed}/{checklist.total}</span>
          </div>
          <ol className="checklist-list">
            {checklist.steps.map((step, position) => {
              const isNext = step.id === checklist.nextStepId;
              return (
                <li key={step.id} className={`checklist-item${step.done ? " is-done" : isNext ? " is-next" : ""}`}>
                  <span className="checklist-step" aria-hidden="true">
                    {step.done ? <Check size={14} /> : position + 1}
                  </span>
                  <div className="checklist-body">
                    <div className="checklist-title">
                      <strong>{step.title}</strong>
                      {step.optional && <span className="sub">可选</span>}
                    </div>
                    <p className="sub">{step.detail}</p>
                  </div>
                  <div className="checklist-actions">
                    {step.pendingServerId && (
                      <a className="btn btn-sm" href={routeHref({ page: "server", id: step.pendingServerId })}>
                        查看安装命令
                      </a>
                    )}
                    <button
                      type="button"
                      className={`btn btn-sm${isNext && !step.disabled ? " btn-primary" : ""}`}
                      disabled={step.disabled}
                      onClick={() => setDialog(step.id)}
                    >
                      {step.actionLabel}
                    </button>
                  </div>
                </li>
              );
            })}
          </ol>
        </section>
      )}
      <section className="section">
        <div className="section-header">
          <h2>线路<span className="count">{data.forwards.length}</span></h2>
          <a className="text-link" href="#/forwards">全部<ArrowRight size={14} /></a>
        </div>
        {data.forwards.length ? <RouteGrid forwards={data.forwards} /> : <Empty>{errors.forwards ? "转发数据未更新。" : "还没有转发。转发把入口服务器的端口连到目标节点。"}</Empty>}
      </section>
      <section className="section">
        <div className="section-header">
          <h2>服务器<span className="count">{data.servers.length}</span></h2>
          <a className="text-link" href="#/servers">全部<ArrowRight size={14} /></a>
        </div>
        {data.servers.length ? <ServerGrid servers={data.servers} /> : <Empty>{errors.servers ? "服务器数据未更新。" : "还没有服务器。"}</Empty>}
      </section>
      {dialog === "cores" && <CoreDialog onClose={() => setDialog(null)} />}
      {dialog === "server" && <ServerForm onClose={() => setDialog(null)} />}
      {dialog === "node" && data.servers.length > 0 && <NodeForm onClose={() => setDialog(null)} />}
      {dialog === "forward" && data.servers.length > 0 && <ForwardForm onClose={() => setDialog(null)} />}
    </>
  );
}
