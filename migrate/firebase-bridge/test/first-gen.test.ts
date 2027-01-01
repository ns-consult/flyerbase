// Functions of the 1st generation (firebase-functions/v1): run as they are, and as Functions.
// Run it against another version of firebase-functions with FIRST_GEN_FROM=/a/folder/with/its/node_modules.

import assert from "node:assert/strict";
import type { Server } from "node:http";
import { createRequire } from "node:module";
import type { AddressInfo } from "node:net";
import { after, beforeEach, describe, test } from "node:test";
import { codebase } from "../src/codebase.js";
import { endpointOf } from "../src/endpoint.js";
import { callable } from "../src/run-callable.js";
import { functionServer, runnable } from "../src/run-function.js";
import { requestFunction, requestServer } from "../src/run-request.js";

const clean = () => {
  for (const k of ["GCLOUD_PROJECT", "FIREBASE_CONFIG"]) delete process.env[k];
};
clean();
const require = createRequire(process.env.FIRST_GEN_FROM ? `${process.env.FIRST_GEN_FROM}/x.js` : import.meta.url);
const functions = (() => {
  try {
    return require("firebase-functions/v1") as typeof import("firebase-functions/v1");
  } catch {
    return require("firebase-functions") as typeof import("firebase-functions/v1"); // the versions before 3.16
  }
})();
const { Timestamp, GeoPoint, DocumentReference } = require("firebase-admin/firestore") as typeof import("firebase-admin/firestore");

// eslint-disable-next-line @typescript-eslint/no-explicit-any
type Any = any;
let heard: Any[] = [];
const hear = (...args: unknown[]) => {
  heard = args;
  return null;
};
const app = {
  created: functions.region("europe-west1").runWith({ memory: "512MB", timeoutSeconds: 30, failurePolicy: true, secrets: ["MAIL_KEY"] }).firestore.document("/orders/{id}").onCreate(hear),
  updated: functions.firestore.document("orders/{id}/lines/{line}").onUpdate(hear),
  deleted: functions.firestore.document("orders/{id}").onDelete(hear),
  written: functions.firestore.database("shop").document("orders/{id}").onWrite(hear),
  file: functions.storage.bucket("uploads").object().onFinalize(hear),
  fileGone: functions.storage.bucket("uploads").object().onDelete(hear),
  heard: functions.pubsub.topic("news").onPublish(hear),
  often: functions.pubsub.schedule("every 5 minutes").timeZone("Europe/Vienna").retryConfig({ retryCount: 2, minBackoffDuration: "5s", maxBackoffDuration: "7.5s" }).onRun(hear),
  task: functions.tasks.taskQueue({ retryConfig: { maxAttempts: 2 }, rateLimits: { maxConcurrentDispatches: 3 } }).onDispatch(hear as () => void),
  joined: functions.auth.user().onCreate(hear),
  left: functions.auth.user().onDelete(hear),
  call: functions.https.onCall(hear),
  web: functions.https.onRequest((req, res) => void res.json({ raw: req.rawBody.toString(), body: req.body as unknown })),
};

const servers: Server[] = [];
beforeEach(clean);
after(() => servers.forEach((s) => s.close()));
async function post(server: Server, body: unknown, headers: Record<string, string>) {
  servers.push(server);
  await new Promise<void>((done) => void server.listen(0, done));
  return fetch(`http://127.0.0.1:${(server.address() as AddressInfo).port}/`, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify(body) });
}
async function deliver(name: keyof typeof app | ((...args: Any[]) => unknown), type: string, subject: string, data: unknown, want = 204): Promise<Any[]> {
  heard = [];
  const res = await post(functionServer("f", runnable("f", typeof name === "string" ? app[name] : name)), data, {
    "ce-specversion": "1.0", "ce-id": "ev-1", "ce-type": `dev.flyerbase.${type}`, "ce-source": "//flyerbase/projects/demo/envs/dev", "ce-subject": subject, "ce-time": "2026-12-30T00:44:25.118Z",
  });
  assert.equal(res.status, want, await res.text());
  return heard;
}

describe("a function of the 1st generation", () => {
  test("of a default bucket that nobody names is run, and isn't deployed", async () => {
    // First, since firebase-functions keeps the config that it has once worked out.
    const fn = functions.storage.object().onFinalize(hear);
    assert.match(codebase({ f: fn }, { image: "i", app: "/app", codebase: "shop" }).refused.join(), /^f: names no bucket/);
    const [object] = await deliver(fn, "object.v1.finalized", "buckets/b/objects/x", { bucket: "b", name: "x", size: 0 });
    assert.equal(object.name, "x");
  });

  test("gets a new document with Firestore's values, and its context", async () => {
    const [snap, context] = await deliver("created", "document.v1.created", "documents/orders/o1", {
      new: { n: 3, half: 0.5, name: "Zoë", none: null, yes: true, list: [1, { a: "b" }], map: { deep: { x: 1 } }, at: "2026-01-02T03:04:05.123456789Z", by: "users/alice", where: { latitude: 1, longitude: 2 } },
      types: { at: "timestamp", by: "reference", where: "geopoint" },
    });
    assert.equal(snap.exists, true);
    assert.equal(snap.id, "o1");
    assert.equal(snap.ref.path, "orders/o1");
    const d = snap.data();
    assert.deepEqual({ n: d.n, half: d.half, name: d.name, none: d.none, yes: d.yes, list: d.list, map: d.map }, { n: 3, half: 0.5, name: "Zoë", none: null, yes: true, list: [1, { a: "b" }], map: { deep: { x: 1 } } });
    assert.ok(d.at instanceof Timestamp && d.at.isEqual(new Timestamp(Date.parse("2026-01-02T03:04:05Z") / 1000, 123456789)));
    assert.ok(d.where instanceof GeoPoint && d.where.isEqual(new GeoPoint(1, 2)));
    assert.ok(d.by instanceof DocumentReference && d.by.path === "users/alice");
    assert.equal(snap.createTime.toDate().toISOString(), "2026-12-30T00:44:25.118Z");
    assert.deepEqual(context.params, { id: "o1" });
    assert.equal(context.eventId, "ev-1");
    assert.equal(context.timestamp, "2026-12-30T00:44:25.118Z");
    assert.equal(context.eventType, "google.firestore.document.create");
    assert.equal(context.resource.service, "firestore.googleapis.com");
    assert.match(context.resource.name, /^projects\/[^/]+\/databases\/\(default\)\/documents\/orders\/o1$/);
  });

  test("gets both sides of a change, and a snapshot without a document where there is none", async () => {
    const [change, context] = await deliver("updated", "document.v1.updated", "documents/orders/o1/lines/l2", { old: { n: 1 }, new: { n: 2 } });
    assert.deepEqual([change.before.data(), change.after.data()], [{ n: 1 }, { n: 2 }]);
    assert.deepEqual(context.params, { id: "o1", line: "l2" });
    const [gone] = await deliver("deleted", "document.v1.erased", "documents/orders/o1", { old: {} });
    assert.equal(gone.ref.path, "orders/o1");
    for (const [type, data, before, after] of [["created", { new: { n: 1 } }, false, true], ["deleted", { old: { n: 1 } }, true, false]] as const) {
      const [c] = await deliver("written", `document.v1.${type}`, "documents/orders/o1", data);
      assert.deepEqual([c.before.exists, c.after.exists], [before, after]);
      assert.equal(c.after.ref.path, "orders/o1");
    }
  });

  test("gets files, messages, schedules and tasks", async () => {
    for (const [name, type] of [["file", "finalized"], ["fileGone", "deleted"]] as const) {
      const [object, context] = await deliver(name, `object.v1.${type}`, "buckets/uploads/objects/a/b.png", { bucket: "uploads", name: "a/b.png", size: 12, contentType: "image/png", generation: "7" });
      assert.deepEqual([object.bucket, object.name, object.size, object.contentType, object.id], ["uploads", "a/b.png", "12", "image/png", "uploads/a/b.png/7"]);
      assert.match(context.eventType, /^google\.storage\.object\.(finalize|delete)$/);
    }
    const [message, of] = await deliver("heard", "topic.v1.published", "topics/news", { topic: "news", message: { json: { uid: "a" }, attributes: { plan: "free" }, messageId: "ev-1" } });
    assert.deepEqual([message.json, message.attributes], [{ uid: "a" }, { plan: "free" }]);
    assert.equal(Buffer.from(message.data, "base64").toString(), '{"uid":"a"}');
    assert.match(of.resource.name, /\/topics\/news$/);
    const [context] = await deliver("often", "schedule.v1.fired", "schedules/often", {});
    assert.equal(context.timestamp, "2026-12-30T00:44:25.118Z");
    const [data, task] = await deliver("task", "task.v1.dispatched", "tasks/task", { photo: 1 });
    assert.deepEqual([data, task.queueName, task.retryCount], [{ photo: 1 }, "task", 0]);
  });

  test("gets users, and of those who are gone the uid", async () => {
    const [user, context] = await deliver("joined", "auth.v1.userCreated", "users/alice", {
      uid: "alice", anonymous: false, email: "alice@example.com", emailVerified: true, displayName: "Zoë", createdAt: "2026-01-02T03:04:05Z", roles: ["editor"], claims: { plan: "free" },
      providers: [{ issuer: "https://accounts.google.com", sub: "g-1" }, { issuer: "phone", sub: "+4366012345" }, { issuer: "https://id.example.com", sub: "k-1" }],
    });
    assert.deepEqual([user.uid, user.email, user.emailVerified, user.displayName, user.phoneNumber, user.disabled, user.photoURL], ["alice", "alice@example.com", true, "Zoë", "+4366012345", false, null]);
    assert.deepEqual(user.customClaims, { plan: "free", roles: ["editor"] });
    assert.equal(Date.parse(user.metadata.creationTime), Date.parse("2026-01-02T03:04:05Z"));
    assert.deepEqual(user.toJSON().providerData.map((p: Any) => [p.providerId, p.uid]), [["google.com", "g-1"], ["phone", "+4366012345"], ["https://id.example.com", "k-1"]]);
    assert.equal(context.eventType, "google.firebase.auth.user.create");
    assert.equal(context.eventId, "ev-1");
    const [anonymous] = await deliver("joined", "auth.v1.userCreated", "users/b", { uid: "b", anonymous: true, createdAt: "2026-01-02T03:04:05Z" });
    assert.deepEqual([anonymous.uid, anonymous.email, anonymous.providerData], ["b", null, []]);
    const [gone] = await deliver("left", "auth.v1.userDeleted", "users/alice", { uid: "alice", deletedAt: "2026-02-02T03:04:05Z" });
    assert.deepEqual([gone.uid, gone.email], ["alice", null]);
    assert.deepEqual(await deliver("left", "auth.v1.userCreated", "users/alice", { uid: "alice" }, 400), []);
    assert.deepEqual(await deliver("joined", "auth.v1.userCreated", "users/bob", { uid: "alice" }, 400), []);
  });

  test("isn't called with an event of another kind", async () => {
    assert.deepEqual(await deliver("created", "document.v1.updated", "documents/orders/o1", { old: {}, new: {} }, 400), []);
    assert.deepEqual(await deliver("created", "document.v1.created", "documents/others/o1", { new: {} }, 400), []);
    assert.deepEqual(await deliver("often", "task.v1.dispatched", "tasks/often", {}, 400), []);
  });

  test("answers requests, and is known as onCall", async () => {
    const res = await post(requestServer("web", requestFunction(app.web)!), { a: 1 }, {});
    assert.deepEqual(await res.json(), { raw: '{"a":1}', body: { a: 1 } });
    assert.ok(callable(app.call));
    assert.equal(callable(app.web), undefined);
  });

  test("becomes a Function that runs one event at a time in an instance", () => {
    const out = codebase(app, { image: "i", app: "/app", codebase: "shop", env: { FLYERBASE_ISSUER: "https://id.example.com", FLYERBASE_AUDIENCE: "shop" } });
    assert.deepEqual(out.refused, []);
    const spec = Object.fromEntries(out.functions.map((f) => [f.metadata.annotations["flyerbase.dev/export"], f.spec])) as Record<string, Any>;
    assert.deepEqual(spec.created, {
      image: "i", args: ["dist/src/run-function-main.js", "/app", "created"],
      env: [{ name: "FLYERBASE_ISSUER", value: "https://id.example.com" }, { name: "FLYERBASE_AUDIENCE", value: "shop" }, { name: "MAIL_KEY", valueFrom: { secretKeyRef: { name: "shop-secrets", key: "MAIL_KEY" } } }],
      resources: { limits: { memory: "512Mi" } }, timeout: "30s", scaling: { concurrency: 1 }, trigger: { document: { path: "orders/{id}", events: ["created"] } },
    });
    assert.deepEqual(spec.written.trigger, { document: { database: "shop", path: "orders/{id}" } });
    assert.deepEqual(spec.written.delivery, { maxDeliver: 1 });
    assert.deepEqual(spec.fileGone.trigger, { storage: { bucket: "uploads", events: ["deleted"] } });
    assert.deepEqual(spec.heard.trigger, { topic: { name: "news" } });
    assert.deepEqual([spec.joined.trigger, spec.left.trigger], [{ user: { events: ["created"] } }, { user: { events: ["deleted"] } }]);
    assert.deepEqual(spec.often.trigger, { schedule: { every: "5m" } });
    assert.deepEqual(spec.often.delivery, { maxDeliver: 3, backoff: ["5s", "7500ms"] });
    assert.deepEqual(spec.task.delivery, { maxDeliver: 2, maxInFlight: 3 });
    assert.deepEqual([spec.call.http, spec.call.scaling], [{ public: true }, { concurrency: 1 }]);
    assert.equal(spec.web.args[0], "dist/src/run-request-main.js");
  });

  test("is refused where Flyerbase has no such event, or the code leaves something open", () => {
    const refused = (fn: unknown) => codebase({ f: fn }, { image: "i", app: "/app", codebase: "shop" }).refused.join();
    assert.match(refused(functions.analytics.event("bought").onLog(hear)), /^f: f is a 1st gen Firebase function with the trigger providers\/google\.firebase\.analytics\/eventTypes\/event\.log, which is not supported/);
    assert.match(refused(functions.storage.bucket("b-1").object().onArchive(hear)), /^f: f is made with onObjectArchived/);
    const fn = Object.assign(() => {}, { __endpoint: { platform: "gcfv1", eventTrigger: { eventType: "google.pubsub.topic.publish", eventFilters: { resource: "projects/p/topics/{{ params.TOPIC }}" } } } });
    assert.match(refused(fn), /the parameter TOPIC has to have its value in the environment/);
    process.env.TOPIC = "news";
    assert.equal(endpointOf(fn)!.eventTrigger!.eventFilters!.topic, "news");
    delete process.env.TOPIC;
  });
});
