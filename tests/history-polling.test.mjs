import assert from "node:assert/strict";
import test from "node:test";
import { buildIndex } from "../app/lib/fleet.ts";
import {
  HISTORY_TTL_MS,
  isHistoryFresh,
  isPollingHistoryRoute,
  mergeHistoryCache,
  pruneHistoryCache,
  requiredHistoryIds,
  shouldReuseCachedHistory,
  staleHistoryIds,
} from "../app/lib/history.ts";

function makeForward(id, ingress, overrides = {}) {
  return {
    id,
    ingress_server_id: ingress,
    name: `Route ${id}`,
    listen_port: 25000,
    networks: ["tcp"],
    target_host: "target.example.com",
    target_port: 443,
    engine: "sing-box",
    enabled: true,
    ...overrides,
  };
}

function makeHistory(latency = 20) {
  return {
    summary: {
      availability_percent: 100,
      avg_latency_ms: latency,
      p95_latency_ms: latency,
      avg_jitter_ms: 1,
      loss_percent: 0,
      incidents: 0,
      sample_count: 1,
      from: "2026-10-04T12:00:00Z",
      to: "2026-10-05T12:00:00Z",
    },
    points: [],
  };
}

const fleet = {
  servers: [
    { id: "srv-a", name: "Entry A", address: "192.0.2.1", egress_ipv4: true, egress_ipv6: false, traffic_reset_day: 1, agent_status: "online" },
    { id: "srv-b", name: "Exit B", address: "198.51.100.1", egress_ipv4: true, egress_ipv6: false, traffic_reset_day: 1, agent_status: "online" },
    { id: "srv-c", name: "Other C", address: "203.0.113.1", egress_ipv4: true, egress_ipv6: false, traffic_reset_day: 1, agent_status: "online" },
  ],
  nodes: [
    { id: "node-b", server_id: "srv-b", name: "Node B", protocol: "vless-reality", listen_port: 443, enabled: true, managed: true, profile: "" },
  ],
  forwards: [
    makeForward("fwd-out-a", "srv-a", { target_node_id: "node-b" }),
    makeForward("fwd-in-b", "srv-c", { target_server_id: "srv-b" }),
    makeForward("fwd-other-c", "srv-c"),
    makeForward("fwd-disabled", "srv-a", { enabled: false }),
    makeForward("fwd-udp", "srv-a", { networks: ["udp"] }),
  ],
  probes: [],
  config: [],
  cores: { targets: [], jobs: [] },
  traffic: { items: [] },
};

const index = buildIndex(fleet);

test("requiredHistoryIds scopes polling to overview, forwards, and server routes", () => {
  assert.equal(isPollingHistoryRoute({ page: "overview" }), true);
  assert.equal(isPollingHistoryRoute({ page: "forwards" }), true);
  assert.equal(isPollingHistoryRoute({ page: "server", id: "srv-a" }), true);
  assert.equal(isPollingHistoryRoute({ page: "servers" }), false);
  assert.equal(isPollingHistoryRoute({ page: "nodes" }), false);
  assert.equal(isPollingHistoryRoute({ page: "forward", id: "fwd-out-a" }), false);

  assert.deepEqual(
    requiredHistoryIds({ page: "overview" }, fleet.forwards, index),
    ["fwd-in-b", "fwd-other-c", "fwd-out-a"],
  );
  assert.deepEqual(
    requiredHistoryIds({ page: "forwards" }, fleet.forwards, index),
    ["fwd-in-b", "fwd-other-c", "fwd-out-a"],
  );
  assert.deepEqual(
    requiredHistoryIds({ page: "forwards", server: "srv-a" }, fleet.forwards, index),
    ["fwd-out-a"],
  );
  // Server B has no outgoing forwards, but both fwd-out-a (via node-b) and fwd-in-b (via target_server_id) target it.
  assert.deepEqual(
    requiredHistoryIds({ page: "server", id: "srv-b" }, fleet.forwards, index),
    ["fwd-in-b", "fwd-out-a"],
  );
  assert.deepEqual(
    requiredHistoryIds({ page: "server", id: "srv-a" }, fleet.forwards, index),
    ["fwd-out-a"],
  );
  assert.deepEqual(requiredHistoryIds({ page: "servers" }, fleet.forwards, index), []);
  assert.deepEqual(requiredHistoryIds({ page: "nodes" }, fleet.forwards, index), []);
  assert.deepEqual(requiredHistoryIds({ page: "forward", id: "fwd-out-a" }, fleet.forwards, index), []);
});

test("incremental cache tracks per-forward timestamps, fetches only missing/stale IDs, and prunes removed forwards", () => {
  const t0 = 1_700_000_000_000;
  let cache = new Map();
  const initialIds = ["fwd-1", "fwd-2"];

  assert.deepEqual(staleHistoryIds(initialIds, cache, t0), ["fwd-1", "fwd-2"]);

  cache = mergeHistoryCache(cache, {
    "fwd-1": makeHistory(15),
    "fwd-2": makeHistory(25),
  }, t0);

  // Immediately after fetch, neither is stale.
  assert.deepEqual(staleHistoryIds(initialIds, cache, t0 + 10_000), []);

  // Adding a new forward fetches ONLY the new forward ID; existing cached entries remain intact.
  assert.deepEqual(staleHistoryIds(["fwd-1", "fwd-2", "fwd-3"], cache, t0 + 10_000), ["fwd-3"]);
  cache = mergeHistoryCache(cache, { "fwd-3": makeHistory(35) }, t0 + 10_000);
  assert.equal(cache.get("fwd-1")?.history.summary.avg_latency_ms, 15);
  assert.equal(cache.get("fwd-2")?.history.summary.avg_latency_ms, 25);
  assert.equal(cache.get("fwd-3")?.history.summary.avg_latency_ms, 35);

  // After 5 minutes from t0, fwd-1 and fwd-2 are stale while fwd-3 (fetched 10s later) is still fresh.
  assert.deepEqual(
    staleHistoryIds(["fwd-1", "fwd-2", "fwd-3"], cache, t0 + HISTORY_TTL_MS),
    ["fwd-1", "fwd-2"],
  );
  assert.equal(isHistoryFresh(cache.get("fwd-1"), t0 + HISTORY_TTL_MS), false);
  assert.equal(isHistoryFresh(cache.get("fwd-3"), t0 + HISTORY_TTL_MS), true);

  // Disabling or deleting fwd-2 prunes only fwd-2 and keeps fwd-1 and fwd-3 intact.
  const pruned = pruneHistoryCache(cache, new Set(["fwd-1", "fwd-3"]));
  assert.equal(pruned.has("fwd-2"), false);
  assert.equal(pruned.get("fwd-1")?.history.summary.avg_latency_ms, 15);
  assert.equal(pruned.get("fwd-3")?.history.summary.avg_latency_ms, 35);

  // Pruning with no removed keys returns the same Map reference.
  assert.equal(pruneHistoryCache(pruned, new Set(["fwd-1", "fwd-3"])), pruned);
});

test("Quality reuses fresh 24h cache on initial load only and fetches on range change, refresh, or probeNow", () => {
  const t0 = 1_700_000_000_000;
  const freshEntry = { history: makeHistory(18), fetchedAt: t0 };

  assert.equal(shouldReuseCachedHistory("24h", 0, 0, freshEntry, t0 + 60_000), true);
  assert.equal(shouldReuseCachedHistory("24h", 0, 0, freshEntry, t0 + HISTORY_TTL_MS), false);
  assert.equal(shouldReuseCachedHistory("24h", 0, 0, undefined, t0), false);
  // Switching range, clicking refresh (reload > 0), or running probeNow (version > 0) bypasses cache.
  assert.equal(shouldReuseCachedHistory("1h", 0, 0, freshEntry, t0 + 1_000), false);
  assert.equal(shouldReuseCachedHistory("6h", 0, 0, freshEntry, t0 + 1_000), false);
  assert.equal(shouldReuseCachedHistory("7d", 0, 0, freshEntry, t0 + 1_000), false);
  assert.equal(shouldReuseCachedHistory("24h", 1, 0, freshEntry, t0 + 1_000), false);
  assert.equal(shouldReuseCachedHistory("24h", 0, 1, freshEntry, t0 + 1_000), false);
});
