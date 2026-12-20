import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "@flyerbase/web";
import { Mirror, backfill, backfillCollection, firestoreSource, type Cursor, type FirestoreLike, type Source, type SourceDoc } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

/** An in-memory Firestore: documents by path, each with data and a commit time. */
class FakeSource implements Source {
  docs = new Map<string, SourceDoc>();
  reads = 0;
  failAfterPages = Infinity;
  put(path: string, data: Record<string, unknown>, second: number) {
    this.docs.set(path, { path, data, updateTime: `2026-12-20T10:00:${String(second).padStart(2, "0")}.000001Z` });
  }
  async collections(parent?: string) {
    const depth = parent ? parent.split("/").length + 1 : 1;
    const out = new Set<string>();
    for (const p of this.docs.keys()) {
      const segs = p.split("/");
      if (segs.length <= depth) continue;
      const c = segs.slice(0, depth).join("/");
      if (!parent || c.startsWith(parent + "/")) out.add(c);
    }
    return [...out].sort();
  }
  async page(collection: string, afterId: string | undefined, limit: number) {
    if (this.reads++ >= this.failAfterPages) throw new Error("source went away");
    const depth = collection.split("/").length + 1;
    return [...this.docs.values()]
      .filter((d) => d.path.startsWith(collection + "/") && d.path.split("/").length === depth)
      .sort((a, b) => (a.path < b.path ? -1 : 1))
      .filter((d) => afterId === undefined || d.path.slice(collection.length + 1) > afterId)
      .slice(0, limit);
  }
}

describe("firestoreSource", () => {
  test("pages in document id order with startAfter", async () => {
    const calls: string[] = [];
    const docs = (ids: string[]) => ({
      docs: ids.map((id) => ({ ref: { path: `posts/${id}` }, data: () => ({ id }), updateTime: { seconds: 1, nanoseconds: 2, toDate: () => new Date(1002) } })),
    });
    const q = (after?: string) => ({
      startAfter: (id: string) => {
        calls.push(`after ${id}`);
        return q(id);
      },
      limit: (n: number) => {
        calls.push(`limit ${n}`);
        return q(after);
      },
      get: async () => docs(after ? ["c"] : ["a", "b"]),
    });
    const fs = {
      listCollections: async () => [{ path: "zeta" }, { path: "posts" }],
      doc: (p: string) => ({ listCollections: async () => [{ path: `${p}/comments` }] }),
      collection: () => ({ orderBy: (f: never) => (assert.equal(f, "__name__"), q()) }),
    } as unknown as FirestoreLike;
    const src = firestoreSource(fs, "__name__");
    assert.deepEqual(await src.collections(), ["posts", "zeta"]);
    assert.deepEqual(await src.collections("posts/a"), ["posts/a/comments"]);
    assert.deepEqual((await src.page("posts", undefined, 2)).map((d) => d.path), ["posts/a", "posts/b"]);
    assert.deepEqual((await src.page("posts", "b", 2)).map((d) => d.path), ["posts/c"]);
    assert.deepEqual(calls, ["limit 2", "after b", "limit 2"]);
  });
});

describe("backfill against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  const settle = async (path: string, want: unknown) => {
    for (let i = 0; i < 100; i++) {
      const d = (await db.doc(path).get()).data();
      if (JSON.stringify(d) === JSON.stringify(want)) return;
      await new Promise((r) => setTimeout(r, 20));
    }
    assert.deepEqual((await db.doc(path).get()).data(), want, path);
  };

  test("copies collections and subcollections, then a re-run is all duplicates", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 7; i++) src.put(`items/b${i}`, { name: `n${i}`, n: i }, i);
    src.put("items/b2/comments/c1", { text: "hi" }, 10);
    src.put("items/b2/comments/c2", { text: "there" }, 11);
    const mirror = new Mirror({ db });
    const pages: number[] = [];
    const cur = await backfill({ source: src, mirror, name: "full", pageSize: 3, concurrency: 2, onProgress: (p) => pages.push(p.page) });
    assert.equal(cur.counts.applied, 9);
    assert.deepEqual(cur.done, ["items", "items/b2/comments"]);
    assert.deepEqual(pages, [1, 2, 3, 4]);
    await settle("items/b6", { name: "n6", n: 6 });
    await settle("items/b2/comments/c2", { text: "there" });

    const again = await backfill({ source: src, mirror, name: "full-2", pageSize: 3 });
    assert.equal(again.counts.applied, 0);
    assert.equal(again.counts.duplicate, 9);
    const stored = (await db.doc(`${backfillCollection}/full`).get()).data() as unknown as Cursor;
    assert.deepEqual(stored.done, ["items", "items/b2/comments"]);
  });

  test("resumes from its cursor after a crash", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 10; i++) src.put(`items/r${i}`, { name: `r${i}` }, i);
    const mirror = new Mirror({ db });
    src.failAfterPages = 2;
    await assert.rejects(backfill({ source: src, mirror, name: "resume", pageSize: 3, subcollections: false }), /went away/);
    const mid = (await db.doc(`${backfillCollection}/resume`).get()).data() as unknown as Cursor;
    assert.equal(mid.collection, "items");
    assert.equal(mid.lastId, "r5");
    src.failAfterPages = Infinity;
    src.reads = 0;
    const cur = await backfill({ source: src, mirror, name: "resume", pageSize: 3, subcollections: false });
    assert.equal(cur.counts.applied, 10, "every document applied exactly once across both runs");
    assert.equal(cur.counts.duplicate, 0);
    assert.deepEqual(cur.done, ["items"]);
  });

  test("racing the bridge: every document ends at its newest value", async () => {
    const src = new FakeSource();
    const n = 30;
    for (let i = 0; i < n; i++) src.put(`items/x${String(i).padStart(2, "0")}`, { name: "old" }, 1);
    const bridge = new Mirror({ db });
    // The bridge mirrors newer writes to every third document while the backfill runs.
    const live = (async () => {
      for (let i = 0; i < n; i += 3) {
        const path = `items/x${String(i).padStart(2, "0")}`;
        src.put(path, { name: "new" }, 30); // Firestore has the newer value too
        await bridge.apply({ path, data: { name: "new" }, time: "2026-12-20T10:00:30.000001Z", origin: "api_key:u1" });
      }
    })();
    const cur = await backfill({ source: src, mirror: new Mirror({ db }), name: "race", pageSize: 4, concurrency: 4 });
    await live;
    for (let i = 0; i < n; i++) await settle(`items/x${String(i).padStart(2, "0")}`, { name: i % 3 === 0 ? "new" : "old" });
    assert.equal(cur.counts.applied + cur.counts.duplicate + cur.counts.conflict, n);
  });

  test("ratePerSecond spaces applies out", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 5; i++) src.put(`items/rl${i}`, { name: "x" }, i);
    const t0 = Date.now();
    await backfill({ source: src, mirror: new Mirror({ db }), name: "rate", ratePerSecond: 20, subcollections: false });
    assert.ok(Date.now() - t0 >= 180, `took ${Date.now() - t0} ms`);
  });
});
