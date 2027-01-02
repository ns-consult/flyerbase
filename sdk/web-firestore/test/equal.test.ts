// refEqual(), queryEqual() and snapshotEqual() in every store, beside what
// Firebase's own say of the same references and queries.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import * as firebase from "firebase/firestore";
import { and, filter, Flyerbase, GeoPoint, or, queryEqual, refEqual, snapshotEqual, Timestamp, type Converter } from "@flyerbase/web";
import { firestoreAdapter, liveSeam, seam, type CollRef, type DataStore, type QueryRef } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

const upper: Converter<{ n: number }> = { toFirestore: (m: { n: number }) => ({ n: m.n }), fromFirestore: (s: { data(): { n: number } }) => ({ n: s.data().n }) };

describe("the same or not", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: firebase.Firestore;
  let stores: [string, DataStore, DataStore][];
  before(async () => {
    firebase.setLogLevel("silent");
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-e-${process.pid}` }, `e${process.pid}`);
    fs = firebase.getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    firebase.connectFirestoreEmulator(fs, host, Number(port));
    const client = () => new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) });
    const flyerbase = client();
    const firestore = firestoreAdapter(fs);
    const other = client();
    const live = liveSeam({ flyerbase, firestore, flag: () => false });
    stores = [
      ["flyerbase", flyerbase, other],
      ["firestore", firestore, flyerbase],
      ["seam", seam({ flyerbase, firestore, flag: () => true }).store("table"), seam({ flyerbase: other, firestore, flag: () => true }).store("table")],
      ["live seam", live.store("table"), live.store("posts")],
    ];
  });
  after(async () => {
    if (fs) await firebase.terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  test("references", () => {
    for (const [name, db, other] of stores) {
      const a = db.doc("table/a");
      assert.ok(refEqual(a, db.collection("table").doc("a")), name);
      assert.ok(refEqual(a, db.doc("table/a/more/b").parent.parent!), name);
      assert.ok(refEqual(a.parent, db.collection("table")), name);
      assert.ok(!refEqual(a, db.doc("table/b")), name);
      assert.ok(!refEqual(a, db.doc("table/a/more/a")), name);
      assert.ok(!refEqual(a, other.doc("table/a")), `${name}: another store`);
      assert.ok(!refEqual(a, a.withConverter(upper)), name);
      assert.ok(refEqual(a.withConverter(upper), db.collection("table").withConverter(upper).doc("a")), name);
      assert.ok(refEqual(a, a.withConverter(upper).withConverter(null)), name);
    }
  });

  test("queries: each is the same as itself made anew, and as no other", () => {
    const t = (s: number) => new Timestamp(s, 5);
    const shapes: Record<string, (c: CollRef) => QueryRef> = {
      all: (c) => c,
      where: (c) => c.where("n", "==", 1),
      value: (c) => c.where("n", "==", 2),
      text: (c) => c.where("n", "==", "1"),
      op: (c) => c.where("n", ">=", 1),
      field: (c) => c.where("m", "==", 1),
      time: (c) => c.where("n", "==", t(1)),
      "another time": (c) => c.where("n", "==", t(2)),
      place: (c) => c.where("n", "==", new GeoPoint(1, 2)),
      list: (c) => c.where("n", "in", [1, 2]),
      "list turned": (c) => c.where("n", "in", [2, 1]),
      lists: (c) => c.where("n", "in", [{ a: [1] }, { a: [2] }]),
      two: (c) => c.where("n", "==", 1).where("m", "==", 1),
      "two turned": (c) => c.where("m", "==", 1).where("n", "==", 1),
      or: (c) => c.where(or(filter("n", "==", 1), filter("m", "==", 1))),
      and: (c) => c.where(and(filter("n", "==", 1), filter("m", "==", 1))),
      order: (c) => c.orderBy("n"),
      "order down": (c) => c.orderBy("n", "desc"),
      limit: (c) => c.orderBy("n").limit(3),
      "limit 4": (c) => c.orderBy("n").limit(4),
      last: (c) => c.orderBy("n").limitToLast(3),
      after: (c) => c.orderBy("n").startAfter({ path: "table/a", data: () => ({ n: 1 }) }),
      at: (c) => c.orderBy("n").startAt({ path: "table/a", data: () => ({ n: 1 }) }),
      "after b": (c) => c.orderBy("n").startAfter({ path: "table/b", data: () => ({ n: 1 }) }),
      // Not ready to be sent yet, but it can be compared.
      "last without an order": (c) => c.limitToLast(3),
    };
    for (const [name, db, other] of stores) {
      for (const [x, a] of Object.entries(shapes)) {
        for (const [y, b] of Object.entries(shapes)) {
          assert.equal(queryEqual(a(db.collection("table")), b(db.collection("table"))), x === y, `${name}: ${x}, ${y}`);
        }
        assert.ok(!queryEqual(a(db.collection("table")), a(db.collection("other"))), `${name}: ${x}`);
        assert.ok(!queryEqual(a(db.collection("table")), a(other.collection("table"))), `${name}: ${x}, another store`);
        assert.ok(!queryEqual(a(db.collection("table")), a(db.collection("table")).withConverter(upper)), `${name}: ${x}`);
        assert.ok(queryEqual(a(db.collection("table")).withConverter(upper), a(db.collection("table")).withConverter(upper)), `${name}: ${x}`);
      }
      assert.ok(queryEqual(db.collectionGroup("table"), db.collectionGroup("table")), name);
      assert.ok(!queryEqual(db.collectionGroup("table"), db.collection("table")), name);
      const c = db.collection("table").orderBy("n");
      assert.ok(queryEqual(c.limit(9).limit(3), c.limit(3)), `${name}: the last limit counts`);
    }
    // Firebase's own answers to what could be argued about.
    const c = firebase.collection(fs, "table");
    const q = firebase.query;
    const [n, m] = [firebase.where("n", "==", 1), firebase.where("m", "==", 1)];
    assert.ok(!firebase.queryEqual(q(c, n, m), q(c, m, n)));
    assert.ok(!firebase.queryEqual(q(c, firebase.where("n", "in", [1, 2])), q(c, firebase.where("n", "in", [2, 1]))));
    assert.ok(firebase.queryEqual(q(c, firebase.limit(9), firebase.limit(3)), q(c, firebase.limit(3))));
  });

  test("snapshots", async () => {
    for (const [i, [name, db]] of stores.entries()) {
      const coll = db.collection(`table/eq${process.pid}-${i}/posts`);
      const a = coll.doc("a");
      const at = new Timestamp(1_700_000_000, 5000);
      await a.set({ n: 1, at, friend: coll.doc("b"), deep: { x: [1, { y: 2 }] } });
      await coll.doc("b").set({ n: 2, at });
      await eventually(() => coll.get(), (s) => s.size === 2);
      await eventually(() => a.get(), (s) => s.exists);
      const one = await a.get();
      assert.ok(snapshotEqual(one, await a.get()), name);
      assert.ok(!snapshotEqual(one, await coll.doc("b").get()), name);
      assert.ok(!snapshotEqual(await coll.doc("x").get(), await coll.doc("y").get()), name);
      assert.ok(snapshotEqual(await coll.doc("x").get(), await coll.doc("x").get()), name);
      const typed = await a.withConverter(upper).get();
      assert.ok(!snapshotEqual(one, typed), name);
      assert.ok(snapshotEqual(typed, await a.withConverter(upper).get()), name);
      const list = await coll.orderBy("n").get();
      assert.ok(snapshotEqual(list, await coll.orderBy("n").get()), name);
      assert.ok(snapshotEqual(list.docs[0], one), name);
      assert.ok(!snapshotEqual(list, await coll.orderBy("n", "desc").get()), name);
      assert.ok(!snapshotEqual(list, await coll.orderBy("n").limit(1).get()), name);
      await a.update({ n: 3 });
      await eventually(() => a.get(), (s) => s.get("n") === 3);
      assert.ok(!snapshotEqual(one, await a.get()), name);
    }
  });
});
