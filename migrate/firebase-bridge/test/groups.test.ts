// Transaction groups: the documents of one Firestore transaction are
// mirrored as one Flyerbase transaction.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type App } from "firebase-admin/app";
import { FieldValue, Timestamp, getFirestore, type Firestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import {
  Mirror,
  firestoreGroupSource,
  groupCollection,
  groupManifest,
  groupOf,
  ledgerPath,
  normTime,
  timestampString,
  type Change,
  type Group,
  type GroupMember,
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
      c,
      { path: "stock/s1", data: { left: 9 }, time: T, origin: "user:u1" },
      { path: "carts/c1", data: null, time: T, origin: "user:u1" },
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
