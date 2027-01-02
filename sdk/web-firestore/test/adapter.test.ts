// The same scenarios against Flyerbase and against Firestore through the
// adapter: both stores must answer alike, which is what lets the seam flip.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import {
  Bytes as FsBytes,
  GeoPoint as FsGeoPoint,
  Timestamp as FsTimestamp,
  connectFirestoreEmulator,
  doc as fsDoc,
  getDoc,
  getFirestore,
  deleteField as fsDeleteField,
  increment as fsIncrement,
  serverTimestamp as fsServerTimestamp,
  setDoc,
  terminate,
  vector,
  type Firestore,
} from "firebase/firestore";
import { Bytes, Flyerbase, FlyerbaseError, GeoPoint, Timestamp, arrayRemove, arrayUnion, deleteField, increment, serverTimestamp } from "@flyerbase/web";
import { firestoreAdapter, isDocRef, seam, type Data, type DataStore, type DocRef, type DocSnap, type QuerySnap } from "../src/index.js";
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

describe("values other than plain JSON are the same from either store", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let stores: [string, DataStore][];

  before(async () => {
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-types-${process.pid}` }, `types${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    stores = [
      ["flyerbase", new Flyerbase({ url: emu.url, token: token({ sub: "types-test", kind: "workload", roles: ["test"] }) })],
      ["firestore", firestoreAdapter(fs)],
    ];
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  const at = new Timestamp(1766000000, 123456000);
  const bytes = new Uint8Array([1, 2, 3]);
  const check = (name: string, d: Data | undefined) => {
    assert.ok(d, name);
    assert.ok(d.at instanceof Timestamp && d.at.isEqual(at), `${name}: at`);
    assert.ok(d.where instanceof GeoPoint && d.where.isEqual(new GeoPoint(51.5, -0.12)), `${name}: where`);
    assert.ok(d.raw instanceof Bytes && d.raw.isEqual(Bytes.fromUint8Array(bytes)), `${name}: raw`);
    assert.ok(isDocRef(d.author), `${name}: author`);
    assert.equal(d.author.path, "table/u1", name);
    assert.equal(d.author.id, "u1", name);
    const list = (d.nested as { list: unknown[] }).list;
    assert.ok(list[0] instanceof Timestamp && list[0].toMillis() === 0, `${name}: in a list`);
    assert.equal(list[1], null, name);
    assert.deepEqual(d.near, { __type__: "__vector__", value: [1, 2.5] }, `${name}: near`);
  };

  // Both SDKs' classes, in both stores: an app that moves over has some of each.
  const kinds: [string, (db: DataStore) => Data][] = [
    ["the web SDK's", (db) => ({ at, where: new GeoPoint(51.5, -0.12), author: db.doc("table/u1"), raw: Bytes.fromUint8Array(bytes), nested: { list: [new Timestamp(0, 0), null] }, near: { __type__: "__vector__", value: [1, 2.5] } })],
    ["Firebase's", () => ({ at: new FsTimestamp(1766000000, 123456000), where: new FsGeoPoint(51.5, -0.12), author: fsDoc(fs, "table/u1"), raw: FsBytes.fromUint8Array(bytes), nested: { list: [new FsTimestamp(0, 0), null] }, near: vector([1, 2.5]) })],
    ["the other store's", (db) => ({ at, where: new GeoPoint(51.5, -0.12), author: stores.find(([, s]) => s !== db)![1].doc("table/u1"), raw: bytes, nested: { list: [new Date(0), null] }, near: vector([1, 2.5]) })],
  ];
  for (const [k, [whose, data]] of kinds.entries()) {
    test(`${whose} values are written, read, heard and filtered with`, async () => {
      for (const [name, db] of stores) {
        const coll = db.collection(`table/t${k}/items`);
        const d = data(db);
        await coll.doc("a").set(d);
        check(name, (await eventually(() => coll.doc("a").get(), (s) => s.exists)).data());
        const heard = await new Promise<Data | undefined>((resolve, reject) => {
          const stop = coll.doc("a").onSnapshot((s) => { if (s.exists) { resolve(s.data()); queueMicrotask(() => stop()); } }, reject);
        });
        check(`${name}, heard`, heard);

        // What was read can be written again as it is.
        await coll.doc("b").create(heard!);
        check(`${name}, again`, (await eventually(() => coll.doc("b").get(), (s) => s.exists)).data());
        await coll.doc("b").update({ "nested.list": [d.at], at: new Date(0) });
        const b = (await eventually(() => coll.doc("b").get(), (s) => (s.get("at") as Timestamp).toMillis() === 0)).data()!;
        assert.ok(((b.nested as { list: unknown[] }).list[0] as Timestamp).isEqual(at), `${name}: updated in a map`);

        const found = async (q: { get(): Promise<QuerySnap> }) => (await q.get()).docs.map((x) => x.id);
        await eventually(() => found(coll.where("at", "==", d.at)), (ids) => ids.join() === "a");
        assert.deepEqual(await found(coll.where("at", ">", new Date(1))), ["a"], `${name}: later`);
        assert.deepEqual(await found(coll.where("author", "==", d.author)), ["a", "b"], `${name}: by reference`);
        assert.deepEqual(await found(coll.where({ or: [{ field: "at", op: "in", value: [d.at] }, { field: "at", op: "==", value: new Timestamp(0, 0) }] })), ["a", "b"], `${name}: or`);
      }
    });
  }

  test("merges, counters, lists and server times leave the same document", async () => {
    // Each write on a document that has these fields, and on one that isn't there.
    const before = { n: 1, tags: ["a", at], at, m: { keep: 1, n: 2, old: "x" }, "odd.name": 1 };
    const writes: [string, (db: DataStore, ref: DocRef) => Promise<unknown>, boolean?][] = [
      ["merge", (_, r) => r.set({ m: { new: at, deep: { er: 1 } }, tags: ["b"] }, { merge: true })],
      ["merge with an empty map", (_, r) => r.set({ m: {} }, { merge: true })],
      ["merge with nothing", (_, r) => r.set({}, { merge: true })],
      ["merge of field values", (_, r) => r.set({ n: increment(2), m: { n: increment(0.5), old: deleteField(), t: serverTimestamp() }, tags: arrayUnion("a", "z", new GeoPoint(1, 2)) }, { merge: true })],
      ["merge that only counts in a map", (_, r) => r.set({ m: { n: increment(1) } }, { merge: true })],
      ["named fields", (_, r) => r.set({ n: 7, m: { n: 3, z: 1 }, tags: ["no"], "odd.name": 2 }, { mergeFields: ["n", "m.n", "`odd.name`"] })],
      ["a named map, and a field in it", (_, r) => r.set({ m: { n: 3, deep: { at } }, n: 0 }, { mergeFields: ["m", "m.n", "m"] })],
      ["named field values", (_, r) => r.set({ n: increment(2), m: { t: serverTimestamp(), old: deleteField(), n: increment(1) } }, { mergeFields: ["m.t", "m.old"] })],
      ["a named map that counts", (_, r) => r.set({ m: { n: increment(4), at } }, { mergeFields: ["m"] })],
      ["no named field", (_, r) => r.set({ n: 9 }, { mergeFields: [] })],
      ["batch with named fields", (db, r) => db.batch().set(r, { n: 5, at: 1 }, { mergeFields: ["n"] }).commit()],
      ["transaction with named fields", (db, r) => db.runTransaction(async (tx) => { await tx.get(r); tx.set(r, { n: 5, at: 1 }, { mergeFields: ["n"] }); })],
      ["set", (_, r) => r.set({ n: increment(2), m: { t: serverTimestamp() }, tags: arrayUnion(at, { at }) })],
      ["update", (_, r) => r.update({ n: increment(-3), "m.n": increment(1), "m.old": deleteField(), "`odd.name`": increment(1), tags: arrayRemove(at, "q"), "m.list": arrayUnion(1, 1, 2) }), true],
      ["update that replaces a map", (_, r) => r.update({ m: { n: increment(5), x: 1 } }), true],
      ["increment of a text", (_, r) => r.update({ "m.old": increment(2), at: arrayUnion("x") }), true],
      ["batch with an update", (db, r) => db.batch().update(r, { "m.keep": increment(1), "`odd.name`": undefined }).commit(), true],
      ["batch", (db, r) => db.batch().set(r, { n: increment(1), m: { at: serverTimestamp() } }, { merge: true }).commit()],
      ["transaction", (db, r) => db.runTransaction(async (tx) => { await tx.get(r); tx.set(r, { tags: arrayUnion({ at, by: db.doc("table/u1") }) }, { merge: true }); })],
    ];
    /** Server times as how far they are from now, references as paths. */
    const plain = (v: unknown): unknown =>
      v instanceof Timestamp ? (Math.abs(v.toMillis() - Date.now()) < 60_000 ? "now" : `time ${v.toMillis()}`)
        : v instanceof GeoPoint ? `place ${v.latitude} ${v.longitude}`
          : isDocRef(v) ? `ref ${v.path}`
            : Array.isArray(v) ? v.map(plain)
              : v !== null && typeof v === "object" ? Object.fromEntries(Object.entries(v).map(([k, x]) => [k, plain(x)])) : v;
    for (const [i, [what, write, needsDoc]] of writes.entries()) {
      for (const there of needsDoc ? [true] : [true, false]) {
        const got: unknown[] = [];
        for (const [, db] of stores) {
          const ref = db.doc(`table/fv${i}${there}`);
          if (there) await ref.set(before);
          await write(db, ref);
          // A transaction reads the newest state in both.
          got.push(plain(await db.runTransaction(async (tx) => (await tx.get(ref)).data())));
        }
        assert.ok(got[1], what);
        assert.deepEqual(got[0], got[1], `${what}, ${there ? "on a document" : "on none"}`);
      }
    }
  });

  test("mergeFields that names what the data doesn't have is refused", async () => {
    for (const [name, db] of stores) {
      const r = db.doc("table/named");
      for (const f of ["x", "n.x", "m.x"]) await assert.rejects(async () => r.set({ n: 1, m: {} }, { mergeFields: [f] }), /mergeFields names .*doesn't have/, `${name}: ${f}`);
      await assert.rejects(async () => r.set({ m: { n: increment(1) } }, { mergeFields: ["m.n"] }), /mergeFields names m.n, an increment/, name);
    }
  });

  test("Firebase's own increment() and the like in a write to Flyerbase say which to take", async () => {
    const [[, flyerbase]] = stores;
    await assert.rejects(async () => flyerbase.doc("table/fs").update({ n: fsIncrement(1) }), /take increment\(\) of @flyerbase\/web/);
    for (const [, db] of stores) await assert.rejects(async () => db.doc("table/fs").set({ n: { m: deleteField() } }), /deleteField/);
  });

  test("what data() gives may be changed", async () => {
    for (const [name, db] of stores) {
      const ref = db.doc("table/change");
      await ref.set({ m: { list: [at] } });
      const s = await eventually(() => ref.get(), (s) => s.exists);
      (s.data()!.m as { list: unknown[] }).list.push(1);
      assert.equal((s.data()!.m as { list: unknown[] }).list.length, 1, name);
    }
  });

  test("Firebase's serverTimestamp() and deleteField() go to either", async () => {
    for (const [name, db] of stores) {
      const ref = db.doc("table/now");
      await ref.set({ m: { at: fsServerTimestamp(), x: 1 } });
      await ref.update({ "m.x": fsDeleteField() });
      const d = await eventually(() => ref.get(), (s) => s.exists && s.get("m.x") === undefined);
      assert.deepEqual(Object.keys(d.get("m") as object), ["at"], name);
      assert.ok(Math.abs((d.get("m.at") as Timestamp).toMillis() - Date.now()) < 60_000, name);
    }
  });

  test("fromFirestore and toFirestore can map differently", async () => {
    const texts = firestoreAdapter(fs, {
      fromFirestore: (_, d) => ({ at: (d.at as FsTimestamp).toDate().toISOString() }),
      toFirestore: (_, d) => ({ at: FsTimestamp.fromDate(new Date(d.at as string)) }),
    });
    await texts.doc("table/texts").set({ at: "2026-01-02T03:04:05.000Z" });
    assert.deepEqual((await texts.doc("table/texts").get()).data(), { at: "2026-01-02T03:04:05.000Z" });
    assert.ok((await stores[1][1].doc("table/texts").get()).get("at") instanceof Timestamp);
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
