// firebase-admin (Node, gRPC) against the compat endpoint, unchanged:
// FIRESTORE_EMULATOR_HOST points it at the proxy, as at the Firestore emulator.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { initializeApp } from "firebase-admin/app";
import { getFirestore, FieldValue, Timestamp, GeoPoint } from "firebase-admin/firestore";
import { killedSince } from "./repeats.mjs";

process.env.FIRESTORE_EMULATOR_HOST ??= "127.0.0.1:8091";
const app = initializeApp({ projectId: "demo" }, "admin-" + Date.now());
const db = getFirestore(app);
const run = Date.now().toString(36);
const col = (name) => db.collection(name).doc(run).collection(name);
after(() => db.terminate());

test("create, get, set merge, update, delete", async () => {
  const ref = db.collection("notes").doc(`a-${run}`);
  await ref.create({ title: "hello", n: 1, nested: { a: 1, b: 2 } });
  await assert.rejects(ref.create({ title: "again" }), /ALREADY_EXISTS|already exists/i);
  let snap = await ref.get();
  assert.equal(snap.exists, true);
  assert.deepEqual(snap.data(), { title: "hello", n: 1, nested: { a: 1, b: 2 } });
  await ref.set({ extra: true }, { merge: true });
  await ref.update({ "nested.a": 10, n: FieldValue.delete() });
  snap = await ref.get();
  assert.deepEqual(snap.data(), { title: "hello", extra: true, nested: { a: 10, b: 2 } });
  await assert.rejects(db.collection("notes").doc(`missing-${run}`).update({ x: 1 }), /NOT_FOUND|no document/i);
  await ref.delete();
  assert.equal((await ref.get()).exists, false);
});

test("Firestore types round trip", async () => {
  const ref = db.collection("notes").doc(`types-${run}`);
  const ts = Timestamp.fromDate(new Date("2026-01-02T03:04:05.678Z"));
  const other = db.collection("notes").doc("other");
  await ref.set({ ts, geo: new GeoPoint(51.5, -0.12), bytes: Buffer.from([1, 2, 3]), ref: other, dbl: 2.5, whole: 3, list: [ts, "x"] });
  const d = (await ref.get()).data();
  assert.ok(d.ts instanceof Timestamp, "timestamp type kept");
  assert.equal(d.ts.toDate().toISOString(), "2026-01-02T03:04:05.678Z");
  assert.ok(d.geo instanceof GeoPoint);
  assert.equal(d.geo.latitude, 51.5);
  assert.deepEqual([...d.bytes], [1, 2, 3]);
  assert.equal(d.ref.path, "notes/other");
  assert.equal(d.dbl, 2.5);
  assert.equal(d.whole, 3);
  assert.ok(d.list[0] instanceof Timestamp);
});

test("field transforms", async () => {
  const ref = db.collection("counters").doc(`t-${run}`);
  await ref.set({ n: 1, tags: ["a"] });
  await ref.update({ n: FieldValue.increment(4), tags: FieldValue.arrayUnion("b", "a"), at: FieldValue.serverTimestamp() });
  const d = (await ref.get()).data();
  assert.equal(d.n, 5);
  assert.deepEqual(d.tags, ["a", "b"]);
  assert.ok(d.at instanceof Timestamp);
  await ref.update({ tags: FieldValue.arrayRemove("a") });
  assert.deepEqual((await ref.get()).data().tags, ["b"]);
});

test("queries", async () => {
  const cities = col("cities");
  const data = [
    ["SF", { name: "San Francisco", state: "CA", pop: 860000, tags: ["west", "coast"] }],
    ["LA", { name: "Los Angeles", state: "CA", pop: 3900000, tags: ["west"] }],
    ["DC", { name: "Washington", state: null, pop: 680000, tags: ["east"] }],
    ["TOK", { name: "Tokyo", state: null, pop: 9000000, tags: [] }],
    ["BJ", { name: "Beijing", state: null, pop: 21500000, tags: [] }],
  ];
  const b = db.batch();
  for (const [id, d] of data) b.set(cities.doc(id), d);
  await b.commit();

  const ids = (qs) => qs.docs.map((d) => d.id);
  assert.deepEqual(ids(await cities.where("state", "==", "CA").orderBy("pop").get()), ["SF", "LA"]);
  assert.deepEqual(ids(await cities.where("pop", ">", 1000000).orderBy("pop", "desc").get()), ["BJ", "TOK", "LA"]);
  assert.deepEqual(ids(await cities.orderBy("pop").limit(2).get()), ["DC", "SF"]);
  assert.deepEqual(ids(await cities.orderBy("pop").startAfter(860000).limit(2).get()), ["LA", "TOK"]);
  assert.deepEqual(ids(await cities.orderBy("pop").startAt(860000).endAt(3900000).get()), ["SF", "LA"]);
  assert.deepEqual(ids(await cities.orderBy("pop").offset(3).get()), ["TOK", "BJ"]);
  assert.deepEqual(ids(await cities.where("tags", "array-contains", "west").orderBy("pop").get()), ["SF", "LA"]);
  assert.deepEqual(ids(await cities.where("name", "in", ["Tokyo", "Beijing"]).orderBy("name").get()), ["BJ", "TOK"]);
  assert.deepEqual(ids(await cities.where("state", "==", null).orderBy("pop").limitToLast(1).get()), ["BJ"]);
  const sel = await cities.select("name").where("state", "==", "CA").orderBy("pop").get();
  assert.deepEqual(sel.docs[0].data(), { name: "San Francisco" });
  // a cursor from a snapshot (orderBy plus document name)
  const first = (await cities.orderBy("pop").limit(1).get()).docs[0];
  assert.deepEqual(ids(await cities.orderBy("pop").startAfter(first).limit(1).get()), ["SF"]);

  const count = await cities.where("state", "==", null).count().get();
  assert.equal(count.data().count, 3);
  const agg = await cities.aggregate({ total: (await import("firebase-admin/firestore")).AggregateField.sum("pop") }).get();
  assert.equal(agg.data().total, 860000 + 3900000 + 680000 + 9000000 + 21500000);
});

test("collection group query", async () => {
  await db.collection("rooms").doc(`r1-${run}`).collection("messages").doc("m1").set({ run, text: "hi" });
  await db.collection("rooms").doc(`r2-${run}`).collection("messages").doc("m2").set({ run, text: "yo" });
  const qs = await db.collectionGroup("messages").where("run", "==", run).orderBy("text").get();
  assert.deepEqual(qs.docs.map((d) => d.ref.path), [`rooms/r1-${run}/messages/m1`, `rooms/r2-${run}/messages/m2`]);
});

test("transactions keep a counter exact under contention", async () => {
  const ref = db.collection("counters").doc(`txn-${run}`);
  await ref.set({ n: 0, by: [] });
  const start = Date.now();
  let repeat = false;
  await Promise.all(
    Array.from({ length: 8 }, (_, i) =>
      db.runTransaction(async (tx) => {
        const { n, by } = (await tx.get(ref)).data();
        if (by.includes(i)) return void (repeat = true); // saved, but its answer was lost
        tx.update(ref, { n: n + 1, by: [...by, i] });
      }),
    ),
  );
  const { n, by } = (await ref.get()).data();
  assert.deepEqual([n, by.length], [8, 8]);
  assert.ok(!repeat || killedSince(start), "a transaction ran again though it was already saved");
});

test("onSnapshot: document and query listeners", async () => {
  const room = col("rooms");
  const docRef = room.doc("live");
  const seen = [];
  const got = new Promise((resolve) => {
    const unsub = docRef.onSnapshot((s) => {
      seen.push(s.exists ? s.get("v") : null);
      if (seen.at(-1) === 2) {
        unsub();
        resolve();
      }
    });
  });
  const qseen = [];
  const qgot = new Promise((resolve) => {
    const unsub = room.where("v", ">=", 1).orderBy("v").onSnapshot((qs) => {
      qseen.push(qs.docs.map((d) => `${d.id}:${d.get("v")}`).join(","));
      if (qseen.at(-1) === "live:2,other:5") {
        unsub();
        resolve();
      }
    });
  });
  await new Promise((r) => setTimeout(r, 300));
  await docRef.set({ v: 1 });
  await docRef.set({ v: 2 });
  await room.doc("other").set({ v: 5 });
  await Promise.race([Promise.all([got, qgot]), new Promise((_, rej) => setTimeout(() => rej(new Error(`timeout doc=${seen} query=${qseen.join(" | ")}`)), 10000))]);
  assert.deepEqual(seen.filter((v) => v !== null), [1, 2]);
  assert.equal(qseen.at(-1), "live:2,other:5");
});

// Firestore takes requests of up to 18 MiB, more than gRPC servers start out with.
test("a batch of 500 writes and 9 MiB, and one above the limit", async () => {
  const c = col("rooms");
  const text = "x".repeat(18 << 10);
  const b = db.batch();
  for (let n = 0; n < 500; n++) b.create(c.doc(`large${n}`), { n, text });
  await b.commit();
  assert.equal((await c.where("n", ">=", 0).count().get()).data().count, 500);
  assert.equal((await c.doc("large499").get()).get("text"), text);
  const over = db.batch();
  for (let n = 0; n < 19; n++) over.create(c.doc(`over${n}`), { text: "x".repeat(1_000_000) });
  await assert.rejects(over.commit(), (e) => e.code === 3 && /payload size exceeds the limit: 18874368 bytes/.test(e.message));
  assert.equal((await c.doc("over0").get()).exists, false);
});
