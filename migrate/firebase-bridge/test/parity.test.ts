import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "@flyerbase/web";
import { Mirror, backfill, parity, parityCollection, parityMetrics, type ParityReport } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

// FakeSource commit times are 2026-12-20T10:00:SS; the clock stands a
// minute later, so second 50 and up are inside a 20 second lag window.
const now = () => Date.parse("2026-12-20T10:01:10Z");
const noSleep = async () => {};

describe("parityMetrics", () => {
  test("renders gauges per collection and kind", () => {
    const r: ParityReport = {
      name: "n",
      startedAt: "2026-12-20T10:00:00.000Z",
      finishedAt: "2026-12-20T10:00:05.000Z",
      lagSeconds: 60,
      total: 2,
      collections: {
        'a"b': { firestore: 3, flyerbase: 2, matched: 1, skipped: 0, missing_in_flyerbase: 1, missing_in_firestore: 0, content_differs: 1 },
      },
      differences: [],
      truncated: true,
      complete: false,
      unlisted: [{ side: "flyerbase", path: "a", error: "Error: no" }],
    };
    const m = parityMetrics(r);
    assert.match(m, /^firebase_parity_differences\{collection="a\\"b",kind="missing_in_flyerbase"\} 1$/m);
    assert.match(m, /^firebase_parity_differences\{collection="a\\"b",kind="content_differs"\} 1$/m);
    assert.match(m, /^firebase_parity_documents\{collection="a\\"b",side="flyerbase"\} 2$/m);
    assert.match(m, /^firebase_parity_total 2$/m);
    assert.match(m, /^firebase_parity_complete 0$/m);
    assert.match(parityMetrics({ ...r, complete: true }), /^firebase_parity_complete 1$/m);
    assert.match(m, /^firebase_parity_last_run_timestamp_seconds 1797760805$/m);
    assert.ok(m.endsWith("\n"));
  });
});

describe("parity against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  /** Waits until a collection query sees n documents. */
  const settle = async (coll: string, n: number) => {
    for (let i = 0; i < 100; i++) {
      if ((await db.collection(coll).limit(1000).get()).size === n) return;
      await new Promise((r) => setTimeout(r, 20));
    }
    assert.equal((await db.collection(coll).limit(1000).get()).size, n, coll);
  };

  /** A source with n documents under root, one with a subcollection, mirrored into Flyerbase. */
  const mirrored = async (root: string, n: number) => {
    const src = new FakeSource();
    for (let i = 0; i < n; i++) src.put(`${root}/d${i}`, { name: `n${i}`, n: i }, i);
    src.put(`${root}/d1/notes/x`, { text: "note" }, 5);
    await backfill({ source: src, mirror: new Mirror({ db }), name: root.replaceAll("/", "-"), collections: [root] });
    await settle(root, n);
    await settle(`${root}/d1/notes`, 1);
    return src;
  };

  // Both sides are read beside each other, and each page can end anywhere.
  for (const order of ["in the same order", "in another order"]) {
    test(`finds every difference when both sides list ${order}`, async () => {
      const root = `items/${order.replaceAll(" ", "-")}/docs`;
      const src = await mirrored(root, 60);
      const want: string[] = [];
      const now_ = [...src.docs.values()].filter((d) => d.path.split("/").length === 4);
      for (const [i, d] of now_.entries()) {
        // Runs of each kind longer than a page, at both ends too.
        const kind = [0, 1, 2, 3, 0][Math.floor(i / 12)];
        if (kind === 1) src.docs.delete(d.path);
        if (kind === 2) src.put(d.path, { name: "another" }, 1);
        if (kind === 3) src.put(`${d.path}-new`, { n: 1 }, 1);
        if (kind > 0) want.push(`${d.path}${kind === 3 ? "-new" : ""} ${["", "missing_in_firestore", "content_differs", "missing_in_flyerbase"][kind]}`);
      }
      if (order === "in another order") {
        src.page = async (collection, after, limit) => {
          const all = [...src.docs.values()].filter((d) => d.path.startsWith(`${collection}/`) && !d.path.slice(collection.length + 1).includes("/")).sort((a, b) => (a.path < b.path ? 1 : -1));
          const from = after === undefined ? 0 : all.findIndex((d) => d.path === `${collection}/${after}`) + 1;
          return all.slice(from, from + limit);
        };
      }
      for (const pageSize of [1, 5, 12, 100]) {
        const r = await parity({ source: src, db, name: "sides", collections: [root], subcollections: false, lagSeconds: 0, pageSize, store: false });
        assert.deepEqual(r.differences.map((d) => `${d.path} ${d.kind}`).sort(), [...want].sort());
        const c = r.collections[root];
        assert.deepEqual([r.total, c.firestore, c.flyerbase, c.matched], [36, 60, 60, 36], JSON.stringify(c));
      }
    });
  }

  test("a complete mirror reports zero", async () => {
    const root = "items/p1/docs";
    const src = await mirrored(root, 7);
    const r = await parity({ source: src, db, name: "zero", collections: [root], lagSeconds: 20, pageSize: 3, now, sleep: noSleep });
    assert.equal(r.total, 0);
    assert.equal(r.complete, true, JSON.stringify(r.unlisted));
    assert.deepEqual(r.differences, []);
    assert.deepEqual(Object.keys(r.collections), [root, `${root}/d1/notes`]);
    assert.equal(r.collections[root].matched, 7);
    assert.equal(r.collections[root].firestore, 7);
    assert.equal(r.collections[root].flyerbase, 7);
    assert.equal(r.collections[`${root}/d1/notes`].matched, 1);

    let stored: Record<string, unknown> | undefined;
    for (let i = 0; i < 100 && !stored; i++) {
      stored = (await db.doc(`${parityCollection}/zero`).get()).data(); // the projection may lag the write
      if (!stored) await new Promise((r) => setTimeout(r, 20));
    }
    assert.ok(stored);
    assert.equal(stored.total, 0);
    assert.deepEqual((stored.collections as { collection: string }[]).map((c) => c.collection), [root, `${root}/d1/notes`]);
  });

  test("reports each kind of difference and skips writes inside the lag window", async () => {
    const root = "items/p2/docs";
    const src = await mirrored(root, 6);
    src.put(`${root}/d0`, { name: "changed in Firestore" }, 7); // content differs
    src.put(`${root}/d9`, { name: "never mirrored" }, 8); // missing in Flyerbase
    src.docs.delete(`${root}/d2`); // missing in Firestore
    await db.doc(`${root}/d1/notes/x`).set({ text: "edited in Flyerbase" }); // subcollection differs
    await db.doc(`${root}/d3`).delete(); // missing in Flyerbase
    src.put(`${root}/d4`, { name: "in flight" }, 55); // inside the lag window
    src.put(`${root}/d8`, { name: "new, in flight" }, 59); // inside the lag window
    await settle(root, 5);

    const r = await parity({ source: src, db, name: "diffs", collections: [root], lagSeconds: 20, pageSize: 2, now, sleep: noSleep });
    const c = r.collections[root];
    assert.equal(c.content_differs, 1);
    assert.equal(c.missing_in_flyerbase, 2);
    assert.equal(c.missing_in_firestore, 1);
    assert.equal(c.skipped, 2);
    assert.equal(c.matched, 2); // d1 (its subcollection differs) and d5
    assert.equal(r.collections[`${root}/d1/notes`].content_differs, 1);
    assert.equal(r.total, 5);
    assert.deepEqual(
      [...r.differences].sort((a, b) => (a.path < b.path ? -1 : 1)),
      [
        { path: `${root}/d0`, kind: "content_differs" },
        { path: `${root}/d1/notes/x`, kind: "content_differs" },
        { path: `${root}/d2`, kind: "missing_in_firestore" },
        { path: `${root}/d3`, kind: "missing_in_flyerbase" },
        { path: `${root}/d9`, kind: "missing_in_flyerbase" },
      ],
    );

    const few = await parity({ source: src, db, name: "few", collections: [root], subcollections: false, lagSeconds: 20, maxPaths: 2, now, sleep: noSleep });
    assert.equal(few.total, 4);
    assert.equal(few.differences.length, 2);
    assert.equal(few.truncated, true);
  });

  test("the confirm pass drops differences the bridge catches up on", async () => {
    const root = "items/p3/docs";
    const src = await mirrored(root, 3);
    src.put(`${root}/d0`, { name: "newer" }, 30);
    src.docs.delete(`${root}/d2`);
    const bridge = new Mirror({ db });
    let slept = 0;
    const r = await parity({
      source: src,
      db,
      name: "confirm",
      collections: [root],
      subcollections: false,
      lagSeconds: 20,
      now,
      // The bridge applies both changes during the wait.
      sleep: async (ms) => {
        slept = ms;
        await bridge.apply({ path: `${root}/d0`, data: { name: "newer" }, time: "2026-12-20T10:00:30.000001Z", origin: "api_key:u1" });
        await bridge.apply({ path: `${root}/d2`, data: null, time: "2026-12-20T10:00:31.000001Z", origin: "api_key:u1" });
        for (let i = 0; i < 100 && (await db.doc(`${root}/d2`).get()).exists; i++) await new Promise((res) => setTimeout(res, 20));
      },
    });
    assert.equal(slept, 20_000);
    assert.equal(r.total, 0, JSON.stringify(r.differences));
    assert.equal(r.collections[root].matched, 2, "d2 is gone on both sides and not counted");
  });
});
