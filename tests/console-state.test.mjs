import assert from "node:assert/strict";
import { performance } from "node:perf_hooks";
import test from "node:test";
import { configurationState, serverState } from "../app/lib/status.ts";
import {
  buildQualityIncidents,
  formatProbeWindow,
  getProbePointWindow,
  latencyRuns,
  latencySegments,
  sampleIndexAt,
} from "../app/lib/quality.ts";

const now = Date.parse("2026-09-12T00:00:00Z");
const job = { id: "sync-1", server_id: "server-1", type: "sync", state: "succeeded", created_at: "2026-09-11T23:58:00Z" };

test("server status distinguishes enrollment, fresh, stale and future heartbeats", () => {
  assert.equal(serverState({ agent_status: "pending" }, now).label, "待安装");
  assert.equal(serverState({ agent_status: "online", last_seen_at: "2026-09-11T23:59:00Z" }, now).label, "在线");
  for (const at of ["2026-09-11T23:58:00Z", "2026-09-12T00:01:00Z", "invalid", ""]) {
    assert.equal(serverState({ agent_status: "online", last_seen_at: at }, now).label, "离线");
  }
});

test("configuration state never presents old or unavailable receipts as current success", () => {
  assert.equal(configurationState(job, false, now).label, "已同步");
  assert.equal(configurationState(job, true, now).label, "状态未更新");
  assert.equal(configurationState(job, false, now, "2026-09-11T23:59:00Z").label, "等待状态确认");
  assert.equal(configurationState(undefined, false, now).label, "尚无回执");
  assert.equal(configurationState({ ...job, state: "pending" }, false, now).label, "待应用");
  const running = configurationState({ ...job, state: "running", started_at: job.created_at }, false, now);
  assert.equal(running.label, "结果未确认");
  assert.equal(running.retry, true);
  assert.equal(configurationState({ ...job, state: "running", started_at: "2026-09-11T23:59:30Z" }, false, now).label, "应用中");
});

test("configuration errors show safe summaries rather than raw legacy process output", () => {
  const legacy = configurationState({ ...job, state: "failed", result: "private-key=do-not-display" }, false, now);
  assert.equal(legacy.label, "应用失败");
  assert.doesNotMatch(legacy.detail, /private-key/);
  const structured = configurationState({ ...job, state: "failed", result: JSON.stringify({ message: "核心配置校验失败，未切换到新配置。" }) }, false, now);
  assert.equal(structured.detail, "核心配置校验失败，未切换到新配置。");
});

test("latency paths break at missing, failed and UDP buckets", () => {
  const success = { checked_at: "2026-09-11T23:00:00Z", status: "stable", attempts: 3, successes: 3, latency: 20, jitter: 0, loss: 0, availability: 100 };
  const points = [success, { ...success, status: "unknown", successes: 0, attempts: 0 }, success, { ...success, status: "down", successes: 0 }, success, { ...success, status: "unsupported", successes: 0 }];
  const paths = latencySegments(points, 600, 100, 40);
  assert.equal(paths.length, 3);
  assert.ok(paths.every((path) => path.startsWith("M") && !path.includes("L")));
  assert.equal(latencySegments([success, success], 200, 100, 40)[0], "M50.00,50.00 L150.00,50.00");
  assert.deepEqual(latencySegments([], 200, 100, 40), []);
  assert.deepEqual(latencySegments([{ ...success, latency: NaN }], 200, 100, 40), []);
});

test("chart pointer selection is bounded and missing buckets split incidents", () => {
  assert.equal(sampleIndexAt(-1, 60), 0);
  assert.equal(sampleIndexAt(1, 60), 59);
  assert.equal(sampleIndexAt(0.5, 60), 30);
  assert.equal(sampleIndexAt(0.5, 0), -1);
  const down = { attempts: 3, successes: 0, latency: 0, jitter: 0, loss: 100, availability: 0, status: "down" };
  const incidents = buildQualityIncidents([
    { ...down, checked_at: "2026-09-11T23:00:00Z" },
    { ...down, checked_at: "2026-09-11T23:15:00Z", status: "unknown", attempts: 0, availability: null },
    { ...down, checked_at: "2026-09-11T23:30:00Z" },
  ], "2026-09-11T23:45:00Z");
  assert.equal(incidents.length, 2);
  assert.equal(incidents[0].end, "2026-09-11T23:15:00Z");
});

test("latencySegments matches with and without precomputed runs", () => {
  const base = { checked_at: "2026-09-11T23:00:00Z", status: "stable", attempts: 3, successes: 3, latency: 25, jitter: 1, loss: 0, availability: 100 };
  const points = [
    base,
    { ...base, checked_at: "2026-09-11T23:15:00Z", latency: 32 },
    { ...base, checked_at: "2026-09-11T23:30:00Z", status: "down", successes: 0, latency: 0 },
    { ...base, checked_at: "2026-09-11T23:45:00Z", latency: 18 },
    { ...base, checked_at: "2026-09-12T00:00:00Z", status: "unknown", attempts: 0, successes: 0, latency: 0 },
    { ...base, checked_at: "2026-09-12T00:15:00Z", latency: 41 },
    { ...base, checked_at: "2026-09-12T00:30:00Z", latency: 37 },
  ];

  const runs = latencyRuns(points);
  assert.deepEqual(
    latencySegments(points, 600, 100, 50, runs),
    latencySegments(points, 600, 100, 50),
  );
});

test("cached formatting and memoized path generation outperform uncached hover work across 200 updates", () => {
  const startMs = Date.parse("2026-09-11T00:00:00Z");
  const points = Array.from({ length: 96 }, (_, index) => {
    const down = index === 24 || index === 25;
    return {
      checked_at: new Date(startMs + index * 15 * 60_000).toISOString(),
      status: down ? "down" : "stable",
      attempts: 60,
      successes: down ? 0 : 60,
      latency: down ? 0 : 20 + (index % 17) * 3.5,
      jitter: down ? 0 : 1.2,
      loss: down ? 100 : 0,
      availability: down ? 0 : 100,
    };
  });
  const rangeEnd = new Date(startMs + points.length * 15 * 60_000).toISOString();

  const uncachedWindow = (startValue, endValue) => {
    const start = new Date(startValue);
    const end = new Date(endValue);
    const startText = start.toLocaleString("zh-CN", {
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    });
    const sameDay = start.getFullYear() === end.getFullYear()
      && start.getMonth() === end.getMonth()
      && start.getDate() === end.getDate();
    const endText = end.toLocaleString("zh-CN", sameDay ? {
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    } : {
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    });
    return `${startText} – ${endText}`;
  };

  let beforeLastWindow = "";
  let beforeSegments = [];
  const beforeStart = performance.now();
  for (let step = 0; step < 200; step += 1) {
    const index = step % points.length;
    latencyRuns(points);
    latencyRuns(points);
    beforeSegments = latencySegments(points, 720, 166, 100);
    buildQualityIncidents(points, rangeEnd);
    for (const point of points) {
      new Date(point.checked_at).toLocaleString("zh-CN", {
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        hour12: false,
      });
    }
    const win = getProbePointWindow(points, index, rangeEnd);
    beforeLastWindow = uncachedWindow(win.start, win.end);
  }
  const beforeMs = performance.now() - beforeStart;

  const afterStart = performance.now();
  const runs = latencyRuns(points);
  const afterSegments = latencySegments(points, 720, 166, 100, runs);
  buildQualityIncidents(points, rangeEnd);
  let afterLastWindow = "";
  for (let step = 0; step < 200; step += 1) {
    const index = step % points.length;
    const win = getProbePointWindow(points, index, rangeEnd);
    afterLastWindow = formatProbeWindow(win.start, win.end);
  }
  const afterMs = performance.now() - afterStart;

  assert.deepEqual(afterSegments, beforeSegments);
  assert.equal(afterLastWindow, beforeLastWindow);
  assert.ok(afterMs < beforeMs, `expected optimized hover work (${afterMs.toFixed(2)}ms) to be faster than uncached (${beforeMs.toFixed(2)}ms)`);
});
