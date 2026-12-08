import assert from "node:assert/strict";
import test from "node:test";

import {
  clockLabel,
  formatHourMinute,
  formatMonthDayTime,
  timeLabel,
} from "../app/lib/format.ts";
import {
  buildQualityIncidents,
  formatProbeWindow,
  getProbePointWindow,
  isProbeFresh,
  probePointIssue,
  probeStatusLabel,
} from "../app/lib/quality.ts";

const stable = {
  checked_at: "2026-07-26T00:00:00Z",
  attempts: 60,
  successes: 60,
  latency: 31.8,
  jitter: 1.1,
  loss: 0,
  availability: 100,
  status: "stable",
};

test("groups consecutive unhealthy buckets and explains the failing metric", () => {
  const points = [
    stable,
    {
      ...stable,
      checked_at: "2026-07-26T00:15:00Z",
      successes: 59,
      loss: 1.67,
      availability: 98.33,
      status: "degraded",
      reasons: ["packet_loss"],
    },
    {
      ...stable,
      checked_at: "2026-07-26T00:30:00Z",
      latency: 540,
      status: "degraded",
      reasons: ["high_latency"],
    },
    { ...stable, checked_at: "2026-07-26T00:45:00Z" },
    {
      ...stable,
      checked_at: "2026-07-26T01:00:00Z",
      successes: 0,
      latency: 0,
      jitter: 0,
      loss: 100,
      availability: 0,
      status: "down",
      reasons: ["unreachable"],
    },
  ];

  const incidents = buildQualityIncidents(points, "2026-07-26T01:15:00Z");

  assert.equal(incidents.length, 2);
  assert.equal(incidents[0].title, "多项指标异常");
  assert.equal(incidents[0].duration, "30 分钟");
  assert.match(incidents[0].detail, /最低可用率 98\.3%/);
  assert.match(incidents[0].detail, /峰值延迟 540\.0 ms/);
  assert.equal(incidents[1].title, "连接中断");
  assert.equal(incidents[1].duration, "15 分钟");
  assert.match(incidents[1].detail, /最低可用率 0\.00%/);
});

test("returns exact bucket windows and compact point explanations", () => {
  const points = [
    stable,
    {
      ...stable,
      checked_at: "2026-07-26T00:15:00Z",
      successes: 57,
      loss: 5,
      availability: 95,
      status: "degraded",
      reasons: ["packet_loss"],
    },
  ];

  assert.deepEqual(getProbePointWindow(points, 0, "2026-07-26T00:30:00Z"), {
    start: "2026-07-26T00:00:00Z",
    end: "2026-07-26T00:15:00Z",
  });
  assert.deepEqual(getProbePointWindow(points, 1, "2026-07-26T00:30:00Z"), {
    start: "2026-07-26T00:15:00Z",
    end: "2026-07-26T00:30:00Z",
  });
  assert.equal(probeStatusLabel("degraded"), "质量下降");
  assert.equal(probePointIssue(points[1]), "建连失败 5.00%");
});

test("accepts only current probe snapshots as live data", () => {
  const now = Date.parse("2026-07-26T00:02:00Z");
  const probe = {
    forward_id: "forward-1",
    server_id: "server-1",
    checked_at: "2026-07-26T00:01:00Z",
    attempts: 3,
    successes: 3,
    latency_ms: 20,
    jitter_ms: 1,
    loss_percent: 0,
    status: "stable",
  };

  assert.equal(isProbeFresh(probe, now), true);
  assert.equal(isProbeFresh({ ...probe, checked_at: "2026-07-26T00:00:00Z" }, now), false);
  assert.equal(isProbeFresh({ ...probe, checked_at: "2026-07-26T00:02:01Z" }, now), false);
  assert.equal(isProbeFresh({ ...probe, checked_at: "not-a-date" }, now), false);
});

test("cached date formatters match toLocaleString and toLocaleTimeString output", () => {
  const timestamps = [
    "2026-01-01T00:00:00Z",
    "2026-01-05T03:04:05Z",
    "2026-07-26T00:00:00Z",
    "2026-07-26T12:34:56Z",
    "2026-12-31T23:59:59Z",
  ];

  for (const iso of timestamps) {
    const date = new Date(iso);
    const expectedMonthDayTime = date.toLocaleString("zh-CN", {
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    });
    const expectedHourMinute = date.toLocaleString("zh-CN", {
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    });
    const expectedClock = date.toLocaleTimeString("zh-CN", { hour12: false });

    assert.equal(timeLabel(iso), expectedMonthDayTime);
    assert.equal(formatMonthDayTime(date), expectedMonthDayTime);
    assert.equal(formatHourMinute(date), expectedHourMinute);
    assert.equal(clockLabel(date.getTime()), expectedClock);
  }

  assert.equal(timeLabel(undefined), "—");
  assert.equal(timeLabel(""), "—");
  assert.equal(timeLabel("0001-01-01T00:00:00Z"), "—");
  assert.equal(timeLabel("not-a-date"), "—");

  // Same-day probe window omits date on the end timestamp; cross-day window keeps it.
  const sameDayStart = new Date(2026, 6, 26, 8, 15, 0);
  const sameDayEnd = new Date(2026, 6, 26, 8, 30, 0);
  const expectedSameDay = `${sameDayStart.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })} – ${sameDayEnd.toLocaleString("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })}`;
  assert.equal(formatProbeWindow(sameDayStart.toISOString(), sameDayEnd.toISOString()), expectedSameDay);

  const crossDayStart = new Date(2026, 6, 26, 23, 45, 0);
  const crossDayEnd = new Date(2026, 6, 27, 0, 0, 0);
  const expectedCrossDay = `${crossDayStart.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })} – ${crossDayEnd.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })}`;
  assert.equal(formatProbeWindow(crossDayStart.toISOString(), crossDayEnd.toISOString()), expectedCrossDay);
});
