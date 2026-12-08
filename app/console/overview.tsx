"use client";

import { useState } from "react";
import { ArrowRight, Check, ChevronRight } from "lucide-react";
import { coresReady, coreTarget } from "../lib/cores";
import { attentionItems, fleetSummary } from "../lib/fleet";
import { routeHref } from "../lib/routing";
import { byteParts, fleetTraffic, formatBytes } from "../lib/traffic";
import { CoreDialog } from "./cores";
import { useFleet } from "./data";
import { RouteGrid } from "./forwards";
import { ServerGrid } from "./servers";
import { Badge, Empty, Status } from "./ui";

export function OverviewPage({ onAddServer }: { onAddServer: () => void }) {
  const { agentVersion, data, errors, index, now } = useFleet();
  const [coresOpen, setCoresOpen] = useState(false);

  if (data.servers.length === 0 && Object.keys(errors).length === 0) {
    const ready = coresReady(data.cores);
    const singBox = coreTarget(data.cores, "sing-box")?.version;
    const realm = coreTarget(data.cores, "realm")?.version;
    const completed = ready ? 1 : 0;
    return (
      <>
        <section className="setup-banner tone-neutral" aria-labelledby="setup-banner-title">
          <div className="setup-banner-copy">
            <span className="hero-state">
              <i aria-hidden="true" />
              待完成初始配置
            </span>
            <h1 id="setup-banner-title">按顺序完成 3 步初始化，接入第一台服务器</h1>
            <p className="muted">先设置核心版本，再生成一次性 Agent 安装命令，避免安装失败。</p>
          </div>
          <div className="setup-banner-action">
            {ready ? (
              <button type="button" className="btn btn-primary" onClick={onAddServer}>添加服务器</button>
            ) : (
              <button type="button" className="btn btn-primary" onClick={() => setCoresOpen(true)}>设置核心版本</button>
            )}
            <span className="sub setup-progress">已完成 {completed} / 3</span>
          </div>
        </section>

        <section className="setup-checklist" aria-label="初始化步骤清单">
          <ol className="setup-steps">
            <li className={`setup-step ${ready ? "is-done" : "is-active"}`}>
              <div className="setup-step-main">
                <span className="setup-step-num" aria-hidden="true">
                  {ready ? <Check size={14} /> : "1"}
                </span>
                <div className="setup-step-copy">
                  <div className="setup-step-title">
                    <h2>选择 sing-box 与 Realm 核心版本</h2>
                    <Badge tone={ready ? "good" : "warn"}>{ready ? "已完成" : "待完成"}</Badge>
                  </div>
                  <p className="sub">
                    {ready
                      ? `已设为 sing-box ${singBox} 与 Realm ${realm}，新装和重装服务器将使用这两个版本。`
                      : "新装与重装服务器时将自动下载此处设定的目标版本。"}
                  </p>
                </div>
              </div>
              <div className="setup-step-action">
                <button type="button" className={ready ? "btn" : "btn btn-primary"} onClick={() => setCoresOpen(true)}>
                  {ready ? "调整版本" : "选择版本"}
                </button>
              </div>
            </li>

            <li className={`setup-step ${ready ? "is-active" : "is-pending"}`}>
              <div className="setup-step-main">
                <span className="setup-step-num" aria-hidden="true">2</span>
                <div className="setup-step-copy">
                  <div className="setup-step-title">
                    <h2>添加第一台服务器并安装 Agent</h2>
                    {ready && <Badge tone="warn">待完成</Badge>}
                  </div>
                  <p className="sub">
                    {ready
                      ? "创建服务器后会生成 20 分钟有效的一键安装命令，以 root 运行即可接入。"
                      : "创建服务器后会生成 20 分钟有效的一键安装命令。需先完成第 1 步。"}
                  </p>
                </div>
              </div>
              <div className="setup-step-action">
                <button
                  type="button"
                  className={ready ? "btn btn-primary" : "btn"}
                  disabled={!ready}
                  title={!ready ? "需先完成第 1 步：设置核心版本" : undefined}
                  onClick={onAddServer}
                >
                  添加服务器
                </button>
              </div>
            </li>

            <li className="setup-step is-pending">
              <div className="setup-step-main">
                <span className="setup-step-num" aria-hidden="true">3</span>
                <div className="setup-step-copy">
                  <div className="setup-step-title">
                    <h2>创建协议节点或入口转发</h2>
                  </div>
                  <p className="sub">服务器在线后即可创建节点，或由 Agent 自动发现已有服务。</p>
                </div>
              </div>
              <div className="setup-step-action">
                <span className="setup-step-meta">待接入服务器</span>
              </div>
            </li>
          </ol>
        </section>

        {coresOpen && <CoreDialog onClose={() => setCoresOpen(false)} />}
      </>
    );
  }

  const summary = fleetSummary(data, index, now);
  const attention = attentionItems(data, index, errors, now, agentVersion);
  const problems = attention.filter((item) => item.tone !== "neutral").length;
  const unavailable = !!(errors.servers || errors.forwards || errors.probes);
  const tone = unavailable ? "neutral" : problems ? (attention.some((item) => item.tone === "bad") ? "bad" : "warn") : "good";
  const traffic = errors.traffic ? null : fleetTraffic(data.traffic);
  const trafficParts = traffic ? byteParts(traffic.rx + traffic.tx) : null;
  return (
    <>
      <div className="overview-top">
        <section className={`hero tone-${tone}`}>
          <span className="hero-state">
            <i aria-hidden="true" />
            {unavailable ? "数据未更新" : problems ? `${problems} 项需要处理` : "运行正常"}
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
    </>
  );
}
