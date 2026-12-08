import assert from "node:assert/strict";
import test from "node:test";
import { clampChartIndex, nextChartIndex } from "../app/lib/chart.ts";

test("clampChartIndex keeps in-range selections and clears out-of-range or empty selections", () => {
  assert.equal(clampChartIndex(null, 5), null);
  assert.equal(clampChartIndex(0, 5), 0);
  assert.equal(clampChartIndex(4, 5), 4);
  assert.equal(clampChartIndex(5, 5), null);
  assert.equal(clampChartIndex(10, 5), null);
  assert.equal(clampChartIndex(0, 0), null);
  assert.equal(clampChartIndex(null, 0), null);
});

test("nextChartIndex steps across buckets and clamps to valid bounds", () => {
  // Empty series ignores all navigation keys.
  assert.equal(nextChartIndex("ArrowLeft", null, 0), null);
  assert.equal(nextChartIndex("ArrowRight", null, 0), null);
  assert.equal(nextChartIndex("Home", null, 0), null);
  assert.equal(nextChartIndex("End", null, 0), null);

  // Unrelated keys are ignored.
  assert.equal(nextChartIndex("Tab", 2, 5), null);
  assert.equal(nextChartIndex("ArrowUp", 2, 5), null);
  assert.equal(nextChartIndex("toString", 2, 5), null);

  // Starting from null selection defaults to the last bucket.
  assert.equal(nextChartIndex("ArrowLeft", null, 5), 3);
  assert.equal(nextChartIndex("ArrowRight", null, 5), 4);
  assert.equal(nextChartIndex("Home", null, 5), 0);
  assert.equal(nextChartIndex("End", null, 5), 4);

  // Stepping from an active bucket clamps to [0, count - 1].
  assert.equal(nextChartIndex("ArrowLeft", 0, 5), 0);
  assert.equal(nextChartIndex("ArrowLeft", 2, 5), 1);
  assert.equal(nextChartIndex("ArrowRight", 2, 5), 3);
  assert.equal(nextChartIndex("ArrowRight", 4, 5), 4);
  assert.equal(nextChartIndex("Home", 3, 5), 0);
  assert.equal(nextChartIndex("End", 1, 5), 4);

  // Single-bucket series always resolves to index 0.
  assert.equal(nextChartIndex("ArrowLeft", null, 1), 0);
  assert.equal(nextChartIndex("ArrowRight", null, 1), 0);
  assert.equal(nextChartIndex("Home", 0, 1), 0);
  assert.equal(nextChartIndex("End", 0, 1), 0);
});
