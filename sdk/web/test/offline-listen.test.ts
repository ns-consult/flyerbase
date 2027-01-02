// Listeners of a client with a cache, while the server can't be reached: they
// show what was seen last and this client's own writes, and go on from there.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { IDBFactory } from "fake-indexeddb";
import { Flyerbase, increment, indexedDBCache, memoryCache, type Cache, type DocumentSnapshot, type QuerySnapshot } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const until = async (what: string, check: () => boolean, saw: () => unknown = () => "") => {
  for (let i = 0; i < 400 && !check(); i++) await new Promise((r) => setTimeout(r, 25));
  assert.ok(check(), `timed out: ${what} ${JSON.stringify(saw())}`);
};

describe("listeners without a network", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  before(async () => {
    emu = await startEmulator({ anyFields: true });
  });
  after(() => emu?.stop());

  /** A page of the app: its own client, and a network that can go away. */
  const page = (cache: Cache | undefined, online: boolean) => {
    const net = { online };
    const db = new Flyerbase({
      url: emu.url,
      token: token("u1", { kind: "workload", roles: ["test"] }),
      cache,
      offlineWrites: cache !== undefined,
      fetch: ((...a: Parameters<typeof fetch>) => (net.online ? fetch(...a) : Promise.reject(new TypeError("offline")))) as typeof fetch,
    });
    return { db, net };
  };
  const show = (s: QuerySnapshot) => s.docs.map((d) => `${d.id.split("-")[0]}${String(d.get("n"))}${d.hasPendingWrites ? "*" : ""}`).join(" ") + (s.fromCache ? " (cache)" : "");

  for (const [name, make] of [
    ["memoryCache", memoryCache],
    ["indexedDBCache", () => indexedDBCache("l", new IDBFactory())],
  ] as [string, () => Cache][]) {
    test(`${name}: a page that opens offline shows the list, its own writes in it, and then the server's`, async () => {
      const coll = "table";
      const g = name; // the two runs share the collection
      const id = (k: string) => `${k}-${g}-`;
      const cache = make();
      const first = page(cache, true);
      const c = first.db.collection(coll);
      for (const [n, k] of ["a", "b", "c"].entries()) await c.doc(id(k)).set({ g, n: n * 10 });
      const q = (db: Flyerbase) => db.collection(coll).where("g", "==", g).where("n", "<", 100).orderBy("n").limitToLast(3);
      let seen = "";
      const stop1 = q(first.db).onSnapshot((s) => (seen = show(s)));
      await until("the first page's list", () => seen === "a0 b10 c20");
      // Let the cache have it. Then writes that only the next page sends.
      await new Promise((r) => setTimeout(r, 100));
      stop1();
      first.net.online = false;
      void first.db.doc(`${coll}/${id("b")}`).update({ n: increment(15) }).catch(() => undefined);
      void first.db.doc(`${coll}/${id("d")}`).set({ g, n: 5 }).catch(() => undefined);
      void first.db.doc(`${coll}/${id("x")}`).set({ g, n: 500 }).catch(() => undefined);
      await new Promise((r) => setTimeout(r, 100));

      const second = page(cache, false);
      const lists: string[] = [];
      const docs: string[] = [];
      const wrong: string[] = [];
      const list: string[] = [];
      const stops = [
        q(second.db).onSnapshot((s) => {
          lists.push(show(s));
          for (const ch of s.changes) {
            if (ch.oldIndex >= 0) list.splice(ch.oldIndex, 1);
            if (ch.newIndex >= 0) list.splice(ch.newIndex, 0, ch.doc.id);
          }
          if (list.join() !== s.docs.map((d) => d.id).join()) wrong.push(list.join());
        }),
        second.db.doc(`${coll}/${id("b")}`).onSnapshot((d: DocumentSnapshot) => docs.push(`${String(d.get("n"))}${d.hasPendingWrites ? "*" : ""}${d.fromCache ? " (cache)" : ""}`)),
      ];
      const last = (l: string[]) => l[l.length - 1];
      try {
        await until("the list offline", () => lists.length > 0 && docs.length > 0);
        assert.deepEqual(lists, ["d5* c20 b25* (cache)"]);
        assert.deepEqual(docs, ["25* (cache)"]);
        assert.equal(show(await q(second.db).get()), lists[0], "get() has the same");
        // One more, counted once: it is shown before it is in the queue, and after.
        void second.db.doc(`${coll}/${id("b")}`).update({ n: increment(1) }).catch(() => undefined);
        void second.db.doc(`${coll}/${id("c")}`).update({ n: increment(7) }).catch(() => undefined);
        await until("writes offline", () => last(lists) === "d5* b26* c27* (cache)");
        assert.equal(last(docs), "26* (cache)");
        await new Promise((r) => setTimeout(r, 200));
        assert.equal(last(lists), "d5* b26* c27* (cache)");
        second.net.online = true;
        await second.db.flushPendingWrites();
        const s = await second.db.collection(coll).where("g", "==", g).orderBy("n").get({ consistency: "strong" });
        assert.equal(show(s), "a0 d5 b26 c27 x500");
        // Somebody else's change takes b out and a comes back in.
        await page(undefined, true).db.doc(`${coll}/${id("b")}`).update({ n: 200 });
        await until("the server's list", () => last(lists) === "a0 d5 c27" && last(docs) === "200", () => [lists, docs]);
        assert.deepEqual(wrong, []);
      } finally {
        for (const stop of stops) stop();
      }
    });
  }

  test("with metadata changes, the server's answer is told even when it is the same", async () => {
    const cache = memoryCache();
    const first = page(cache, true);
    await first.db.doc("table/same").set({ n: 1 });
    await first.db.collection("table").where("n", "==", 1).get({ consistency: "strong" });
    const second = page(cache, false);
    const seen: boolean[] = [];
    const quiet: boolean[] = [];
    const docs: boolean[] = [];
    const q = second.db.collection("table").where("n", "==", 1);
    const stops = [
      q.onSnapshot((s) => seen.push(s.fromCache), undefined, { includeMetadataChanges: true }),
      q.onSnapshot((s) => quiet.push(s.fromCache)),
      second.db.doc("table/same").onSnapshot((d) => docs.push(d.fromCache), undefined, { includeMetadataChanges: true }),
    ];
    try {
      await until("the cache's", () => seen.length === 1 && quiet.length === 1 && docs.length === 1);
      second.net.online = true;
      await until("the server's", () => seen.length === 2 && docs.length === 2);
      assert.deepEqual([seen, quiet, docs], [[true, false], [true], [true, false]]);
    } finally {
      for (const stop of stops) stop();
    }
  });

  test("nothing is made up: what the cache never had, or a strong listener, waits for the server", async () => {
    const cache = memoryCache();
    await page(cache, true).db.doc("table/known").set({ n: 3 });
    const { db, net } = page(cache, false);
    const seen: string[] = [];
    const stops = [
      db.collection("table").where("n", "==", 3).onSnapshot((s) => seen.push(`list ${s.fromCache}`)),
      db.doc("table/unknown").onSnapshot((d) => seen.push(`unknown ${d.fromCache}`)),
      db.doc("table/known").onSnapshot((d) => seen.push(`strong ${d.fromCache}`), undefined, { consistency: "strong" }),
      page(undefined, false).db.doc("table/known").onSnapshot(() => seen.push("no cache")),
    ];
    try {
      await new Promise((r) => setTimeout(r, 400));
      assert.deepEqual(seen, []);
      net.online = true;
      await until("the server's", () => seen.length === 3);
      assert.deepEqual(seen.sort(), ["list false", "strong false", "unknown false"]);
    } finally {
      for (const stop of stops) stop();
    }
  });
});
