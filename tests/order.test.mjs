import assert from "node:assert/strict";
import test from "node:test";
import { applyOrder, moveWithin } from "../app/lib/order.ts";

test("moving a card reorders the whole list", () => {
  const order = ["a", "b", "c", "d"];
  assert.deepEqual(moveWithin(order, order, "a", "c"), ["b", "c", "a", "d"]);
  assert.deepEqual(moveWithin(order, order, "d", "a"), ["d", "a", "b", "c"]);
  assert.deepEqual(moveWithin(order, order, "b", "b"), order);
  assert.deepEqual(moveWithin(order, order, "x", "b"), order);
});

test("moving within a filtered list keeps hidden items in their slots", () => {
  const order = ["a", "x", "b", "y", "c"];
  assert.deepEqual(moveWithin(order, ["a", "b", "c"], "c", "a"), ["c", "x", "a", "y", "b"]);
  assert.deepEqual(moveWithin(order, ["a", "b", "c"], "a", "b"), ["b", "x", "a", "y", "c"]);
});

test("adjacent one-step moves swap neighbors at list boundaries", () => {
  assert.deepEqual(moveWithin(["a", "b"], ["a", "b"], "a", "b"), ["b", "a"]);
  assert.deepEqual(moveWithin(["a", "b"], ["a", "b"], "b", "a"), ["b", "a"]);
  const order = ["a", "b", "c", "d"];
  assert.deepEqual(moveWithin(order, order, "a", "b"), ["b", "a", "c", "d"]);
  assert.deepEqual(moveWithin(order, order, "b", "a"), ["b", "a", "c", "d"]);
  assert.deepEqual(moveWithin(order, order, "c", "d"), ["a", "b", "d", "c"]);
  assert.deepEqual(moveWithin(order, order, "d", "c"), ["a", "b", "d", "c"]);
});

test("adjacent one-step moves within filtered lists keep hidden items fixed", () => {
  const order = ["srv-1", "hidden-1", "srv-2", "hidden-2", "srv-3"];
  const visible = ["srv-1", "srv-2", "srv-3"];
  const step1 = moveWithin(order, visible, "srv-2", "srv-1");
  assert.deepEqual(step1, ["srv-2", "hidden-1", "srv-1", "hidden-2", "srv-3"]);
  const step2 = moveWithin(step1, ["srv-2", "srv-1", "srv-3"], "srv-1", "srv-3");
  assert.deepEqual(step2, ["srv-2", "hidden-1", "srv-3", "hidden-2", "srv-1"]);
});

test("a saved order applies to items read before it was stored", () => {
  const items = [{ id: "a" }, { id: "b" }, { id: "c" }, { id: "new" }];
  assert.deepEqual(applyOrder(items, ["c", "a", "b"]).map((item) => item.id), ["c", "a", "b", "new"]);
  assert.deepEqual(applyOrder(items, ["b", "gone", "a"]).map((item) => item.id), ["b", "a", "c", "new"]);
});
