import assert from "node:assert/strict";
import test from "node:test";
import { ApiError } from "../app/lib/api.ts";
import { COPY } from "../app/lib/copy.ts";
import { API_ERROR_MESSAGES, errorDetails, formatApiError } from "../app/lib/errors.ts";
import { unitDetail } from "../app/lib/status.ts";

test("formatApiError maps every documented backend error code to plain Chinese", () => {
  for (const [code, expected] of Object.entries(API_ERROR_MESSAGES)) {
    if (code === "login_locked" || code === "totp_locked") continue;
    const err = new ApiError(400, "raw english message", code, 0, "debug detail");
    const text = formatApiError(err);
    assert.equal(text, expected);
    assert.match(text, /[\u4e00-\u9fff]/);
    assert.equal(errorDetails(err), "debug detail");
  }
  assert.equal(
    formatApiError(new ApiError(429, "locked", "login_locked", 120)),
    "失败次数过多，请 2 分钟后再试",
  );
  assert.equal(
    formatApiError(new ApiError(429, "locked", "totp_locked", 30)),
    "验证码错误次数过多，请 30 秒后再试",
  );
});

test("formatApiError preserves contextual Chinese validation errors and hides raw English errors", () => {
  assert.equal(
    formatApiError(new ApiError(409, "第 2 个节点：监听端口 8443 已被占用", "conflict")),
    "第 2 个节点：监听端口 8443 已被占用",
  );
  assert.equal(
    formatApiError(new ApiError(500, "sql: no rows in result set", "unknown_code")),
    "操作失败，请重试",
  );
  assert.equal(formatApiError(new Error("TypeError: fetch failed")), "操作失败，请重试");
  assert.equal(formatApiError(new Error("自定义中文错误")), "自定义中文错误");
});

test("unitDetail translates all common systemd lifecycle states and unknown states to Chinese", () => {
  assert.equal(unitDetail({ name: "u", active_state: "active", sub_state: "running" }), "运行中");
  assert.equal(unitDetail({ name: "u", active_state: "activating", sub_state: "auto-restart" }), "反复重启");
  assert.equal(unitDetail({ name: "u", active_state: "activating", sub_state: "start" }), "启动中");
  assert.equal(unitDetail({ name: "u", active_state: "deactivating", sub_state: "stop-sigterm" }), "停止中");
  assert.equal(unitDetail({ name: "u", active_state: "reloading", sub_state: "reload" }), "重载中");
  assert.equal(unitDetail({ name: "u", active_state: "failed", sub_state: "failed" }), "启动失败");
  assert.equal(unitDetail({ name: "u", active_state: "inactive", sub_state: "dead" }), "已停止");
  assert.equal(unitDetail({ name: "u", active_state: "active", sub_state: "exited" }), "运行异常");
  assert.equal(unitDetail({ name: "u", active_state: "maintenance", sub_state: "weird" }), "状态异常");
});

test("shared Chinese copy glossary defines unified resource, probe, and action labels", () => {
  assert.equal(COPY.resources.forward, "转发");
  assert.equal(COPY.overview.forwardsHealthy, "转发正常");
  assert.equal(COPY.overview.forwardsSection, "转发");
  assert.deepEqual(
    [COPY.probe.stable, COPY.probe.degraded, COPY.probe.down],
    ["正常", "波动", "不可达"],
  );
  assert.equal(COPY.actions.copyClientLink, "复制客户端链接");
});
