// Functions that hear who changed a document (onDocumentCreatedWithAuthContext
// and its like), and the kit's own, which copy out of Firebase and stay there.

import assert from "node:assert/strict";
import { describe, test } from "node:test";
import * as firestore from "firebase-functions/v2/firestore";
import { codebase } from "../src/codebase.js";
import { mirrorCollections, mirrorObjects } from "../src/functions.js";
import { runnable } from "../src/run-function.js";

const never = () => {
  throw new Error("this runs only on Firebase");
};

describe("functions that hear who changed a document", () => {
  const event = (change: string, more: object = {}, database = "default") => ({
    id: "e1", type: `dev.flyerbase.document.v1.${change}`, source: `//flyerbase/projects/demo/envs/prod/databases/${database}`, subject: "documents/orders/o1",
    time: "2027-01-01T00:00:00Z", specversion: "1.0", deliveryAttempt: "1", data: { new: { title: "a" }, old: { title: "b" } }, ...more,
  });

  test("authType and authId, for every kind of principal", async () => {
    const heard: unknown[] = [];
    const run = runnable("f", firestore.onDocumentCreatedWithAuthContext("orders/{id}", (e) => void heard.push([e.authType, e.authId, e.params.id, e.data?.get("title")])));
    for (const [authtype, authid, type] of [
      ["user", "ana", "unknown"], ["anonymous", "u7", "unknown"], ["operator", "ops", "unknown"], ["unauthenticated", undefined, "unauthenticated"],
      ["workload", "billing", "service_account"], ["agent", "helper", "service_account"], ["system", "flyerbase", "system"], [undefined, undefined, "unknown"], ["toString", "x", "unknown"],
    ]) {
      await run.prepare(event("created", { authtype, authid }))();
      assert.deepEqual(heard.pop(), [type, authid, "o1", "a"], authtype);
    }
  });

  test("the other kinds take their events, and the plain ones don't hear of it", async () => {
    const heard: unknown[] = [];
    const hear = (e: object) => void heard.push("authType" in e ? e.authType : "nobody");
    const who = { authtype: "workload", authid: "billing" };
    await runnable("f", firestore.onDocumentUpdatedWithAuthContext("orders/{id}", hear)).prepare(event("updated", who))();
    await runnable("f", firestore.onDocumentDeletedWithAuthContext("orders/{id}", hear)).prepare(event("erased", who))();
    await runnable("f", firestore.onDocumentWrittenWithAuthContext("orders/{id}", hear)).prepare(event("created", who))();
    await runnable("f", firestore.onDocumentWritten("orders/{id}", hear)).prepare(event("created", who))();
    assert.deepEqual(heard, ["service_account", "service_account", "service_account", "nobody"]);
    assert.throws(() => runnable("f", firestore.onDocumentUpdatedWithAuthContext("orders/{id}", hear)).prepare(event("created", who)), /doesn't take an event/);
  });

  test("the event names the database that it comes from", async () => {
    const heard: string[] = [];
    const run = runnable("f", firestore.onDocumentCreated("orders/{id}", (e) => void heard.push(e.database)));
    await run.prepare(event("created"))();
    await run.prepare(event("created", {}, "shop"))();
    assert.deepEqual(heard, ["(default)", "shop"]);
  });

  test("deployed like the plain ones, and the kit's mirrors stay on Firebase", () => {
    const out = codebase(
      {
        onNew: firestore.onDocumentCreatedWithAuthContext("orders/{id}", () => {}),
        onAny: firestore.onDocumentWrittenWithAuthContext("orders/{id}", () => {}),
        mirror: mirrorCollections(["posts"], { mirror: never }),
        files: mirrorObjects({ mirror: never, bucket: "acme.appspot.com" }),
      },
      { image: "x:1", app: "/app", codebase: "shop" },
    );
    assert.deepEqual(out.refused, []);
    assert.deepEqual(out.functions.map((f) => [f.metadata.name, f.spec.trigger]), [
      ["on-any", { document: { path: "orders/{id}" } }],
      ["on-new", { document: { path: "orders/{id}", events: ["created"] } }],
    ]);
    assert.match(out.notes.join("\n"), /^files\.deleted, files\.finalized, files\.metadataUpdated, mirror\.posts: stays on Firebase/m);
    assert.throws(() => runnable("mirror.posts", mirrorCollections(["posts"], { mirror: never }).posts), /stays on Firebase/);
  });
});
