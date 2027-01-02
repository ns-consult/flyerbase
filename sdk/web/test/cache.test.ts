import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { IDBFactory } from "fake-indexeddb";
import { applyUpdate, Flyerbase, FlyerbaseError, indexedDBCache, memoryCache, type Cache } from "../src/index.js";

/** A Data API in memory, with a switch to go offline. */
function fakeServer() {
  const docs = new Map<string, { data: Record<string, unknown>; version: number }>();
  let seq = 0;
  const state = { online: true, calls: 0, sent: [] as string[], loseNext: false, keys: [] as string[] };
  const answered = new Map<string, Response>(); // by Idempotency-Key
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    state.calls++;
    if (!state.online) throw new TypeError("fetch failed");
    const key = (init?.headers as Record<string, string> | undefined)?.["Idempotency-Key"];
    if (key) {
      state.keys.push(key);
      const first = answered.get(key);
      if (first) return first.clone(); // a repeat: the first answer, nothing written
    }
    const res = await handle(input, init);
    if (key && res.ok) answered.set(key, res.clone());
    if (state.loseNext) {
      state.loseNext = false;
      throw new TypeError("fetch failed"); // committed, but the answer was lost
    }
    return res;
  }) as typeof fetch;
  const handle = async (input: string | URL | Request, init?: RequestInit) => {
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
    const ifMatch = (init?.headers as Record<string, string> | undefined)?.["If-Match"];
    state.sent.push(`${method} ${path}${ifMatch ? " " + ifMatch : ""}`);
    if (ifMatch !== undefined && Number(JSON.parse(ifMatch)) !== (cur?.version ?? 0)) {
      return json(409, { error: "version mismatch" });
    }
    if (method === "POST" && cur) return json(409, { error: "exists" });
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
  };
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
      await ref.update({ "tags.b": 2, "tags.`c.d`": 3 });
      await db.doc("posts/p2").set({ title: "Two" });
      const online = await db.collection("posts").get();
      assert.equal(online.fromCache, false);
      assert.equal(online.size, 2);
      await db.doc("posts/p2").delete();

      srv.state.online = false;
      const snap = await ref.get();
      assert.equal(snap.fromCache, true);
      assert.deepEqual(snap.data(), { title: "Hello", tags: { a: 1, b: 2, "c.d": 3 } });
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

    test("queues writes offline and replays them in order with preconditions", async () => {
      const srv = fakeServer();
      const cache = make();
      const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache, offlineWrites: true });
      const ref = db.doc("posts/p1");
      const created = await ref.create({ title: "Hello", n: 0 });

      srv.state.online = false;
      const u1 = ref.update({ n: 1 });
      const u2 = ref.update({ n: 2, "tags.a": true });
      const c2 = db.doc("posts/p2").create({ title: "Two" });
      const del = db.doc("posts/p3").delete();
      await settleQueue(db, 4);
      // Reads see the local writes before the server does.
      assert.deepEqual((await ref.get()).data(), { title: "Hello", n: 2, tags: { a: true } });
      assert.equal((await db.doc("posts/p2").get()).get("title"), "Two");
      assert.deepEqual(
        (await db.pendingWrites()).map((w) => [w.op, w.path, w.ifVersion]),
        [
          ["update", "posts/p1", created.version],
          ["update", "posts/p1", "previous"],
          ["create", "posts/p2", undefined],
          ["delete", "posts/p3", undefined],
        ],
      );

      srv.state.online = true;
      srv.state.sent = [];
      await db.flushPendingWrites();
      const [r1, r2] = await Promise.all([u1, u2, c2, del]);
      assert.deepEqual(srv.state.sent, [
        `PATCH posts/p1 "${created.version}"`,
        `PATCH posts/p1 "${r1.version}"`,
        "POST posts/p2",
        "DELETE posts/p3",
      ]);
      assert.deepEqual(srv.docs.get("posts/p1")?.data, { title: "Hello", n: 2, tags: { a: true } });
      assert.equal((await ref.get({ source: "cache" })).version, r2.version);
      assert.deepEqual(await db.pendingWrites(), []);
    });

    test("a write whose answer was lost is repeated with its key and applied once", async () => {
      const srv = fakeServer();
      const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: make(), offlineWrites: true });
      const ref = db.doc("posts/p1");
      const created = await ref.create({ title: "Hello", n: 0 });
      srv.state.keys = [];
      srv.state.loseNext = true;
      const u = ref.update({ n: 1 });
      await settleQueue(db, 1); // the lost answer queued it
      await db.flushPendingWrites();
      const r = await u;
      assert.equal(srv.state.keys.length, 2, "the write is sent twice");
      assert.equal(srv.state.keys[0], srv.state.keys[1], "with the same key");
      assert.equal(r.version, created.version + 1, "the first attempt's result");
      assert.deepEqual(srv.docs.get("posts/p1"), { data: { title: "Hello", n: 1 }, version: created.version + 1 });
      assert.deepEqual(await db.pendingWrites(), []);
    });

    test("a queued write that lost to another change fails with 409 and is dropped", async () => {
      const srv = fakeServer();
      const errors: string[] = [];
      const db = new Flyerbase({
        url: "http://data",
        fetch: srv.f,
        cache: make(),
        offlineWrites: true,
        onWriteError: (w, e) => errors.push(`${w.op} ${w.path} ${e.status}`),
      });
      const ref = db.doc("posts/p1");
      await ref.create({ title: "mine" });
      srv.state.online = false;
      const mine = assert.rejects(ref.update({ title: "offline edit" }), (e: FlyerbaseError) => e.conflict);
      const after = assert.rejects(ref.update({ n: 1 }), (e: FlyerbaseError) => e.conflict); // based on mine
      await settleQueue(db, 2);
      // Someone else changes the document meanwhile.
      srv.docs.set("posts/p1", { data: { title: "theirs" }, version: 100 });
      srv.state.online = true;
      await db.flushPendingWrites();
      await mine;
      await after;
      assert.deepEqual(errors, ["update posts/p1 409", "update posts/p1 409"]);
      assert.equal(srv.docs.get("posts/p1")?.data.title, "theirs");
      // The local copy was refreshed from the server.
      assert.equal((await ref.get({ source: "cache" })).get("title"), "theirs");
      assert.deepEqual(await db.pendingWrites(), []);
    });
  });
}

/** Waits until n writes are in the queue. */
async function settleQueue(db: Flyerbase, n: number) {
  for (let i = 0; i < 100 && (await db.pendingWrites()).length < n; i++) await new Promise((r) => setTimeout(r, 5));
  assert.equal((await db.pendingWrites()).length, n);
}

test("queued writes survive a reload and are sent by the next client", async () => {
  const srv = fakeServer();
  const idb = new IDBFactory();
  const first = new Flyerbase({ url: "http://data", fetch: srv.f, cache: indexedDBCache("reload", idb), offlineWrites: true });
  srv.state.online = false;
  void first.doc("posts/p1").set({ title: "offline" }).catch(() => {});
  await settleQueue(first, 1);
  srv.state.online = true;
  const second = new Flyerbase({ url: "http://data", fetch: srv.f, cache: indexedDBCache("reload", idb), offlineWrites: true });
  await second.flushPendingWrites();
  assert.equal(srv.docs.get("posts/p1")?.data.title, "offline");
  assert.deepEqual(await second.pendingWrites(), []);
});

test("without offlineWrites, a write offline fails", async () => {
  const srv = fakeServer();
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache: memoryCache() });
  srv.state.online = false;
  await assert.rejects(db.doc("posts/p1").set({ a: 1 }), TypeError);
  assert.deepEqual(await db.pendingWrites(), []);
});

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

test("a strong read never comes from the cache", async () => {
  const srv = fakeServer();
  const cache = memoryCache();
  const db = new Flyerbase({ url: "http://data", fetch: srv.f, cache });
  await db.doc("posts/p1").set({ title: "Hi" });
  await db.doc("posts/p1").get();
  const off = new Flyerbase({ url: "http://data", fetch: () => Promise.reject(new TypeError("offline")), cache });
  assert.equal((await off.doc("posts/p1").get()).fromCache, true);
  await assert.rejects(off.doc("posts/p1").get({ consistency: "strong" }), /offline/);
  await assert.rejects(off.collection("posts").get({ consistency: "strong" }), /offline/);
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
    addPending: () => Promise.reject(new Error("quota")),
    pending: () => Promise.reject(new Error("quota")),
    removePending: () => Promise.reject(new Error("quota")),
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
