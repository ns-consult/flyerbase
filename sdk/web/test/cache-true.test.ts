// The cache has what the documents are, not what a list or a partial write let
// it guess: a document that left a list isn't a deleted one, and an update
// doesn't make the rest of a document new.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, increment, memoryCache, type Cache } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

describe("what the cache says of a document", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  before(async () => {
    emu = await startEmulator({ anyFields: true });
  });
  after(() => emu?.stop());

  const client = (cache?: Cache) => {
    const net = { online: true, reads: [] as string[] };
    const db = new Flyerbase({
      url: emu.url,
      token: token("u1", { kind: "workload", roles: ["test"] }),
      cache,
      offlineWrites: cache !== undefined,
      fetch: ((url: string, init?: RequestInit) => {
        if (!net.online) return Promise.reject(new TypeError("offline"));
        if ((init?.method ?? "GET") === "GET" && url.includes("/v1/documents/")) net.reads.push(new URL(url).pathname.split("/").pop()!);
        return fetch(url, init);
      }) as typeof fetch,
    });
    return { db, net };
  };
  const other = () => client().db;
  const eventually = async (what: string, check: () => unknown) => {
    for (let i = 0; i < 400; i++) {
      if (await check()) return;
      await new Promise((r) => setTimeout(r, 25));
    }
    assert.fail(`timed out: ${what}`);
  };
  const cached = (db: Flyerbase, path: string) => db.doc(path).get({ source: "cache" });

  test("a document that leaves a list is still there, and can be changed offline", async () => {
    const { db, net } = client(memoryCache());
    const open = db.collection("table").where("list", "==", "tasks").where("done", "==", false).orderBy("n");
    for (const n of [1, 2, 3, 4]) await other().doc(`table/t${n}`).set({ list: "tasks", done: false, n });
    let seen = "";
    const stop = open.onSnapshot((s) => (seen = s.docs.map((d) => d.id).join()));
    await eventually("the list", () => seen === "t1,t2,t3,t4");
    await db.doc("table/t1").update({ done: true });
    await other().doc("table/t2").update({ done: true, by: "somebody" });
    await other().doc("table/t3").delete();
    await eventually("the shorter list", () => seen === "t4");
    await eventually("t2 in the cache", async () => (await cached(db, "table/t2")).get("by") === "somebody");
    await eventually("t3 in the cache", async () => !(await cached(db, "table/t3")).exists);
    assert.deepEqual((await cached(db, "table/t1")).data(), { list: "tasks", done: true, n: 1 });
    net.online = false;
    const sent = db.doc("table/t2").update({ done: false });
    await eventually("the write in the cache", async () => (await cached(db, "table/t2")).get("done") === false);
    net.online = true;
    await db.flushPendingWrites();
    await sent;
    await eventually("the list with t2 again", () => seen === "t2,t4");
    stop();
  });

  test("one that new ones push out of a full list isn't read again", async () => {
    const { db, net } = client(memoryCache());
    const add = (n: number) => other().doc(`table/m${n}`).set({ list: "chat", n });
    for (const n of [1, 2, 3]) await add(n);
    let seen = "";
    const stop = db.collection("table").where("list", "==", "chat").orderBy("n").limitToLast(3).onSnapshot((s) => (seen = s.docs.map((d) => d.id).join()));
    await eventually("the list", () => seen === "m1,m2,m3");
    for (const n of [4, 5, 6]) await add(n);
    await eventually("the newest", () => seen === "m4,m5,m6");
    await new Promise((r) => setTimeout(r, 100));
    assert.deepEqual(net.reads, []);
    assert.deepEqual((await cached(db, "table/m1")).data(), { list: "chat", n: 1 });
    // The last of a full list leaves by itself, and another takes its place.
    await other().doc("table/m4").update({ list: "archive" });
    await eventually("the one before", () => seen === "m3,m5,m6");
    await eventually("m4 in the cache", async () => (await cached(db, "table/m4")).get("list") === "archive");
    assert.deepEqual(net.reads, ["m4"]);
    stop();
  });

  test("an update brings what others wrote before it, if no listener does", async () => {
    const { db, net } = client(memoryCache());
    await db.doc("table/u").set({ a: 1, b: 1 });
    await other().doc("table/u").update({ b: 2 });
    await db.doc("table/u").update({ a: 5 });
    await eventually("the other's change", async () => (await cached(db, "table/u")).get("b") === 2);
    assert.deepEqual((await cached(db, "table/u")).data(), { a: 5, b: 2 });
    assert.deepEqual(net.reads, ["u"]);
    // With a precondition the rest is known to be right, and with set() there is no rest.
    const { version } = await cached(db, "table/u");
    await db.doc("table/u").update({ a: 6 }, { ifVersion: version });
    await db.doc("table/u").set({ a: 7 });
    const stop = db.doc("table/u").onSnapshot(() => undefined);
    await db.doc("table/u").update({ a: 8 });
    await new Promise((r) => setTimeout(r, 200));
    assert.deepEqual(net.reads, ["u"]);
    stop();
  });

  test("a batch and a transaction go into the cache, and what follows them offline is sent", async () => {
    const { db, net } = client(memoryCache());
    const doc = (id: string) => db.doc(`table/b-${id}`);
    for (const id of ["changed", "gone", "read"]) await doc(id).set({ a: 1, n: 1 });
    await other().doc("table/b-changed").update({ b: 2 });
    await other().doc("table/b-read").update({ b: 2 });
    await db.batch().update(doc("changed"), { a: 2, n: increment(4) }).delete(doc("gone")).set(doc("new"), { a: 1 }).commit();
    await db.runTransaction(async (tx) => {
      const s = await tx.get(doc("read"));
      tx.update(doc("read"), { a: (s.get("a") as number) + 1 });
    });
    const data = async (id: string) => (await cached(db, `table/b-${id}`)).data();
    await eventually("the other's change", async () => (await cached(db, "table/b-changed")).get("b") === 2);
    assert.deepEqual(await data("changed"), { a: 2, b: 2, n: 5 });
    assert.deepEqual(await data("read"), { a: 2, b: 2, n: 1 });
    assert.deepEqual(await data("new"), { a: 1 });
    assert.equal(await data("gone"), undefined);
    // The transaction's own read, and the update whose base wasn't known.
    assert.deepEqual(net.reads.sort(), ["b-changed", "b-read"]);
    net.online = false;
    const sent = Promise.all([doc("changed").update({ a: 3 }), doc("read").update({ a: 3 }), doc("new").update({ a: 3 })]);
    await eventually("the writes in the cache", async () => (await data("new"))?.a === 3);
    net.online = true;
    await db.flushPendingWrites();
    await sent;
  });

  test("a large batch reads again a few at a time", async () => {
    const { db, net } = client(memoryCache());
    const all = Array.from({ length: 30 }, (_, i) => db.doc(`table/l${i}`));
    const first = db.batch();
    for (const d of all) first.set(d, { a: 1 });
    await first.commit();
    assert.deepEqual(net.reads, []);
    const second = db.batch();
    for (const d of all) second.update(d, { a: 2 });
    await second.commit();
    assert.ok(net.reads.length <= 4, `${net.reads.length} at once`);
    await eventually("all of them", () => net.reads.length === 30);
  });
});
