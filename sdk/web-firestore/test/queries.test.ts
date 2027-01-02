// Many shapes of query, and a list that is listened to, on the same documents
// in both stores: an app that a flag moves from one to the other has to get
// the same documents in the same order.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import { connectFirestoreEmulator, getFirestore, setLogLevel, terminate, type Firestore } from "firebase/firestore";
import { Flyerbase, Timestamp, GeoPoint, Bytes, and, filter, or } from "@flyerbase/web";
import { firestoreAdapter, type CollRef, type DataStore, type QueryRef, type QuerySnap } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

describe("queries and listeners find the same in either store", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let stores: [string, DataStore][];
  before(async () => {
    setLogLevel("silent");
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-q-${process.pid}` }, `q${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    stores = [
      ["flyerbase", new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) })],
      ["firestore", firestoreAdapter(fs)],
    ];
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  const t = (s: number, n = 0) => new Timestamp(s, n);
  const data = (db: DataStore): Record<string, Record<string, unknown>> => ({
    a: { n: 1, v: 1, tag: "x", tags: ["x", "y"], at: t(100), m: { k: 1 } },
    b: { n: 2, v: "1", tag: "y", tags: ["y"], at: t(200), m: { k: 2 } },
    c: { n: 3, v: null, tag: "x", tags: [], at: t(100, 5000), m: { k: null } },
    d: { n: 4, v: true, tag: "z", at: t(300), m: {} },
    e: { n: 5, v: t(50), tags: [t(100)], m: { k: "s" } },
    f: { n: 6, v: new GeoPoint(1, 2), tag: null },
    g: { n: 7, v: Bytes.fromUint8Array(new Uint8Array([1, 2])), tag: "é" },
    h: { n: 8, v: [1, 2], tag: "x", at: "1970-01-01T00:01:40Z" },
    i: { n: 9, v: { z: 1 }, tag: "X" },
    j: { n: 2.5, v: 1.5, tag: "" },
    k: { n: -1, v: false, tag: "xx" },
    l: { v: db.doc("table/a"), tag: "😀" },
    m: { n: 1, v: 0, tag: "\uffee" },
  });
  const shapes: Record<string, (c: CollRef, db: DataStore) => QueryRef> = {
    all: (c) => c,
    "order tag": (c) => c.orderBy("tag"),
    "order m.k": (c) => c.orderBy("m.k"),
    "order two": (c) => c.orderBy("tag").orderBy("n", "desc"),
    "v == null": (c) => c.where("v", "==", null),
    "v not-in null": (c) => c.where("v", "not-in", [1, null]),
    "v == time": (c) => c.where("v", "==", t(50)),
    "v == geo": (c) => c.where("v", "==", new GeoPoint(1, 2)),
    "v == bytes": (c) => c.where("v", "==", Bytes.fromUint8Array(new Uint8Array([1, 2]))),
    "v == ref": (c, db) => c.where("v", "==", db.doc("table/a")),
    "v == list": (c) => c.where("v", "==", [1, 2]),
    "v == map": (c) => c.where("v", "==", { z: 1 }),
    "v == NaN": (c) => c.where("v", "==", NaN),
    "at == date": (c) => c.where("at", "==", new Date(100_000)),
    "tags ac": (c) => c.where("tags", "array-contains", "y"),
    "tags ac time": (c) => c.where("tags", "array-contains", t(100)),
    "tags aca": (c) => c.where("tags", "array-contains-any", ["x", t(100)]),
    "n range": (c) => c.where("n", ">", 1).where("n", "<=", 5),
    "two ineq": (c) => c.where("n", ">", 1).where("tag", "<", "y"),
    "two ineq order": (c) => c.where("n", ">", 1).where("tag", "<", "y").orderBy("tag").orderBy("n", "desc"),
    "ineq order other desc": (c) => c.where("n", ">", 1).orderBy("tag", "desc"),
    "ineqs not by name": (c) => c.where("tag", ">", "").where("n", ">", 0).limit(4),
    or: (c) => c.where(or(filter("n", "==", 1), filter("tag", "==", "z"))),
    "or and": (c) => c.where(or(and(filter("n", ">", 2), filter("n", "<", 5)), filter("v", "==", 1))),
    "or + where": (c) => c.where("tag", "==", "x").where(or(filter("n", ">", 2), filter("v", "==", 1))),
    "name >=": (c) => c.where("__name__", ">=", "d"),
    "name in": (c) => c.where("__name__", "in", ["b", "a", "zz"]),
    "tag == empty": (c) => c.where("tag", "==", ""),
    "!= + order": (c) => c.where("tag", "!=", "x").orderBy("tag").orderBy("n"),
    "== + order same": (c) => c.where("tag", "==", "x").orderBy("tag"),
    "in + order": (c) => c.where("tag", "in", ["x", "y"]).orderBy("n"),
    limit1: (c) => c.orderBy("n").limit(3),
    "times only": (c) => c.where("n", "<=", 4).where("at", ">", t(100)),
    "times only, last first": (c) => c.where("n", "<", 5).where("at", "<=", t(200)).orderBy("at", "desc"),
    "!= on texts": (c) => c.where("tag", "!=", "x"),
    "not-in on texts": (c) => c.where("tag", "not-in", ["x", "y"]),
    "limit twice": (c) => c.limit(5).limit(2),
    "ineq order other": (c) => c.where("n", ">", 1).orderBy("tag"),
    "order weird": (c) => c.orderBy("`m`.k"),
  };
  const first = (q: QueryRef) =>
    new Promise<QuerySnap>((resolve, reject) => {
      const stop = q.onSnapshot((s) => {
        setTimeout(() => stop(), 0);
        resolve(s);
      }, reject);
    });
  const ids = (s: QuerySnap) => s.docs.map((d) => d.id).join("");

  test("get, pages of two, a listener and a count", async () => {
    const coll = `table/shapes${process.pid}/items`;
    for (const [, db] of stores) {
      const b = db.batch();
      const all = Object.entries(data(db));
      for (const [id, d] of all) b.set(db.doc(`${coll}/${id}`), d);
      await b.commit();
      await eventually(() => db.collection(coll).get(), (s) => s.size === all.length);
    }
    const limited = new Set(["limit twice", "ineqs not by name"]);
    for (const [name, shape] of Object.entries(shapes)) {
      const found: unknown[] = [];
      for (const [, db] of stores) {
        const q = shape(db.collection(coll), db);
        const got = ids(await q.get());
        let paged = "";
        for (let p = await q.limit(2).get(); ; p = await q.limit(2).startAfter(p.nextCursor).get()) {
          paged += ids(p);
          if (!p.nextCursor) break;
        }
        found.push({ got, listened: ids(await first(q)), count: await q.count(), paged: limited.has(name) ? "" : paged });
      }
      assert.deepEqual(found[0], found[1], name);
      if (name !== "v == NaN" && name !== "v not-in null") assert.notEqual((found[0] as { got: string }).got, "", `${name} finds something`);
    }
  });

  test("the last ones, and pages from a document, there and back", async () => {
    const coll = `table/window${process.pid}/items`;
    for (const [, db] of stores) {
      const b = db.batch();
      const all = Object.entries(data(db));
      for (const [id, d] of all) b.set(db.doc(`${coll}/${id}`), d);
      await b.commit();
      await eventually(() => db.collection(coll).get(), (s) => s.size === all.length);
    }
    const ordered: typeof shapes = {
      ...Object.fromEntries(Object.entries(shapes).filter(([name]) => !/limit|not by name|^v == N|not-in null/.test(name))),
      // Values that the two stores order alike, whole numbers and not, times, texts beyond ASCII.
      "n desc, name": (c) => c.orderBy("n", "desc"),
      "tag desc, n": (c) => c.orderBy("tag", "desc").orderBy("n"),
      "n, name desc": (c) => c.orderBy("n").orderBy("__name__", "desc"),
      "times desc": (c) => c.where("n", "<", 5).where("at", "<=", t(200)).orderBy("at", "desc").orderBy("n"),
    };
    for (const [name, shape] of Object.entries(ordered)) {
      const found: unknown[] = [];
      for (const [, db] of stores) {
        const q = shape(db.collection(coll), db);
        const all = await q.get();
        const byOrder = /order|desc|only, last/.test(name);
        const out: Record<string, string> = {};
        // Forward, each page from the last document of a listener's.
        let pages = "";
        for (let p = await first(q.limit(2)); p.size > 0; p = await first(q.limit(2).startAfter(p.docs.at(-1)!))) pages += ids(p) + " ";
        out.pages = pages;
        const mid = all.docs[Math.floor(all.size / 2)];
        out.from = ids(await q.startAt(mid).get());
        out.before = ids(await q.endBefore(mid).get());
        out.upTo = ids(await q.endAt(mid).get());
        out.upToListened = ids(await first(q.endAt(mid)));
        // Firebase's SDK can't count from or up to a document: "Cursor has too many values".
        if (db === stores[0][1]) assert.equal(await q.endAt(mid).count(), [...out.upTo].length, `${name}: counted`);
        assert.equal(out.before + out.from, ids(all), `${name}: both halves`);
        if (byOrder) {
          // Backward, as a chat goes up from its newest.
          let back = "";
          for (let p = await q.limitToLast(2).get(); p.size > 0; p = await q.endBefore(p.docs[0]).limitToLast(2).get()) {
            back = ids(p) + back;
            assert.equal(p.nextCursor, undefined, name);
          }
          assert.equal(back, ids(all), `${name}: backward`);
          out.last = ids(await first(q.limitToLast(3)));
          assert.equal(out.last, ids(all).slice(-3), `${name}: the last three`);
        }
        found.push(out);
      }
      assert.deepEqual(found[0], found[1], name);
    }
  });

  test("the last limit and the last cursor count, and what doesn't go together is refused", async () => {
    const coll = `table/rules${process.pid}/items`;
    for (const [name, db] of stores) {
      const c = db.collection(coll);
      for (const [n, id] of ["a", "b", "c", "d"].entries()) await c.doc(id).set({ n, ...(id === "d" && { extra: 1 }) });
      await eventually(() => c.get(), (s) => s.size === 4);
      const docs = (await c.get()).docs;
      const q = c.orderBy("n");
      assert.equal(ids(await q.limit(1).limitToLast(2).get()), "cd", name);
      assert.equal(ids(await q.limitToLast(2).limit(1).get()), "a", name);
      assert.equal(ids(await q.endAt(docs[0]).startAfter(docs[1]).get()), "cd", name);
      assert.equal(ids(await c.startAfter(docs[2]).orderBy("n").get()), "d", `${name}: the order after the cursor`);
      for (const bad of [
        () => c.limitToLast(2).get(),
        () => q.startAt(docs[0]).limitToLast(2).get(),
        () => q.endAt(docs[2]).limit(2).get(),
        () => c.orderBy("extra").startAt(docs[0]).get(),
      ]) await assert.rejects(async () => bad(), `${name}: ${bad}`);
      assert.throws(() => q.limitToLast(0), { status: 400 }, name);
    }
  });

  test("a chat's listener keeps the newest at the end", async () => {
    for (const [name, db] of stores) {
      const c = db.collection(`table/chat${process.pid}/items`);
      for (const [n, id] of ["a", "b", "c", "d"].entries()) await c.doc(id).set({ n });
      await eventually(() => c.get(), (s) => s.size === 4);
      let last = "";
      let wrong = "";
      const stop = c.orderBy("n").limitToLast(3).onSnapshot((s) => {
        last = ids(s);
        const ns = s.docs.map((d) => d.get("n") as number);
        if (ns.some((n, i) => i > 0 && n < ns[i - 1])) wrong += `${last} `;
      });
      const shows = (want: string) => eventually(async () => last, (l) => l === want);
      try {
        await shows("bcd");
        await c.doc("e").set({ n: 9 });
        await shows("cde");
        await c.doc("d").delete();
        await shows("bce");
        await c.doc("a").update({ n: 5 });
        await shows("cae");
      } finally {
        stop();
      }
      assert.equal(wrong, "", name);
    }
  });

  test("without a limit, or with a large one, no document is left out", async () => {
    const coll = `table/many${process.pid}/items`;
    for (const [name, db] of stores) {
      const c = db.collection(coll);
      for (let from = 0; from < 1100; from += 400) {
        const b = db.batch();
        for (let n = from; n < Math.min(from + 400, 1100); n++) b.set(c.doc(String(n).padStart(4, "0")), { n });
        await b.commit();
      }
      await eventually(() => c.count(), (n) => n === 1100);
      const all = await c.orderBy("n", "desc").get();
      assert.deepEqual(all.docs.map((d) => d.get("n")), Array.from({ length: 1100 }, (_, i) => 1099 - i), name);
      assert.equal(all.nextCursor, undefined, name);
      const large = await c.orderBy("n").limit(1050).get();
      assert.equal(large.size, 1050, name);
      assert.equal((await c.orderBy("n").startAfter(large.nextCursor!).get()).size, 50, name);
      assert.equal((await first(c)).size, 1100, name);
      assert.equal((await first(c.orderBy("n").limit(1050))).size, 1050, name);
    }
  });

  test("limit(0) and a filter on undefined are refused", () => {
    for (const [name, db] of stores) {
      const c = db.collection("table");
      assert.throws(() => c.limit(0), { status: 400 }, name);
      assert.throws(() => c.where("n", "==", undefined), { status: 400 }, name);
    }
  });

  test("a listener's changes, applied one by one, give its list", async () => {
    for (const [name, db] of stores) {
      const c = db.collection(`table/changes${process.pid}/items`);
      for (const [i, id] of ["a", "b", "c", "d"].entries()) await c.doc(id).set({ n: i * 10 });
      await eventually(() => c.get(), (s) => s.size === 4);
      const wrong: string[] = [];
      const list = new Set<string>();
      let last = "";
      const stop = c.orderBy("n").limit(3).onSnapshot((s) => {
        for (const ch of s.changes) {
          if (list.has(ch.doc.id) === (ch.type === "added")) wrong.push(`${ch.type} ${ch.doc.id} with ${[...list].join("")}`);
          if (ch.type === "removed") list.delete(ch.doc.id);
          else list.add(ch.doc.id);
        }
        last = ids(s);
        if ([...list].sort().join("") !== [...last].sort().join("")) wrong.push(`${[...list].join("")} for ${last}`);
      });
      const shows = (want: string) => eventually(async () => last, (l) => l === want);
      try {
        await shows("abc");
        await c.doc("b").update({ n: 25 });
        await shows("acb");
        await c.doc("a").delete();
        await shows("cbd");
        await c.doc("e").set({ n: -5 });
        await shows("ecb");
        await db.batch().set(c.doc("f"), { n: -6 }).delete(c.doc("e")).commit();
        await shows("fcb");
      } finally {
        stop();
      }
      assert.deepEqual(wrong, [], name);
      assert.equal(last, "fcb", name);
    }
  });
});
