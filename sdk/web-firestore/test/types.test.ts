// The Flyerbase client satisfies DataStore as is: the seam hands out either.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "@flyerbase/web";
import type { DataStore } from "../src/index.js";

test("Flyerbase is a DataStore", () => {
  const s: DataStore = new Flyerbase({ url: "http://127.0.0.1:1" });
  assert.equal(typeof s.collection("posts").doc("p1").get, "function");
});
