// Documents under missing parents, and collections that only one side has:
// the backfill copies the first, and the parity check finds both (#1030).
import { after, before, beforeEach, describe, test } from "node:test";
import assert from "node:assert/strict";
import { deleteApp, initializeApp, type App } from "firebase-admin/app";
import { FieldPath, getFirestore, type Firestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import { Mirror, backfill, firestoreSource, flyerbaseInventory, isBridgeCollection, parity, type FirestoreLike, type ParityOptions, type ParitySource } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

const claims = { sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] };
const paths = (r: { differences: { path: string; kind: string }[] }) => r.differences.map((d) => `${d.kind} ${d.path}`).sort();

test("the bridge's own collections are not data", () => {
  for (const c of ["_mirror", "_mirror_txn", "_mirror_conflicts"]) assert.equal(isBridgeCollection(c), true, c);
  for (const c of ["items", "_mirrors", "items/_mirror/x"]) assert.equal(isBridgeCollection(c), false, c);
});

describe("inventories", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let n = 0;
  let root: string;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token(claims) });
  });
  after(async () => emu?.stop());
  beforeEach(() => {
    root = `items/t${n++}/docs`;
  });

  const run = (source: ParitySource, opts: Partial<ParityOptions> = {}) => {
    const name = root.split("/")[1];
    return parity({ source, db, name, collections: [root], lagSeconds: 0, ...opts });
  };
  /** Waits until the projection has the last write: queries may lag the log. */
  const caughtUp = async () => {
    const w = await db.doc("_mirror/caught-up").set({ path: `${Math.random()}` });
    await db.doc("_mirror/caught-up").get({ minVersion: w.version, source: "server" });
  };

  test("a document under a missing parent is copied, and no parent is made up", async () => {
    const src = new FakeSource();
    src.put(`${root}/p`, { name: "p" }, 1);
    src.put(`${root}/missing/lines/a`, { text: "a" }, 2);
    src.put(`${root}/missing/lines/gone/deep/b`, { text: "b" }, 3);
    const before = await run(src);
    assert.deepEqual(paths(before), [
      `missing_in_flyerbase ${root}/missing/lines/a`,
      `missing_in_flyerbase ${root}/missing/lines/gone/deep/b`,
      `missing_in_flyerbase ${root}/p`,
    ]);

    const cur = await backfill({ source: src, mirror: new Mirror({ db }), name: `orphans${n}`, collections: [root] });
    assert.equal(cur.counts.applied, 3);
    await caughtUp();
    assert.deepEqual((await db.doc(`${root}/missing/lines/gone/deep/b`).get()).data(), { text: "b" });
    assert.equal((await db.doc(`${root}/missing`).get()).exists, false);
    assert.equal((await db.doc(`${root}/missing/lines/gone`).get()).exists, false);
    const done = await run(src);
    assert.equal(done.total, 0, JSON.stringify(done.differences));
    assert.equal(done.complete, true, JSON.stringify(done.unlisted));
    assert.equal(done.collections[`${root}/missing/lines/gone/deep`].matched, 1);
  });

  test("so is one that a restarted backfill has already passed", async () => {
    const src = new FakeSource();
    for (let i = 0; i < 4; i++) src.put(`${root}/d${i}`, { n: i }, i);
    src.put(`${root}/a-missing/lines/a`, { text: "a" }, 5);
    src.put(`${root}/a-missing/lines/b`, { text: "b" }, 6);
    const opts = { source: src, mirror: new Mirror({ db }), name: `restart${n}`, collections: [root], pageSize: 2 };
    // It stops in the middle of the root, then in the middle of the lines.
    for (const pages of [1, 3]) {
      src.reads = 0;
      src.failAfterPages = pages;
      await assert.rejects(backfill(opts), /went away/);
      await caughtUp();
    }
    src.failAfterPages = Infinity;
    const cur = await backfill(opts);
    assert.deepEqual(cur.done, [root, `${root}/a-missing/lines`]);
    await caughtUp();
    assert.equal((await run(src)).total, 0);
  });

  test("what only Flyerbase has is reported", async () => {
    const src = new FakeSource();
    src.put(`${root}/p`, { name: "p" }, 1);
    await backfill({ source: src, mirror: new Mirror({ db }), name: `target${n}`, collections: [root] });
    await db.doc(`${root}/p/extra/x`).set({ text: "x" });
    await db.doc(`${root}/ghost/extra/y`).set({ text: "y" }); // under a document neither side has
    await db.doc(`${root}/q`).set({ name: "q" });
    await db.doc(`${root}/q/extra/z`).set({ text: "z" });
    await db.doc(`${root}/q`).delete(); // a deleted ancestor
    await caughtUp();
    const r = await run(src);
    assert.equal(r.complete, true, JSON.stringify(r.unlisted));
    assert.deepEqual(paths(r), [`missing_in_firestore ${root}/ghost/extra/y`, `missing_in_firestore ${root}/p/extra/x`, `missing_in_firestore ${root}/q/extra/z`]);
    const shallow = await run(src, { subcollections: false });
    assert.deepEqual([shallow.total, shallow.complete], [0, true]);
  });

  test("missing documents are listed page by page", async () => {
    const batch = db.batch();
    for (let i = 0; i < 400; i++) batch.set(db.doc(`${root}/m${String(i).padStart(4, "0")}/sub/x`), { n: i });
    await batch.commit();
    const calls: string[] = [];
    const small = new Flyerbase({
      url: emu.url,
      token: token(claims),
      fetch: (async (u: string, init?: RequestInit) => {
        const url = String(u).replace("limit=1000", "limit=150");
        if (url.includes("/v1/missing")) calls.push(url);
        return fetch(url, init);
      }) as typeof fetch,
    });
    const ids = await flyerbaseInventory(small).missing(root);
    assert.deepEqual(ids, Array.from({ length: 400 }, (_, i) => `m${String(i).padStart(4, "0")}`));
    assert.equal(calls.length, 3);
  });

  test("a listing that fails is not a report of no differences", async () => {
    const src = new FakeSource();
    src.put(`${root}/p`, { name: "p" }, 1);
    await backfill({ source: src, mirror: new Mirror({ db }), name: `unlisted${n}`, collections: [root] });
    await caughtUp();
    // A data service from before /v1/missing.
    const old = new Flyerbase({
      url: emu.url,
      token: token(claims),
      fetch: (async (u: string, init?: RequestInit) => (String(u).includes("/v1/missing") ? new Response("404 page not found\n", { status: 404 }) : fetch(u, init))) as typeof fetch,
    });
    const r = await run(src, { db: old });
    assert.equal(r.total, 0);
    assert.equal(r.complete, false);
    assert.deepEqual(r.unlisted.map((u) => [u.side, u.path]), [["flyerbase", root]]);
    assert.match(r.unlisted[0].error, /upgrade the data service/);
    // Firestore's side.
    src.ids = () => Promise.reject(new Error("permission denied"));
    const other = await run(src);
    assert.equal(other.complete, false);
    assert.deepEqual(other.unlisted, [{ side: "firestore", path: root, error: "Error: permission denied" }]);
    await caughtUp();
    const stored = (await db.doc(`_mirror_parity/${root.split("/")[1]}`).get()).data();
    assert.equal(stored?.complete, false);
  });
});

const fsHost = process.env.FIRESTORE_EMULATOR_HOST;

describe("inventories of a whole Firestore", { skip: !pg ? "set FLYERBASE_TEST_PG" : !fsHost ? "set FIRESTORE_EMULATOR_HOST" : false }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let app: App;
  let fs: Firestore;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token(claims) });
    app = initializeApp({ projectId: `demo-inventory-${process.pid}` }, `inventory${process.pid}`);
    fs = getFirestore(app);
  });
  after(async () => {
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  test("the issue's two cases, over every root", async () => {
    await fs.doc("items/p").set({ name: "p" });
    await fs.doc("items/missing/lines/a").set({ text: "a" });
    await fs.doc("_mirror/entry").set({ path: "items/p" }); // the reverse bridge's ledger is not data
    await fs.doc("_mirror_txn/m").set({ paths: [] });
    const source = firestoreSource(fs as unknown as FirestoreLike, FieldPath.documentId());
    const cur = await backfill({ source, mirror: new Mirror({ db }), name: "whole" });
    assert.deepEqual(cur.done, ["items", "items/missing/lines"]);

    const settled = async (want: string[]) => {
      let r = await parity({ source, db, name: "whole", lagSeconds: 0 });
      for (let i = 0; i < 50 && JSON.stringify(paths(r)) !== JSON.stringify(want); i++) r = await parity({ source, db, name: "whole", lagSeconds: 0 });
      assert.deepEqual(paths(r), want);
      assert.equal(r.complete, true, JSON.stringify(r.unlisted));
      return r;
    };
    assert.deepEqual(Object.keys((await settled([])).collections), ["items", "items/missing/lines"]);
    await db.doc("items/p/extra/x").set({ text: "x" });
    await db.doc("others/only-here").set({ name: "x" });
    await settled(["missing_in_firestore items/p/extra/x", "missing_in_firestore others/only-here"]);
    await db.doc("items/missing/lines/a").delete();
    await settled(["missing_in_firestore items/p/extra/x", "missing_in_firestore others/only-here", "missing_in_flyerbase items/missing/lines/a"]);
  });
});
