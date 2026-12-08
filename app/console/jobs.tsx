"use client";

import { useState } from "react";
import { relativeTime, timeLabel } from "../lib/format";
import {
  filterJobs,
  jobDuration,
  jobResultMessage,
  jobServerLabel,
  jobStateLabel,
  jobStateOptions,
  jobStateTone,
  jobTypeLabel,
  jobTypeOptions,
  type JobStateFilter,
  type JobTypeFilter,
} from "../lib/jobs";
import { routeHref } from "../lib/routing";
import { useFleet } from "./data";
import { navigate } from "./hooks";
import { Empty, PageHeader, SearchInput, Segmented, Status } from "./ui";

export function JobsPage({ server }: { server?: string }) {
  const { data, errors, index, now } = useFleet();
  const [query, setQuery] = useState("");
  const [type, setType] = useState<JobTypeFilter>("all");
  const [state, setState] = useState<JobStateFilter>("all");

  const rows = filterJobs(data.jobs, { server, type, state, query }, index.servers);
  const filtered = !!(query.trim() || server || type !== "all" || state !== "all");
  const failed = data.jobs.filter((job) => job.state === "failed").length;
  const active = data.jobs.filter((job) => job.state === "running" || job.state === "pending").length;
  const metaParts = [
    `最近 ${data.jobs.length} 条`,
    active ? `${active} 条进行中` : "",
    failed ? `${failed} 条失败` : "",
  ].filter(Boolean);
  const missingSelectedServer = !!(server && !index.servers.has(server));

  return (
    <>
      <PageHeader
        title="任务"
        meta={errors.jobs ? "任务记录未更新" : metaParts.join(" · ")}
      />
      <div className="toolbar">
        <SearchInput value={query} onChange={setQuery} placeholder="搜索服务器、任务 ID、类型或结果" />
        <select
          className="select-compact"
          aria-label="按服务器筛选"
          value={server ?? ""}
          onChange={(event) => navigate({ page: "jobs", server: event.target.value || undefined })}
        >
          <option value="">全部服务器</option>
          {missingSelectedServer && <option value={server}>已删除服务器 ({server})</option>}
          {data.servers.map((item) => (
            <option key={item.id} value={item.id}>{item.name}</option>
          ))}
        </select>
        <Segmented
          label="按类型筛选"
          value={type}
          onChange={setType}
          options={jobTypeOptions}
        />
        <Segmented
          label="按状态筛选"
          value={state}
          onChange={setState}
          options={jobStateOptions}
        />
      </div>
      {errors.jobs ? (
        <Empty>暂时无法读取任务记录。</Empty>
      ) : rows.length ? (
        <div className="list job-list">
          {rows.map((job) => {
            const serverInfo = jobServerLabel(job.server_id, index.servers);
            const message = jobResultMessage(job);
            const duration = jobDuration(job, now);
            return (
              <div className="job-row" key={job.id}>
                <Status tone={jobStateTone(job.state)}>{jobStateLabel(job.state)}</Status>
                <div className="job-main">
                  <div className="job-head">
                    <span className="job-type">{jobTypeLabel(job.type)}</span>
                    {serverInfo.deleted ? (
                      <span className="job-server muted">{serverInfo.name}</span>
                    ) : (
                      <a className="job-server" href={routeHref({ page: "server", id: job.server_id })}>
                        {serverInfo.name}
                      </a>
                    )}
                  </div>
                  {message && (
                    <p className={`job-message${job.state === "failed" ? " tone-bad" : ""}`}>{message}</p>
                  )}
                  <span className="job-id mono sub">{job.id}</span>
                </div>
                <div className="job-time">
                  <span className="mono">{timeLabel(job.created_at)}</span>
                  <span className="sub">
                    {relativeTime(job.created_at, now)}
                    {duration !== "—" ? ` · 耗时 ${duration}` : ""}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      ) : (
        <Empty>
          {filtered
            ? "没有匹配的任务记录"
            : "还没有任务记录。配置同步、核心更新、Agent 更新和即时探测会显示在这里。"}
        </Empty>
      )}
    </>
  );
}
