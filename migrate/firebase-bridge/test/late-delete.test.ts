// Deletes made in Firestore while Flyerbase changes are still on their way
// back: a late change must not bring a deleted document back (#1026).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { deleteApp, initializeApp } from "firebase-admin/app";
import { getFirestore } from "firebase-admin/firestore";
import { Flyerbase, type Data } from "@flyerbase/web";
import {
  BlockedError,
  FirestoreMirror,
  Mirror,
  ReverseBridge,
  blockedPath,
  bridgeWorkload,
  fsHeld,
  ledgerPath,
  normTime,
  type DocumentEvent,
  type FsLike,
  type FsSnapshot,
  type FsTransaction,
  type LedgerEntry,
  type Outcome,
  type TimestampLike,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

/** The time of step n on the clock both sides share. */
const at = (n: number) => new Date(Date.UTC(2026, 11, 20, 12, 0, 0) + n * 1000).toISOString();
const ts = (iso: string): TimestampLike => ({ seconds: Date.parse(iso) / 1000, nanoseconds: 0, toDate: () => new Date(iso) });

/** An in-memory Firestore whose writes commit at `now`. */
class FakeFirestore implements FsLike {
  docs = new Map<string, { data: Record<string, unknown>; updateTime: TimestampLike }>();
  now = 0;
  doc(path: string) {
    return path;
  }
  data(path: string) {
    return this.docs.get(path)?.data;
  }
  /** A write by an old app build. */
  native(path: string, data: Record<string, unknown> | null) {
    if (data === null) this.docs.delete(path);
    else this.docs.set(path, { data, updateTime: ts(at(this.now)) });
  }
  async runTransaction<T>(fn: (tx: FsTransaction) => Promise<T>): Promise<T> {
    const pending: (() => void)[] = [];
    const out = await fn({
      get: async (ref): Promise<FsSnapshot> => {
        const d = this.docs.get(ref as string);
        return { exists: !!d, data: () => (d ? { ...d.data } : undefined), updateTime: d?.updateTime };
      },
      set: (ref, data) => pending.push(() => this.native(ref as string, { ...data })),
      delete: (ref) => pending.push(() => this.docs.delete(ref as string)),
    });
    for (const p of pending) p();
    return out;
  }
}

describe("fsHeld of a missing document", () => {
  const missing: FsSnapshot = { exists: false, data: () => undefined };
  const t = (n: number) => normTime(at(n));
  const live: LedgerEntry = { path: "items/a", time: t(10), origin: "user:u1", hash: "h", deleted: false };
  test("the time comes from whichever ledger knows it", () => {
    assert.deepEqual(fsHeld(missing, undefined), { hash: "" }, "never seen");
    assert.equal(fsHeld(missing, live).time, "unknown");
    assert.equal(fsHeld(missing, undefined, live).time, "unknown", "only Flyerbase's ledger knows Firestore had it");
    assert.equal(fsHeld(missing, live, { ...live, sourceDeleted: t(20) }).time, t(20));
    assert.equal(fsHeld(missing, live, { ...live, sourceDeleted: t(5) }).time, "unknown", "a delete before the mirrored value is another one");
    assert.equal(fsHeld(missing, { ...live, deleted: true, hash: "" }).time, t(10));
    assert.equal(fsHeld(missing, live, { ...live, time: t(20), hash: "", deleted: true }).time, t(20), "a tombstone from before sourceDeleted");
    assert.equal(fsHeld(missing, live, { ...live, time: t(20), hash: "", deleted: true, sourceDeleted: "" }).time, "unknown", "a delete on Flyerbase");
  });
  test("a native write of the mirrored data has its own time", () => {
    const doc: FsSnapshot = { exists: true, data: () => ({ name: "x" }), updateTime: ts(at(20)) };
    const hash = fsHeld(doc, undefined).hash;
    assert.equal(fsHeld(doc, { ...live, hash }, undefined, ts(at(11))).time, t(20));
    assert.equal(fsHeld(doc, { ...live, hash }, undefined, ts(at(20))).time, t(10));
  });
});

describe("deletes against late changes", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let bridgeDb: Flyerbase;
  let userDb: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    bridgeDb = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    userDb = new Flyerbase({ url: emu.url, token: token({ sub: "u1", kind: "user", roles: [], emailVerified: true }) });
  });
  after(async () => emu?.stop());

  /** Both databases with one document, and the deliveries between them. */
  class World {
    fs = new FakeFirestore();
    version = 0;
    constructor(readonly path: string) {}
    /** A new bridge for each delivery: nothing may live in memory. */
    get reverse() {
      return new ReverseBridge({ db: bridgeDb, firestore: new FirestoreMirror({ firestore: this.fs, conflicts: bridgeDb }) });
    }
    /** A write by a new app build at step n; its event is delivered by the caller. */
    async flyerbase(data: Data | null, n: number): Promise<DocumentEvent> {
      this.fs.now = n;
      const r = data === null ? await userDb.doc(this.path).delete() : await userDb.doc(this.path).set(data);
      this.version = Math.max(this.version, r.version);
      return this.event(data, n, r.version, "user", "u1");
    }
    event(data: Data | null, n: number, version: number, authtype: string, authid: string): DocumentEvent {
      return {
        type: `dev.flyerbase.document.v1.${data === null ? "deleted" : "updated"}`,
        subject: `documents/${this.path}`,
        time: at(n),
        sequence: version,
        authtype,
        authid,
        data: data === null ? {} : { new: data },
      };
    }
    /** A write by an old app build at step n; returns its trigger's delivery. */
    firestore(data: Data | null, n: number): () => Promise<Outcome> {
      this.fs.now = n;
      this.fs.native(this.path, data);
      return () => this.forward(data, n);
    }
    async forward(data: Data | null, n: number): Promise<Outcome> {
      const res = await new Mirror({ db: bridgeDb }).apply({ path: this.path, data, time: at(n), origin: "user:old" });
      if (res.outcome !== "echo") this.version = Math.max(this.version, res.version);
      return res.outcome;
    }
    async deliver(e: DocumentEvent): Promise<Outcome> {
      try {
        return await this.reverse.handle(e);
      } catch (err) {
        if (err instanceof BlockedError) return "blocked";
        throw err;
      }
    }
    /** The event of a delete the bridge made on Flyerbase. */
    echoDelete(n: number) {
      return this.deliver(this.event(null, n, this.version, "workload", bridgeWorkload.slice("workload:".length)));
    }
    async sides() {
      return { firestore: this.fs.data(this.path), flyerbase: await latest(this.path) };
    }
    ledger = async () => (await latest(ledgerPath(this.path))) as unknown as LedgerEntry | undefined;
  }
  /** The document as the log has it, not as a lagging projection does. */
  const latest = async (path: string): Promise<Data | undefined> =>
    bridgeDb.runTransaction(async (tx) => {
      const s = await tx.get(bridgeDb.doc(path));
      tx.set(bridgeDb.doc("_mirror/read"), { path }); // makes the read count
      return s.data();
    }, { maxAttempts: 20 });
  const isBlocked = async (w: World, n: number) => (await latest(blockedPath(w.path, at(n)))) !== undefined;
  const gone = { firestore: undefined, flyerbase: undefined };

  for (const ledger of ["both ledgers", "no ledger in Firestore"] as const) {
    /** A document both sides hold, last written at step 10. */
    const start = async (path: string) => {
      const w = new World(path);
      if (ledger === "both ledgers") {
        assert.equal(await w.deliver(await w.flyerbase({ name: "ten" }, 10)), "applied");
      } else {
        await w.firestore({ name: "ten" }, 10)();
      }
      return w;
    };
    const p = ledger === "both ledgers" ? "items/ld-a" : "items/ld-b";

    test(`${ledger}: the late update arrives before the delete`, async () => {
      const w = await start(`${p}1`);
      const update = await w.flyerbase({ name: "fifteen" }, 15);
      const deleted = w.firestore(null, 20);
      assert.equal(await w.deliver(update), "blocked");
      assert.equal(await w.deliver(update), "blocked", "a second try");
      assert.equal(w.fs.data(w.path), undefined, "not brought back");
      assert.ok(await isBlocked(w, 15), "operators can see it");

      assert.equal(await deleted(), "applied");
      assert.equal(await w.echoDelete(21), "echo");
      assert.equal(await w.deliver(update), "conflict");
      assert.equal(await w.deliver(update), "conflict", "a duplicate");
      assert.equal(await deleted(), "duplicate");
      assert.deepEqual(await w.sides(), gone);
      assert.equal(await isBlocked(w, 15), false, "settled");
    });

    test(`${ledger}: the delete arrives before the late update`, async () => {
      const w = await start(`${p}2`);
      const update = await w.flyerbase({ name: "fifteen" }, 15);
      const deleted = w.firestore(null, 20);
      assert.equal(await deleted(), "conflict", "Flyerbase's write has no time in the ledger yet");
      assert.equal(await w.deliver(update), "conflict");
      assert.deepEqual(await w.sides(), gone);
      assert.equal(await w.echoDelete(21), "echo");
      assert.equal(await w.deliver(update), "conflict");
      assert.deepEqual(await w.sides(), gone);
    });

    for (const side of ["Flyerbase", "Firestore"] as const) {
      test(`${ledger}: created again on ${side} after the delete`, async () => {
        const w = await start(`${p}3${side}`);
        const update = await w.flyerbase({ name: "fifteen" }, 15);
        const deleted = w.firestore(null, 20);
        assert.equal(await w.deliver(update), "blocked");
        if (side === "Flyerbase") {
          const again = await w.flyerbase({ name: "again" }, 25);
          assert.equal(await w.deliver(again), "blocked", "the delete could still be later");
          assert.equal(await deleted(), "conflict");
          assert.equal(await w.deliver(update), "conflict");
          assert.equal(await w.deliver(again), "applied");
          assert.equal(await w.deliver(again), "duplicate");
        } else {
          const again = w.firestore({ name: "again" }, 25);
          assert.equal(await again(), "applied");
          assert.equal(await deleted(), "conflict");
          assert.equal(await w.deliver(update), "conflict");
        }
        assert.deepEqual(await w.sides(), { firestore: { name: "again" }, flyerbase: { name: "again" } });
        assert.equal(await isBlocked(w, 15), false);
        assert.equal(await isBlocked(w, 25), false);
      });
    }

    test(`${ledger}: deleted on both sides, then created again`, async () => {
      const w = await start(`${p}4`);
      const here = await w.flyerbase(null, 15);
      const there = w.firestore(null, 20);
      assert.equal(await w.deliver(here), "duplicate");
      const early = await w.flyerbase({ name: "seventeen" }, 17);
      assert.equal(await w.deliver(early), "blocked", "Firestore's delete is still not known");
      await there();
      await w.deliver(early);
      await w.echoDelete(21);
      assert.deepEqual(await w.sides(), gone);
      assert.equal(await w.deliver(await w.flyerbase({ name: "again" }, 25)), "applied");
      assert.deepEqual(await w.sides(), { firestore: { name: "again" }, flyerbase: { name: "again" } });
    });
  }

  test("a delete nothing hinted at is made good once it is known", async () => {
    // Created and deleted in Firestore before the bridge mirrored either.
    const w = new World("items/ld-c1");
    const created = w.firestore({ name: "ten" }, 10);
    const deleted = w.firestore(null, 20);
    assert.equal(await w.deliver(await w.flyerbase({ name: "fifteen" }, 15)), "applied");
    assert.equal(await deleted(), "applied");
    assert.equal(await created(), "conflict");
    await w.echoDelete(21);
    assert.deepEqual(await w.sides(), gone);
  });

  test("any order of deliveries ends at the latest change on both sides", async () => {
    let seed = Number(process.env.SEED ?? 1);
    const rand = (n: number) => {
      seed = (Math.imul(seed, 1103515245) + 12345) & 0x7fffffff;
      return (seed >> 8) % n;
    };
    const same = (a: Data | null, b: Data | undefined) => JSON.stringify(a ?? undefined) === JSON.stringify(b);
    const round = async (r: number) => {
      const w = new World(`items/ld-r${r}`);
      const log: string[] = [];
      const queue: { what: string; run: () => Promise<Outcome> }[] = [];
      let last: Data | null = null;
      let held = await latest(w.path);
      const deliver = async () => {
        const i = rand(queue.length);
        const d = queue[i];
        const out = await d.run();
        log.push(`${d.what}: ${out}`);
        if (out !== "blocked" && rand(4) > 0) queue.splice(i, 1); // else delivered again
        // A delete by the bridge has an event of its own.
        const now = await latest(w.path);
        if (held !== undefined && now === undefined) queue.push({ what: "echo of a delete", run: () => w.echoDelete(99) });
        held = now;
      };
      for (let n = 1; n <= 7; n++) {
        const data = rand(5) < 2 ? null : { name: `v${rand(3)}` };
        if (rand(2) === 0) {
          if (same(data, held)) continue; // changes nothing, so it is no change
          const e = await w.flyerbase(data, n);
          held = data ?? undefined;
          queue.push({ what: `flyerbase ${n} ${JSON.stringify(data)}`, run: () => w.deliver(e) });
        } else {
          if (same(data, w.fs.data(w.path))) continue;
          queue.push({ what: `firestore ${n} ${JSON.stringify(data)}`, run: w.firestore(data, n) });
        }
        last = data;
        while (queue.length > 0 && rand(3) === 0) await deliver();
      }
      for (let i = 0; queue.length > 0; i++) {
        assert.ok(i < 300, `round ${r} never settles:\n${log.join("\n")}`);
        await deliver();
      }
      const want = last ?? undefined;
      assert.deepEqual(await w.sides(), { firestore: want, flyerbase: want }, `round ${r}:\n${log.join("\n")}`);
    };
    for (let r = 0; r < Number(process.env.ROUNDS ?? 30); r++) await round(r);
  });
});

test("Firestore's own update times tell a native write of the same data", { skip: process.env.FIRESTORE_EMULATOR_HOST ? false : "set FIRESTORE_EMULATOR_HOST" }, async () => {
  const app = initializeApp({ projectId: `demo-late-${process.pid}` }, `late${process.pid}`);
  try {
    const fs = getFirestore(app);
    const m = new FirestoreMirror({ firestore: fs as unknown as FsLike });
    const change = (data: Data | null, n: number) => ({ path: "items/same", data, time: at(n), origin: "user:u1" });
    const ref = fs.doc("items/same");
    assert.equal((await m.apply(change({ name: "x" }, 10))).outcome, "applied");
    assert.equal((await m.apply(change({ name: "x" }, 10))).held.time, normTime(at(10)));
    await ref.delete();
    assert.equal((await m.apply(change({ name: "late" }, 11))).outcome, "blocked");
    assert.equal((await ref.get()).exists, false);
    await ref.set({ name: "x" });
    const res = await m.apply(change({ name: "late" }, 11));
    assert.notEqual(res.held.time, normTime(at(10)), "not the mirrored value any more");
    // A delete that is older than the native write leaves it alone; one
    // that came after a mirrored value removes it.
    await m.settleDelete("items/same", at(12));
    assert.equal((await ref.get()).exists, true);
    await ref.delete();
    await m.settleDelete("items/same", normTime(at(20)));
    assert.equal((await m.apply(change({ name: "late" }, 11))).outcome, "conflict");
    assert.equal((await m.apply(change({ name: "again" }, 25))).outcome, "applied");
    await m.settleDelete("items/same", normTime(at(30)));
    assert.equal((await ref.get()).exists, false);
  } finally {
    await deleteApp(app);
  }
});
