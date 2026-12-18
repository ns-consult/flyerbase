import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { IDBFactory } from "fake-indexeddb";
import { applyUpdate, Flyerbase, FlyerbaseError, indexedDBCache, memoryCache, type Cache } from "../src/index.js";

/** A Data API in memory, with a switch to go offline. */
function fakeServer() {
  const docs = new Map<string, { data: Record<string, unknown>; version: number }>();
  let seq = 0;
  const state = { online: true, calls: 0 };
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    state.calls++;
    if (!state.online) throw new TypeError("fetch failed");
    const url = new URL(String(input));
    const method = init?.method ?? "GET";
    const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
    if (url.pathname === "/v1/query") {
      const q = JSON.parse(String(init?.body));
      const out = [...docs].filter(([p]) => p.startsWith(q.collection + "/")).sort(([a], [b]) => a.localeCompare(b));
      return json(200, { documents: out.map(([path, d]) => ({ path, ...d })), readAt: seq });
    }
    const path = decodeURIComponent(url.pathname.replace(/^\/v1\/documents\//, ""));
    const cur = docs.get(path);
    switch (method) {
      case "GET":
        return cur ? json(200, { path, ...cur }) : json(404, { error: "not found" });
      case "POST":
      case "PUT":
        docs.set(path, { data: JSON.parse(String(init?.body)), version: ++seq });
        break;
      case "PATCH": {
        if (!cur) return json(404, { error: "not found" });
        docs.set(path, { data: applyUpdate(cur.data, JSON.parse(String(init?.body))), version: ++seq });
        break;
      }
      case "DELETE":
        docs.delete(path);
        ++seq;
        break;
    }
    return json(200, { path, version: seq, eventId: "e", rulesetRevision: "r" });
  }) as typeof fetch;
  return { f, docs, state };
}

const caches: [string, () => Cache][] = [
  ["memory", () => memoryCache()],
  ["indexeddb", () => indexedDBCache(`t${Math.random()}`, new IDBFactory())],
];

for (const [name, make] of caches) {
  describe(`${name} cache`, () => {
    test("keeps the highest version of each document and query", async () => {
      const c = make();
      await c.putDocs([{ path: "a/1", data: { n: 2 }, version: 5 }]);
      await c.putDocs([{ path: "a/1", data: { n: 1 }, version: 3 }, { path: "a/2", version: 1 }]);
      assert.deepEqual(await c.getDoc("a/1"), { path: "a/1", data: { n: 2 }, version: 5 });
      assert.deepEqual(await c.getDoc("a/2"), { path: "a/2", version: 1 });
      assert.equal(await c.getDoc("a/3"), undefined);
      await c.putQuery("q", { paths: ["a/1"], readAt: 9 });
      await c.putQuery("q", { paths: [], readAt: 4 });
      assert.deepEqual(await c.getQuery("q"), { paths: ["a/1"], readAt: 9 });
      await c.clear();
      assert.equal(await c.getDoc("a/1"), undefined);
    });

    test("serves reads offline from what the client saw", async () => {
      const srv = fakeServer();
      const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: make() });
      const ref = db.doc("posts/p1");
      await ref.create({ title: "Hello", tags: { a: 1 } });
      await ref.update({ "tags.b": 2 });
      await db.doc("posts/p2").set({ title: "Two" });
      const online = await db.collection("posts").get();
      assert.equal(online.fromCache, false);
      assert.equal(online.size, 2);
      await db.doc("posts/p2").delete();

      srv.state.online = false;
      const snap = await ref.get();
      assert.equal(snap.fromCache, true);
      assert.deepEqual(snap.data(), { title: "Hello", tags: { a: 1, b: 2 } });
      assert.equal(snap.version, 2);
      const gone = await db.doc("posts/p2").get();
      assert.equal(gone.fromCache, true);
      assert.equal(gone.exists, false);
      // The query comes back with each document's latest state: p2 is gone.
      const q = await db.collection("posts").get();
      assert.equal(q.fromCache, true);
      assert.deepEqual(q.docs.map((d) => d.path), ["posts/p1"]);
      // Not seen before: the network error comes through.
      await assert.rejects(db.doc("posts/never").get(), TypeError);
      await assert.rejects(db.collection("other").get(), TypeError);
      // source server never falls back.
      await assert.rejects(ref.get({ source: "server" }), TypeError);
    });
  });
}

test("source cache reads without the network", async () => {
  const srv = fakeServer();
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: memoryCache() });
  await db.doc("posts/p1").set({ title: "Hi" });
  const before = srv.state.calls;
  assert.equal((await db.doc("posts/p1").get({ source: "cache" })).get("title"), "Hi");
  await assert.rejects(db.doc("posts/p9").get({ source: "cache" }), (e: FlyerbaseError) => e.status === 404);
  assert.equal(srv.state.calls, before);
  await assert.rejects(new Flyerbase({ url: "http://data", fetch: srv.f }).doc("posts/p1").get({ source: "cache" }));
});

test("a 404 replaces a cached document", async () => {
  const srv = fakeServer();
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: memoryCache() });
  await db.doc("posts/p1").set({ title: "Hi" });
  srv.docs.delete("posts/p1"); // deleted by someone else
  assert.equal((await db.doc("posts/p1").get()).exists, false);
  srv.state.online = false;
  assert.equal((await db.doc("posts/p1").get()).exists, false);
});

test("server errors are not offline: no fallback", async () => {
  const srv = fakeServer();
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: memoryCache() });
  await db.doc("posts/p1").set({ title: "Hi" });
  const denied = (async () => new Response('{"error":"denied"}', { status: 403 })) as typeof fetch;
  const db2 = new Flyerbase({ url: "http://data", fetch: denied, cache: db.cache });
  await assert.rejects(db2.doc("posts/p1").get(), (e: FlyerbaseError) => e.status === 403);
});

test("a failing cache never fails a read", async () => {
  const srv = fakeServer();
  const broken: Cache = {
    getDoc: () => Promise.reject(new Error("quota")),
    putDocs: () => Promise.reject(new Error("quota")),
    getQuery: () => Promise.reject(new Error("quota")),
    putQuery: () => Promise.reject(new Error("quota")),
    clear: () => Promise.reject(new Error("quota")),
  };
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: broken });
  await db.doc("posts/p1").set({ title: "Hi" });
  assert.equal((await db.doc("posts/p1").get()).get("title"), "Hi");
  assert.equal((await db.collection("posts").get()).size, 1);
});

test("applyUpdate follows the Data API's update mask rules", () => {
  assert.deepEqual(applyUpdate({ a: 1, m: { x: 1, y: 2 } }, { "m.y": 3, "m.z": { k: 1 }, a: undefined, "n.o": 1 }), {
    m: { x: 1, y: 3, z: { k: 1 } },
    n: { o: 1 },
  });
});
