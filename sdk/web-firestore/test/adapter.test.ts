// The same scenarios against Flyerbase and against Firestore through the
// adapter: both stores must answer alike, which is what lets the seam flip.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import {
  Bytes,
  GeoPoint,
  Timestamp,
  connectFirestoreEmulator,
  doc as fsDoc,
  getDoc,
  getFirestore,
  setDoc,
  terminate,
  type Firestore,
} from "firebase/firestore";
import { Flyerbase, FlyerbaseError } from "@flyerbase/web";
import { firestoreAdapter, seam, type DataStore, type DocSnap, type QuerySnap } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

describe("adapter and Flyerbase answer alike", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let stores: [string, DataStore][];
  let run = 0;

  before(async () => {
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-adapter-${process.pid}` }, `t${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    const flyerbase = new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) });
    stores = [
      ["flyerbase", flyerbase],
      ["firestore", firestoreAdapter(fs)],
    ];
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  /** A fresh posts collection per test and store: posts/{run}/items is its own collection. */
  const fresh = () => `posts/r${++run}/items`;
  const conflict = (e: unknown) => e instanceof FlyerbaseError && e.conflict;

  test("documents: create, set, update, delete", async () => {
    for (const [name, db] of stores) {
      const ref = db.collection(fresh()).doc("a");
      await ref.create({ title: "Jazz", n: 1, at: "x" });
      await assert.rejects(ref.create({ title: "again" }), conflict, `${name}: second create`);
      await assert.rejects(ref.set({ title: "again" }, { ifVersion: 0 }), conflict, `${name}: set ifVersion 0`);
      let s = await eventually(() => ref.get(), (s) => s.exists);
      assert.deepEqual(s.data(), { title: "Jazz", n: 1, at: "x" }, name);
      assert.equal(s.get("title"), "Jazz");
      assert.ok(s.version > 0, name);

      await ref.update({ n: 2, at: undefined });
      s = await eventually(() => ref.get(), (s) => s.get("n") === 2);
      assert.deepEqual(s.data(), { title: "Jazz", n: 2 }, `${name}: update removes undefined`);

      await ref.set({ title: "Folk" });
      s = await eventually(() => ref.get(), (s) => s.get("title") === "Folk");
      assert.deepEqual(s.data(), { title: "Folk" }, `${name}: set replaces`);

      await ref.delete();
      s = await eventually(() => ref.get(), (s) => !s.exists);
      assert.equal(s.exists, false, name);
      assert.equal(s.data(), undefined);
      assert.equal(s.version, name === "firestore" ? 0 : s.version);
      await assert.rejects(db.doc(`${fresh()}/missing`).update({ n: 1 }), (e) => e instanceof FlyerbaseError && e.status === 404, `${name}: update missing`);
    }
  });

  test("queries: where, orderBy, limit and paging with nextCursor", async () => {
    for (const [name, db] of stores) {
      const coll = db.collection(fresh());
      const b = db.batch();
      for (let i = 0; i < 7; i++) b.set(coll.doc(`d${i}`), { n: i, tags: i % 2 === 0 ? ["even"] : ["odd"] });
      await b.commit();
      const q = coll.where("tags", "array-contains", "even").orderBy("n", "desc");
      const all = await eventually(() => q.get(), (s) => s.size === 4);
      assert.deepEqual(all.docs.map((d) => d.id), ["d6", "d4", "d2", "d0"], name);

      const pages: string[][] = [];
      let page = await coll.orderBy("n").limit(3).get();
      for (;;) {
        pages.push(page.docs.map((d) => d.id));
        if (!page.nextCursor) break;
        page = await coll.orderBy("n").limit(3).startAfter(page.nextCursor).get();
      }
      assert.deepEqual(pages.flat(), ["d0", "d1", "d2", "d3", "d4", "d5", "d6"], name);
      assert.deepEqual(pages[0], ["d0", "d1", "d2"], name);

      const inq = await coll.where("n", "in", [1, 5]).get();
      assert.deepEqual(inq.docs.map((d) => d.id).sort(), ["d1", "d5"], name);
    }
  });

  test("collection group queries", async () => {
    for (const [name, db] of stores) {
      const group = `grp${++run}`;
      await db.doc(`posts/r${run}a/${group}/x`).set({ n: 2 });
      await db.doc(`posts/r${run}b/${group}/y`).set({ n: 1 });
      await db.doc(`posts/r${run}a/other/z`).set({ n: 0 });
      const s = await eventually(() => db.collectionGroup(group).orderBy("n").get(), (s) => s.size === 2);
      assert.deepEqual(s.docs.map((d) => d.path), [`posts/r${run}b/${group}/y`, `posts/r${run}a/${group}/x`], name);
    }
  });

  test("a batch with a losing create commits nothing", async () => {
    for (const [name, db] of stores) {
      const coll = db.collection(fresh());
      await coll.doc("taken").set({ n: 1 });
      await eventually(() => coll.doc("taken").get(), (s) => s.exists);
      const b = db.batch().set(coll.doc("x"), { n: 2 }).create(coll.doc("taken"), { n: 3 });
      await assert.rejects(b.commit(), conflict, name);
      assert.equal((await coll.doc("x").get()).exists, false, name);
      assert.equal((await coll.doc("taken").get()).get("n"), 1, name);
    }
  });

  test("transactions: concurrent increments all land", async () => {
    for (const [name, db] of stores) {
      const ref = db.doc(`${fresh()}/counter`);
      await ref.set({ n: 0 });
      await eventually(() => ref.get(), (s) => s.exists);
      await Promise.all(
        Array.from({ length: 5 }, () =>
          db.runTransaction(async (tx) => {
            const s = await tx.get(ref);
            tx.update(ref, { n: (s.get("n") as number) + 1 });
          }),
        ),
      );
      const s = await eventually(() => ref.get(), (s) => s.get("n") === 5);
      assert.equal(s.get("n"), 5, name);
    }
  });

  test("listeners: a document and a query", async () => {
    for (const [name, db] of stores) {
      const coll = db.collection(fresh());
      const docs: DocSnap[] = [];
      const queries: QuerySnap[] = [];
      const ref = coll.doc("l1");
      const u1 = ref.onSnapshot((s) => docs.push(s));
      const u2 = coll.orderBy("n").onSnapshot((s) => queries.push(s));
      try {
        await eventually(async () => docs.length + queries.length, (n) => n >= 2);
        await ref.set({ n: 1 });
        await coll.doc("l2").set({ n: 2 });
        await eventually(async () => queries.at(-1)?.size ?? 0, (n) => n === 2);
        await eventually(async () => docs.at(-1)?.get("n"), (n) => n === 1);
        assert.equal(docs[0].exists, false, `${name}: first doc snapshot is the missing doc`);
        assert.equal(docs.at(-1)?.get("n"), 1, name);
        assert.deepEqual(queries.at(-1)?.docs.map((d) => d.id), ["l1", "l2"], name);
        assert.ok(queries.slice(1).some((q) => q.changes.some((c) => c.type === "added" && c.doc.id === "l2")), name);
      } finally {
        u1();
        u2();
      }
    }
  });
});

describe("Firestore values read as Flyerbase JSON", { skip }, () => {
  test("Timestamp, GeoPoint, reference, Bytes, nested", async () => {
    const app = initializeApp({ projectId: `demo-types-${process.pid}` }, `types${process.pid}`);
    const fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    try {
      await setDoc(fsDoc(fs, "posts/t1"), {
        at: new Timestamp(1766000000, 123456000),
        where: new GeoPoint(51.5, -0.12),
        author: fsDoc(fs, "users/u1"),
        raw: Bytes.fromUint8Array(new Uint8Array([1, 2, 3])),
        nested: { list: [new Timestamp(0, 0), null] },
      });
      const s = await firestoreAdapter(fs).doc("posts/t1").get();
      assert.deepEqual(s.data(), {
        at: "2025-12-17T19:33:20.123456000Z",
        where: { latitude: 51.5, longitude: -0.12 },
        author: "users/u1",
        raw: "AQID",
        nested: { list: ["1970-01-01T00:00:00.000000000Z", null] },
      });
    } finally {
      await terminate(fs);
      await deleteApp(app);
    }
  });
});

describe("seam", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let flyerbase: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-seam-${process.pid}` }, `seam${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    flyerbase = new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) });
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  test("flags route each slice; a flag change applies to the next store()", async () => {
    const flags = new Map<string, boolean>();
    const firestore = firestoreAdapter(fs);
    const s = seam({ flyerbase, firestore, flag: (k) => flags.get(k) ?? false });
    assert.equal(s.store("posts"), firestore);
    assert.deepEqual(s.route("posts"), { read: "firestore", write: "firestore" });

    // Stage 5: reads flipped, writes still to Firestore.
    flags.set("fb.posts.read", true);
    assert.deepEqual(s.route("posts"), { read: "flyerbase", write: "firestore" });
    const split = s.store("posts");
    await flyerbase.doc("posts/seam1").set({ title: "in flyerbase" });
    await split.doc("posts/seam2").set({ title: "to firestore" });
    assert.equal((await getDoc(fsDoc(fs, "posts/seam2"))).data()?.title, "to firestore");
    assert.equal((await eventually(() => split.doc("posts/seam1").get(), (d) => d.exists)).get("title"), "in flyerbase");
    assert.equal((await split.doc("posts/seam2").get()).exists, false, "reads come from Flyerbase");

    // A batch and a transaction go where writes go, with refs from the split store.
    await split.batch().set(split.collection("posts").doc("seam3"), { n: 1 }).commit();
    await split.runTransaction(async (tx) => {
      const d = await tx.get(split.doc("posts/seam3"));
      tx.update(split.doc("posts/seam3"), { n: (d.get("n") as number) + 1 });
    });
    assert.equal((await getDoc(fsDoc(fs, "posts/seam3"))).data()?.n, 2);

    // Stage 6: both flipped, the store is the Flyerbase client itself.
    flags.set("fb.posts.write", true);
    assert.equal(s.store("posts"), flyerbase);
    assert.deepEqual(s.route("other"), { read: "firestore", write: "firestore" });
  });
});
