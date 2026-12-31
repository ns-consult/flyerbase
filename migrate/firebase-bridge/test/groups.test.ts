// Transaction groups: the documents of one Firestore transaction are
// mirrored as one Flyerbase transaction.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type App } from "firebase-admin/app";
import { FieldValue, Timestamp, getFirestore, type Firestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import {
  GroupTooLargeError,
  Mirror,
  applyGroup,
  firestoreGroupSource,
  groupCollection,
  groupManifest,
  groupOf,
  groupRecordPath,
  ledgerPath,
  maxGroupMembers,
  normTime,
  readCurrent,
  replayGroup,
  timestampString,
  type Change,
  type Group,
  type GroupMember,
  type GroupRecord,
  type GroupSource,
  type LedgerEntry,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const T = "2026-12-20T08:00:05.000001Z";
const later = "2026-12-20T08:00:09.000001Z";

/** A Firestore with one manifest and the members' current state. */
function fakeSource(group: Group | undefined, members: GroupMember[], at = T): GroupSource & { asked: string[][] } {
  const asked: string[][] = [];
  return {
    asked,
    async manifest(path, time) {
      return group && time === normTime(at) && group.paths.includes(path) ? group : undefined;
    },
    async manifests(path) {
      return group && (path === undefined || group.paths.includes(path)) ? [{ ...group, time: normTime(at) }] : [];
    },
    async getAll(paths) {
      asked.push(paths);
      return paths.map((p) => members.find((m) => m.path === p) ?? { path: p, exists: false });
    },
  };
}

describe("groups", () => {
  test("groupManifest lists every path once, the last write deciding a delete", () => {
    const m = groupManifest(
      [{ path: "orders/o1" }, { path: "stock/s1" }, { path: "carts/c1", deleted: true }, { path: "stock/s1", deleted: true }, { path: "carts/c1" }],
      "now",
      "in a week",
    )!;
    assert.deepEqual(m.paths, ["orders/o1", "stock/s1", "carts/c1"]);
    assert.deepEqual(m.deletes, ["stock/s1"]);
    assert.equal(m.at, "now");
    assert.equal(m.expireAt, "in a week");
    assert.equal(groupManifest([{ path: "a/1" }, { path: "a/1" }], 0, 0), undefined, "one document needs no group");
  });

  test("groupManifest refuses a commit that can't be mirrored whole", () => {
    const writes = (n: number, coll = "orders") => Array.from({ length: n }, (_, i) => ({ path: `${coll}/${i}` }));
    assert.equal(maxGroupMembers, 249);
    assert.equal(groupManifest(writes(249), 0, 0)!.paths.length, 249);
    assert.throws(
      () => groupManifest(writes(250), 0, 0),
      (e) => e instanceof GroupTooLargeError && e.paths.length === 250 && e.limit === 249 && e.required.reads === 501 && e.required.writes === 502,
    );
    // Paths written twice count once, and so do only those that are mirrored.
    assert.equal(groupManifest([...writes(249), ...writes(249).map((w) => ({ ...w, deleted: true }))], 0, 0)!.deletes.length, 249);
    const include = (p: string) => p.startsWith("orders/");
    assert.equal(groupManifest([...writes(249), ...writes(200, "audit")], 0, 0, { include })!.paths.length, 449, "the manifest still names them all");
    assert.throws(() => groupManifest([...writes(250), ...writes(1, "audit")], 0, 0, { include }), GroupTooLargeError);
  });

  test("groupOf: no manifest, the change alone", async () => {
    const c: Change = { path: "orders/o1", data: { total: 1 }, time: T, origin: "user:u1" };
    const src = fakeSource(undefined, []);
    assert.deepEqual(await groupOf(src, c), { changes: [c] });
    assert.equal(src.asked.length, 0);
  });

  test("groupOf takes the members still at the transaction's value", async () => {
    const g: Group = { id: "m1", paths: ["orders/o1", "stock/s1", "carts/c1", "audit/a1", "notes/n1", "gone/g1"], deletes: ["carts/c1", "gone/g1"] };
    const src = fakeSource(g, [
      { path: "stock/s1", exists: true, data: { left: 9 }, updateTime: T },
      // Deleted in the transaction and still missing.
      { path: "carts/c1", exists: false },
      // Written again since: its own trigger mirrors the newer value.
      { path: "audit/a1", exists: true, data: { n: 2 }, updateTime: later },
      // Deleted in the transaction, then created again.
      { path: "gone/g1", exists: true, data: { back: true }, updateTime: later },
      // notes/n1 is missing: deleted since the transaction wrote it.
    ]);
    const c: Change = { path: "orders/o1", data: { total: 5 }, time: T, origin: "user:u1" };
    const { group, changes } = await groupOf(src, c);
    assert.equal(group?.id, "m1");
    assert.deepEqual(changes, [
      { ...c, commit: "m1" },
      { path: "stock/s1", data: { left: 9 }, time: T, origin: "user:u1", commit: "m1" },
      { path: "carts/c1", data: null, time: T, origin: "user:u1", commit: "m1" },
    ]);
    assert.deepEqual(src.asked, [["stock/s1", "carts/c1", "audit/a1", "notes/n1", "gone/g1"]]);
    const only = await groupOf(src, c, { include: (p) => p.startsWith("stock/") });
    assert.deepEqual(only.changes.map((x) => x.path), ["orders/o1", "stock/s1"]);
  });
});

describe("groups against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let mirror: Mirror;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    mirror = new Mirror({ db, ignoreOrigins: ["sa:reverse-bridge"] });
  });
  after(async () => emu?.stop());

  const at = (s: number) => `2026-12-20T09:00:${String(s).padStart(2, "0")}.000001Z`;
  const change = (path: string, data: Change["data"], s: number, origin = "user:u1"): Change => ({ path, data, time: at(s), origin });

  test("applyAll commits a group in one transaction", async () => {
    const group = [change("items/g1", { name: "order" }, 1), change("items/g2", { name: "stock", n: 9 }, 1)];
    const res = await mirror.applyAll(group);
    assert.deepEqual(res.map((r) => r.outcome), ["applied", "applied"]);
    // One commit: the ledger entries and documents are consecutive log versions.
    const seen = Math.max(...res.map((r) => r.version));
    for (const c of group) {
      assert.deepEqual((await db.doc(c.path).get({ minVersion: seen })).data(), c.data);
      const l = (await db.doc(ledgerPath(c.path)).get({ minVersion: seen })).data() as unknown as LedgerEntry;
      assert.equal(l.time, normTime(c.time));
    }
    assert.ok(Math.abs(res[0].version - res[1].version) <= 3, `versions ${res[0].version} and ${res[1].version} come from one batch`);
    // A second member's trigger applies the same group: all duplicates, nothing written.
    const again = await mirror.applyAll([group[1], group[0]]);
    assert.deepEqual(again.map((r) => r.outcome), ["duplicate", "duplicate"]);
  });

  test("each member still wins or loses on its own", async () => {
    await mirror.apply(change("items/g3", { name: "newer" }, 9));
    const res = await mirror.applyAll([change("items/g3", { name: "older" }, 5), change("items/g4", { name: "fresh" }, 5), change("items/g5", null, 5)]);
    assert.deepEqual(res.map((r) => r.outcome), ["conflict", "applied", "applied"]);
    const v = Math.max(...res.map((r) => r.version));
    assert.equal((await db.doc("items/g3").get({ minVersion: v })).get("name"), "newer");
    assert.equal((await db.doc("items/g4").get({ minVersion: v })).get("name"), "fresh");
    const echo = await mirror.applyAll([change("items/g6", { name: "x" }, 5, "sa:reverse-bridge")]);
    assert.deepEqual(echo, [{ outcome: "echo", version: 0 }]);
    await assert.rejects(mirror.applyAll([change("items/g7", {}, 1), change("items/g7", {}, 2)]), /twice/);
  });

  /** Firestore after one transaction at second s wrote items/{name}0 to items/{name}{n-1}, those in deletes deleted. */
  const committed = (name: string, n: number, s: number, deletes: number[] = []) => {
    const paths = Array.from({ length: n }, (_, i) => `items/${name}${i}`);
    const gone = new Set(deletes.map((i) => paths[i]));
    const members: GroupMember[] = paths.map((path, i) => (gone.has(path) ? { path, exists: false } : { path, exists: true, data: { n: i }, updateTime: at(s) }));
    const group: Group = { id: `m-${name}`, paths, deletes: [...gone] };
    const trigger = (i: number) => change(paths[i], gone.has(paths[i]) ? null : { n: i }, s);
    return { paths, members, trigger, source: fakeSource(group, members, at(s)) };
  };
  const countItems = async (name: string) => {
    let n = 0;
    for (let i = 0; i < 260; i += 20) {
      const page = await Promise.all(Array.from({ length: 20 }, (_, k) => db.doc(`items/${name}${i + k}`).get()));
      n += page.filter((d) => d.exists).length;
    }
    return n;
  };

  test("249 members are mirrored whole, whatever becomes of each", async () => {
    // New documents, tombstones of documents Flyerbase has and doesn't have,
    // a member that is there already and one that loses.
    const g = committed("full", 249, 30, [0, 1, 2]);
    await mirror.apply(change(g.paths[0], { name: "to delete" }, 20));
    await mirror.apply(g.trigger(3));
    await mirror.apply(change(g.paths[4], { name: "newer" }, 40));
    await mirror.apply(change(g.paths[1], { name: "newer than its delete" }, 40));
    const { group, results } = await applyGroup(g.source, mirror, g.trigger(10));
    assert.equal(group?.id, "m-full");
    const by = (o: string) => results.filter((r) => r.outcome === o).length;
    assert.deepEqual([by("applied"), by("duplicate"), by("conflict")], [246, 1, 2]);
    await db.doc(g.paths[248]).get({ minVersion: Math.max(...results.map((r) => r.version)) });
    assert.equal(await countItems("full"), 247);
  });

  test("triggers of one transaction that come at once share the work", async () => {
    const g = committed("once", 10, 32, [2]);
    const all = await Promise.all(g.paths.map((_, i) => applyGroup(g.source, mirror, g.trigger(i))));
    assert.equal(g.source.asked.length, 1, "the members are read once");
    // As when they come one after another: the first applies, the others find it done.
    assert.deepEqual(all.map((r) => r.results[0].outcome).sort(), ["applied", ...Array.from({ length: 9 }, () => "duplicate")]);
    assert.deepEqual(new Set(all.map((r) => r.group?.id)), new Set(["m-once"]));
    const first = all.findIndex((r) => r.results[0].outcome === "applied");
    assert.equal(first, 0);
    // The first result is the trigger's own, and the others follow in the first one's order.
    all.forEach((r, i) => assert.deepEqual(r.results.map((x) => x.version), [all[0].results[i], ...all[0].results.slice(0, i), ...all[0].results.slice(i + 1)].map((x) => x.version)));
    await db.doc(g.paths[9]).get({ minVersion: Math.max(...all[0].results.map((r) => r.version)) });
    assert.equal(await countItems("once"), 9);
    // Delivered again later, a trigger looks for itself.
    assert.deepEqual((await applyGroup(g.source, mirror, g.trigger(5))).results.map((r) => r.outcome), Array.from({ length: 10 }, () => "duplicate"));
    assert.equal(g.source.asked.length, 2);
  });

  test("when the first of a transaction's triggers fails, another one does its work", async () => {
    const g = committed("firstfails", 4, 33);
    const read = g.source.getAll.bind(g.source);
    let calls = 0;
    g.source.getAll = async (paths) => {
      if (++calls === 1) throw new Error("Firestore is away");
      return read(paths);
    };
    const all = await Promise.allSettled(g.paths.map((_, i) => applyGroup(g.source, mirror, g.trigger(i))));
    assert.deepEqual(all.map((r) => r.status), ["rejected", "fulfilled", "fulfilled", "fulfilled"]);
    assert.equal(calls, 2);
    const done = all.slice(1).map((r) => (r as PromiseFulfilledResult<Awaited<ReturnType<typeof applyGroup>>>).value.results);
    assert.deepEqual(done.map((r) => r[0].outcome).sort(), ["applied", "duplicate", "duplicate"]);
    await db.doc(g.paths[0]).get({ minVersion: Math.max(...done[0].map((r) => r.version)) });
    assert.equal(await countItems("firstfails"), 4);
  });

  test("a trigger whose document the first one left out applies it itself", async () => {
    // Firestore has a later value of member 1 by the time the first trigger reads it.
    const g = committed("again", 3, 34);
    g.members[1] = { path: g.paths[1], exists: true, data: { n: 100 }, updateTime: at(35) };
    const all = await Promise.all([0, 1, 2].map((i) => applyGroup(g.source, mirror, g.trigger(i))));
    assert.deepEqual(all.map((r) => r.results.length), [2, 3, 2]);
    assert.equal(all[1].results[0].outcome, "applied");
    assert.deepEqual((await db.doc(g.paths[1]).get({ minVersion: all[1].results[0].version })).data(), { n: 1 });
    // A trigger that mirrors other documents doesn't take this one's result for its own.
    const h = committed("other", 2, 36);
    const only = { include: (p: string) => p === h.paths[0] };
    const [part, whole] = await Promise.all([applyGroup(h.source, mirror, h.trigger(0), only), applyGroup(h.source, mirror, h.trigger(1))]);
    assert.deepEqual([part.results.length, whole.results.length], [1, 2]);
    await db.doc(h.paths[1]).get({ minVersion: whole.results[0].version });
    assert.equal(await countItems("other"), 2);
  });

  test("250 members are refused, recorded and can be replayed", async () => {
    const g = committed("big", 250, 31, [7]);
    const { version } = await mirror.apply(g.trigger(3)); // mirrored before, which leaves no more room
    await db.doc(g.paths[3]).get({ minVersion: version });
    for (const i of [10, 3, 7]) {
      await assert.rejects(applyGroup(g.source, mirror, g.trigger(i)), (e) => e instanceof GroupTooLargeError && e.group === "m-big" && e.paths.length === 250);
    }
    await assert.rejects(mirror.applyAll(g.paths.map((_, i) => g.trigger(i))), GroupTooLargeError);
    assert.equal(await countItems("big"), 1, "nothing of the group was written");
    const rec = (await readCurrent(db, groupRecordPath("m-big"))).data() as unknown as GroupRecord;
    assert.deepEqual([rec.reason, rec.members, rec.limit, rec.paths.length, rec.deletes], ["too_large", 250, 249, 250, [g.paths[7]]]);

    // Replayed as it is, it still doesn't fit, and it stays on record.
    await assert.rejects(replayGroup(g.source, mirror, "m-big"), GroupTooLargeError);
    assert.equal((await readCurrent(db, groupRecordPath("m-big"))).exists, true);
    // A member that was written again since is left to its own trigger.
    g.members[20].updateTime = at(45);
    const results = await replayGroup(g.source, mirror, "m-big", { split: true });
    assert.equal(results.length, 249);
    assert.ok(results.every((r) => r.outcome === "applied" || r.outcome === "duplicate"));
    await db.doc(g.paths[249]).get({ minVersion: Math.max(...results.map((r) => r.version)) });
    assert.equal(await countItems("big"), 248);
    assert.equal((await readCurrent(db, groupRecordPath("m-big"))).exists, false, "the record is gone");
    await assert.rejects(replayGroup(g.source, mirror, "m-big"), /no record/);
  });

  test("a large group of which only a slice is mirrored", async () => {
    const g = committed("slice", 260, 32);
    const include = (p: string) => Number(p.slice("items/slice".length)) < 249;
    await assert.rejects(applyGroup(g.source, mirror, g.trigger(0)), GroupTooLargeError);
    const { results } = await applyGroup(g.source, mirror, g.trigger(0), { include });
    assert.equal(results.length, 249);
    // The record of the first try is settled the same way.
    assert.equal((await replayGroup(g.source, mirror, "m-slice", { include })).length, 249);
  });

  test("concurrent triggers of one group converge with nothing applied twice", async () => {
    const group = [change("items/c1", { name: "a" }, 20), change("items/c2", { name: "b" }, 20), change("items/c3", { name: "c" }, 20)];
    const orders = [group, [group[1], group[2], group[0]], [group[2], group[0], group[1]]];
    const res = await Promise.all(orders.map((g) => mirror.applyAll(g)));
    const applied = res.flat().filter((r) => r.outcome === "applied").length;
    assert.equal(applied, 3, "each document applied once");
    assert.equal(res.flat().filter((r) => r.outcome === "conflict").length, 0);
  });
});

const fsHost = process.env.FIRESTORE_EMULATOR_HOST;

describe("groups from Firestore", { skip: !pg ? "set FLYERBASE_TEST_PG" : !fsHost ? "set FIRESTORE_EMULATOR_HOST" : false }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let mirror: Mirror;
  let app: App;
  let fs: Firestore;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    mirror = new Mirror({ db });
    app = initializeApp({ projectId: `demo-groups-${process.pid}` }, `groups${process.pid}`);
    fs = getFirestore(app);
  });
  after(async () => {
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  /** What changeFromEvent gives for the trigger of path, from Firestore's current state. */
  const trigger = async (path: string): Promise<Change> => {
    const s = await fs.doc(path).get();
    return { path, data: s.data() ?? null, time: timestampString(s.updateTime!), origin: "user:u1" };
  };

  test("the first member's trigger mirrors the whole transaction", async () => {
    const order = fs.doc("items/fs-order");
    const stock = fs.doc("items/fs-stock");
    const cart = fs.doc("items/fs-cart");
    await cart.set({ name: "cart" });
    await fs.runTransaction(async (t) => {
      t.set(order, { name: "order", n: 5 });
      t.set(stock, { name: "stock", n: 9 });
      t.delete(cart);
      const m = groupManifest([{ path: order.path }, { path: stock.path }, { path: cart.path, deleted: true }], FieldValue.serverTimestamp(), Timestamp.fromMillis(Date.now() + 7 * 864e5));
      t.set(fs.collection(groupCollection).doc(), m!);
    });
    const source = firestoreGroupSource(fs as never, (d) => Timestamp.fromDate(d));
    const first = await trigger(stock.path);
    const { group, changes } = await groupOf(source, first);
    assert.ok(group, "the manifest is found by the member's commit time");
    assert.deepEqual(changes.map((c) => c.path).sort(), ["items/fs-cart", "items/fs-order", "items/fs-stock"]);
    assert.equal(changes.find((c) => c.path === cart.path)?.data, null);
    // The cart existed on Flyerbase before the transaction.
    await mirror.apply({ path: cart.path, data: { name: "cart" }, time: "2026-01-01T00:00:00Z", origin: "user:u1" });
    const res = await mirror.applyAll(changes);
    assert.ok(res.every((r) => r.outcome === "applied"));
    const v = Math.max(...res.map((r) => r.version));
    assert.deepEqual((await db.doc(order.path).get({ minVersion: v })).data(), { name: "order", n: 5 });
    assert.equal((await db.doc(cart.path).get({ minVersion: v })).exists, false);

    // A later write outside any transaction: its trigger finds no manifest.
    await order.set({ name: "order", n: 6 });
    const alone = await groupOf(source, await trigger(order.path));
    assert.equal(alone.group, undefined);
    assert.equal(alone.changes.length, 1);
    // The stock trigger, delivered late, still groups, but leaves out the
    // order, which has moved on.
    const late = await groupOf(source, first);
    assert.deepEqual(late.changes.map((c) => c.path).sort(), ["items/fs-cart", "items/fs-stock"]);
    assert.deepEqual((await mirror.applyAll(late.changes)).map((r) => r.outcome), ["duplicate", "duplicate"]);
  });
});
