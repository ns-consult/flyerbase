import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "@flyerbase/web";
import { Mirror, backfill, backfillCollection, firestoreSource, type Cursor, type FirestoreLike } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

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
      collection: () => ({ orderBy: (f: never) => (assert.equal(f, "__name__"), q()), listDocuments: async () => [{ id: "a" }, { id: "gone" }] }),
    } as unknown as FirestoreLike;
    const src = firestoreSource(fs, "__name__");
    assert.deepEqual(await src.collections(), ["posts", "zeta"]);
    assert.deepEqual(await src.collections("posts/a"), ["posts/a/comments"]);
    assert.deepEqual(await src.ids("posts"), ["a", "gone"]);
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
    // The projection can lag the cursor's last save; wait for it, as a
    // restarted pod (seconds later) would see it.
    let mid = (await db.doc(`${backfillCollection}/resume`).get()).data() as unknown as Cursor;
    for (let i = 0; i < 100 && mid.lastId !== "r5"; i++) {
      await new Promise((r) => setTimeout(r, 20));
      mid = (await db.doc(`${backfillCollection}/resume`).get()).data() as unknown as Cursor;
    }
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

  test("a document that is refused doesn't hold back those of its transaction", async () => {
    const src = new FakeSource();
    const name = (i: number) => `items/r${String(i).padStart(2, "0")}`;
    for (let i = 0; i < 12; i++) src.put(name(i), { name: `n${i}`, n: i }, i);
    // Longer than a document may be.
    src.put(name(5), { name: "x".repeat((1 << 20) + 1) }, 5);
    await assert.rejects(backfill({ source: src, mirror: new Mirror({ db }), name: "refused", collections: ["items"], subcollections: false, perTransaction: 4, concurrency: 1 }), /size/);
    // The ones before it are there, and a run after it is gone copies the rest.
    await settle(name(4), { n: 4, name: "n4" });
    src.put(name(5), { name: "short", n: 5 }, 5);
    const { counts } = await backfill({ source: src, mirror: new Mirror({ db }), name: "refused", collections: ["items"], subcollections: false, perTransaction: 4, concurrency: 1 });
    assert.deepEqual(counts, { applied: 7, duplicate: 5, conflict: 0, echo: 0 });
  });

  test("goes on one by one where transactions of several documents don't work", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 40; i++) src.put(`items/s${String(i).padStart(2, "0")}`, { name: `n${i}`, n: i }, i);
    const mirror = new Mirror({ db });
    let tried = 0;
    // As on a database with several shards, whose documents don't share a transaction.
    const applyAll = mirror.applyAll.bind(mirror);
    mirror.applyAll = async (changes) => {
      if (changes.length === 1) return applyAll(changes);
      tried++;
      throw new Error("documents of two shards");
    };
    const { counts } = await backfill({ source: src, mirror, name: "shards", collections: ["items"], subcollections: false, perTransaction: 5, concurrency: 1 });
    assert.deepEqual([counts.applied, tried], [40, 3]);
  });

  test("copies several documents in one transaction, and fewer that are large", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 9; i++) src.put(`items/t${i}`, { name: i < 4 ? "x".repeat(600_000) : `n${i}` }, i);
    const mirror = new Mirror({ db });
    const sizes: number[] = [];
    const applyAll = mirror.applyAll.bind(mirror);
    mirror.applyAll = (changes) => {
      sizes.push(changes.length);
      return applyAll(changes);
    };
    const { counts } = await backfill({ source: src, mirror, name: "sizes", collections: ["items"], subcollections: false, perTransaction: 4, concurrency: 1 });
    assert.equal(counts.applied, 9);
    assert.deepEqual(sizes, [2, 2, 4, 1]);
    for (const perTransaction of [0, 250, NaN]) await assert.rejects(backfill({ source: src, mirror, name: "x", perTransaction }), /1 to 249/);
  });

  test("ratePerSecond spaces applies out", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 5; i++) src.put(`items/rl${i}`, { name: "x" }, i);
    const t0 = Date.now();
    await backfill({ source: src, mirror: new Mirror({ db }), name: "rate", ratePerSecond: 20, subcollections: false });
    assert.ok(Date.now() - t0 >= 180, `took ${Date.now() - t0} ms`);
  });
});
