// Transactions on the way back to Firestore: a reader there never sees part of
// one, whatever order the events come in (#1041).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { isDeepStrictEqual } from "node:util";
import { deleteApp, initializeApp } from "firebase-admin/app";
import { getFirestore, type Firestore } from "firebase-admin/firestore";
import { Flyerbase, FlyerbaseError, type Data } from "@flyerbase/web";
import {
  BlockedError,
  FirestoreMirror,
  Mirror,
  ReverseBridge,
  blockedPath,
  bridgeWorkload,
  eventFromHTTP,
  flyerbaseCommits,
  groupRecordPath,
  ledgerPath,
  maxReverseGroupMembers,
  outstandingGroups,
  readCurrent,
  replayGroup,
  type Commit,
  type CommitSource,
  type DocumentEvent,
  type FsLike,
  type FsSnapshot,
  type FsTransaction,
  type GroupRecord,
  type LedgerEntry,
  type Outcome,
  type TimestampLike,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const at = (n: number) => new Date(Date.UTC(2026, 11, 20, 12, 0, 0) + n * 1000).toISOString();
const ts = (iso: string): TimestampLike => ({ seconds: Date.parse(iso) / 1000, nanoseconds: 0, toDate: () => new Date(iso) });

/** An in-memory Firestore; its readers look between transactions. */
class FakeFirestore implements FsLike {
  docs = new Map<string, { data: Record<string, unknown>; updateTime: TimestampLike }>();
  now = 0;
  doc(path: string) {
    return path;
  }
  data(path: string) {
    return this.docs.get(path)?.data;
  }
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

test("a transaction's id and size come with the event over HTTP", () => {
  const h = { "ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/items/a", "ce-time": at(1), "flyerbase-stream-sequence": "7" };
  const e = eventFromHTTP({ ...h, "ce-transactionid": "tx1", "ce-transactionsize": "3" }, "{}");
  assert.deepEqual([e.transactionid, e.transactionsize, e.sequence], ["tx1", 3, "7"]);
  assert.equal(eventFromHTTP(h, "{}").transactionsize, undefined);
  assert.throws(() => eventFromHTTP({ ...h, "ce-transactionsize": "three" }, "{}"), /not a number/);
});

describe("flyerbaseCommits", () => {
  const over = (answer: (path: string) => unknown) => {
    const asked: string[] = [];
    const db = { request: async (_: string, p: string) => (asked.push(p), answer(p)) } as unknown as Flyerbase;
    return { asked, commits: flyerbaseCommits(db) };
  };
  const tx = (version: number, path = "items/a") => ({ transactionId: `t${version}`, size: 1, complete: true, time: at(version), authtype: "user", authid: "u1", writes: [{ path, version }] });
  test("reads every page, and passes on that older ones are lost", async () => {
    const { asked, commits } = over((p) => (p.includes("after=4&") ? { transactions: [tx(5), tx(6)], more: true, lost: true } : { transactions: [tx(9)], more: false }));
    const got = await commits.commits("items/a", 4);
    assert.deepEqual([got.lost, got.commits.map((c) => c.transactionId), got.commits[0].origin], [true, ["t5", "t6", "t9"], "user:u1"]);
    assert.deepEqual(asked.map((p) => new URL(p, "http://x").searchParams.get("after")), ["4", "6"]);
  });
  test("says what to do when the server is too old", async () => {
    for (const e of [new SyntaxError("404 page not found"), new FlyerbaseError(404, "not found")]) {
      await assert.rejects(over(() => { throw e; }).commits.commits("items/a", 0), /upgrade the data service/);
    }
  });
});

describe("groups on the way back", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let bridgeDb: Flyerbase;
  let userDb: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    bridgeDb = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    userDb = new Flyerbase({ url: emu.url, token: token({ sub: "u1", kind: "user", roles: [], emailVerified: true }) });
  });
  after(async () => emu?.stop());

  /** Flyerbase with its log, Firestore, and the events between them. */
  class World implements CommitSource {
    fs = new FakeFirestore();
    log: (Commit & { values: Map<string, Data | null> })[] = [];
    /** Runs once in the middle of a delivery. */
    midway?: () => Promise<unknown>;
    lost = false;
    include?: (path: string) => boolean;
    constructor(readonly name: string) {}

    p(id: string) {
      return `items/rg-${this.name}-${id}`;
    }
    async commits(path: string, from: number) {
      const out = this.log.filter((c) => c.writes.some((w) => w.path === path && w.version > from));
      const m = this.midway;
      this.midway = undefined;
      await m?.();
      return { commits: out, lost: this.lost };
    }
    /** A new bridge for each delivery: nothing may live in memory. */
    bridge(firestore: FsLike = this.fs) {
      return new ReverseBridge({ db: bridgeDb, atomicGroups: { commits: this, include: this.include }, firestore: new FirestoreMirror({ firestore, conflicts: bridgeDb }) });
    }
    /** One commit by a new app build at step n; the caller delivers its events. */
    async commit(n: number, writes: Record<string, Data | null>): Promise<DocumentEvent[]> {
      const batch = userDb.batch();
      for (const [id, d] of Object.entries(writes)) if (d) batch.set(userDb.doc(this.p(id)), d); else batch.delete(userDb.doc(this.p(id)));
      const res = await batch.commit();
      return this.record(n, Object.entries(writes).map(([id, d], i) => ({ path: this.p(id), data: d, version: res.writes[i].version })), "user", "u1");
    }
    record(n: number, writes: { path: string; data: Data | null; version: number }[], authtype: string, authid: string): DocumentEvent[] {
      const id = writes.length > 1 ? `${this.name}-${n}` : "";
      this.log.push({
        transactionId: id, complete: true, time: at(n), origin: `${authtype}:${authid}`,
        writes: writes.map(({ path, version }) => ({ path, version })), values: new Map(writes.map((w) => [w.path, w.data])),
      });
      return writes.map((w) => ({
        type: `dev.flyerbase.document.v1.${w.data === null ? "deleted" : "updated"}`, subject: `documents/${w.path}`, time: at(n), sequence: w.version, authtype, authid,
        transactionid: id || undefined, data: w.data === null ? {} : { new: w.data },
      }));
    }
    /** A write by an old app build at step n; returns its trigger's delivery, which gives the echo's events. */
    firestore(id: string, data: Data | null, n: number) {
      this.fs.now = n;
      this.fs.native(this.p(id), data);
      return async () => {
        const res = await new Mirror({ db: bridgeDb }).apply({ path: this.p(id), data, time: at(n), origin: "user:old" });
        const [type, sub] = bridgeWorkload.split(":");
        return res.outcome === "applied" ? this.record(n, [{ path: this.p(id), data, version: res.version }], type, sub) : [];
      };
    }
    async deliver(e: DocumentEvent, now = 1000): Promise<Outcome | "waits"> {
      this.fs.now = now;
      try {
        return await this.bridge().handle(e);
      } catch (err) {
        if (err instanceof BlockedError) return "waits";
        throw err;
      }
    }
    /** What a reader of Firestore sees: documents by id. */
    sees(...ids: string[]) {
      return Object.fromEntries(ids.map((id) => [id, this.fs.data(this.p(id))]));
    }
    /** Fails if Firestore has a document of one commit without the others. */
    whole(ids: string[], log: string[] = []) {
      const has = new Map(ids.map((id) => [this.p(id), (this.fs.data(ledgerPath(this.p(id))) as LedgerEntry | undefined)?.version ?? 0]));
      for (const c of this.log) {
        const ws = c.writes.filter((w) => has.has(w.path));
        const seen = ws.filter((w) => has.get(w.path)! >= w.version);
        assert.ok(seen.length === 0 || seen.length === ws.length, `part of ${c.transactionId || c.time}: ${seen.map((w) => w.path)}\n${log.join("\n")}`);
        for (const w of ws) if (has.get(w.path) === w.version) assert.deepEqual(this.fs.data(w.path), c.values.get(w.path) ?? undefined, w.path);
      }
    }
  }

  test("a create and a delete, in reverse order, with a duplicate and a restart", async () => {
    const w = new World("pair");
    const first = await w.commit(10, { old: { n: 1 } });
    assert.equal(await w.deliver(first[0]), "applied");
    const [created, deleted] = await w.commit(20, { new: { n: 2 }, old: null });
    assert.equal(await w.deliver(deleted), "applied");
    assert.deepEqual(w.sees("old", "new"), { old: undefined, new: { n: 2 } });
    assert.equal(await w.deliver(deleted), "duplicate");
    assert.equal(await w.deliver(created), "duplicate");
    const l = w.fs.data(ledgerPath(w.p("new"))) as unknown as LedgerEntry;
    assert.deepEqual([l.version, l.origin], [created.sequence, "user:u1"]);
    // Flyerbase's ledger has both, so a later write in Firestore wins.
    for (const e of [created, deleted]) assert.ok((await readCurrent(bridgeDb, ledgerPath(e.subject.slice("documents/".length)))).exists);
  });

  test("a member that has changed again brings its other transactions along", async () => {
    const w = new World("again");
    const a = await w.commit(10, { h: { n: 1 }, d: { n: 1 } });
    const b = await w.commit(20, { d: { n: 2 }, x: { n: 2 } });
    const c = await w.commit(30, { d: { n: 3 } });
    assert.equal(await w.deliver(c[0]), "applied");
    assert.deepEqual(w.sees("h", "d", "x"), { h: { n: 1 }, d: { n: 3 }, x: { n: 2 } });
    for (const e of [...b, ...a, ...c]) assert.equal(await w.deliver(e), "duplicate");
    const bad = await bridgeDb.collection("_mirror_conflicts").where("path", "==", w.p("d")).get();
    assert.equal(bad.size, 0, "nothing was lost, so nothing is on record");
  });

  test("a document that isn't mirrored back is not waited for", async () => {
    const w = new World("scope");
    w.include = (p) => !p.endsWith("other");
    const [a] = await w.commit(10, { a: { n: 1 }, b: { n: 1 }, other: { n: 1 } });
    assert.equal(await w.deliver(a), "applied");
    assert.deepEqual(w.sees("a", "b", "other"), { a: { n: 1 }, b: { n: 1 }, other: undefined });
  });

  test("a member deleted in Firestore holds the whole group back until the time is known", async () => {
    const w = new World("held");
    for (const e of await w.commit(10, { a: { n: 1 }, b: { n: 1 } })) await w.deliver(e);
    const [a, b, c] = await w.commit(20, { a: { n: 2 }, b: { n: 2 }, c: { n: 2 } });
    const trigger = w.firestore("b", null, 25);
    for (const e of [a, c, c]) assert.equal(await w.deliver(e), "waits");
    assert.deepEqual(w.sees("a", "b", "c"), { a: { n: 1 }, b: undefined, c: undefined });
    assert.ok((await readCurrent(bridgeDb, blockedPath(w.p("b"), at(20)))).exists, "on record for the member that waits");
    assert.equal(await w.deliver(b), "waits");
    const echoes = await trigger();
    for (const e of echoes) await w.deliver(e);
    assert.equal(await w.deliver(c), "applied");
    assert.equal(await w.deliver(a), "duplicate");
    assert.equal(await w.deliver(b), "conflict");
    assert.deepEqual(w.sees("a", "b", "c"), { a: { n: 2 }, b: undefined, c: { n: 2 } });
    assert.equal((await readCurrent(bridgeDb, blockedPath(w.p("b"), at(20)))).exists, false);
  });

  test("a later write in Firestore stays, and the others still come", async () => {
    const w = new World("later");
    for (const e of await w.commit(10, { a: { n: 1 }, b: { n: 1 } })) await w.deliver(e);
    const [a, b] = await w.commit(20, { a: { n: 2 }, b: { n: 2 } });
    w.firestore("b", { n: 25 }, 25);
    assert.equal(await w.deliver(a), "applied");
    assert.deepEqual(w.sees("a", "b"), { a: { n: 2 }, b: { n: 25 } });
    assert.equal(await w.deliver(b), "conflict");
    assert.deepEqual((await readCurrent(bridgeDb, w.p("b"))).data(), { n: 25 }, "Flyerbase takes it over");
  });

  test("documents mirrored to Flyerbase before don't come along", async () => {
    const w = new World("forward");
    for (const id of ["a", "b"]) await w.firestore(id, { n: 1 }, 5)();
    w.log[0].writes.push(w.log[1].writes[0]); // both in one Firestore transaction
    const [a] = await w.commit(20, { a: { n: 2 } });
    let asked: string[] = [];
    const commits = w.commits.bind(w);
    w.commits = async (p, from) => (asked.push(p), commits(p, from));
    assert.equal(await w.deliver(a), "applied");
    assert.deepEqual([...new Set(asked)], [w.p("a")]);
  });

  test("what hangs together and is too large is on record, and replayed", async () => {
    const w = new World("big");
    const part = (from: number, n: number, v: number) => Object.fromEntries(Array.from({ length: n }, (_, i) => [String(from + i), { n: v }]));
    const a = await w.commit(10, part(0, 300, 1));
    await w.commit(20, part(299, 300, 2)); // shares one document with the first
    assert.equal(await w.deliver(a[0]), "blocked");
    assert.equal(w.fs.data(w.p("0")), undefined, "nothing of it is written");
    const id = "reverse-big-10";
    const rec = (await readCurrent(bridgeDb, groupRecordPath(id))).data() as unknown as GroupRecord;
    assert.deepEqual([rec.reason, rec.reverse, rec.members, rec.limit], ["too_large", true, 599, maxReverseGroupMembers]);
    const none = { manifests: async () => [], manifest: async () => undefined, getAll: async () => [] };
    assert.ok((await outstandingGroups(none, bridgeDb)).groups.some((g) => g.id === id), "a cutover check finds it");
    await assert.rejects(replayGroup(none, new Mirror({ db: bridgeDb }), id), /ReverseBridge.replay/);
    await assert.rejects(w.bridge().replay(id), /at most 500/);
    assert.equal((await w.bridge().replay(id, { split: true })).length, 599);
    w.whole(["0", "298", "299", "598"]);
    assert.equal((await readCurrent(bridgeDb, groupRecordPath(id))).exists, false);
  });

  test("a transaction the log doesn't have whole any more is on record", async () => {
    const w = new World("gone");
    const [a] = await w.commit(10, { a: { n: 1 }, b: { n: 1 } });
    w.log[0].complete = false;
    w.log[0].writes.pop();
    assert.equal(await w.deliver(a), "blocked");
    assert.equal(w.fs.data(w.p("a")), undefined);
    await w.bridge().replay("reverse-gone-10", { split: true });
    assert.deepEqual(w.sees("a", "b"), { a: { n: 1 }, b: undefined });

    // A log that is too short matters only for a document nobody has mirrored.
    const v = new World("short");
    await v.firestore("a", { n: 1 }, 5)();
    v.log = [];
    v.lost = true;
    const [known] = await v.commit(10, { a: { n: 2 } });
    const [unknown] = await v.commit(11, { b: { n: 2 } });
    assert.deepEqual([await v.deliver(known), await v.deliver(unknown)], ["applied", "blocked"]);
  });

  test("with the commits from Flyerbase's own log", async () => {
    const real = flyerbaseCommits(bridgeDb);
    const fs = new FakeFirestore();
    const bridge = () => new ReverseBridge({ db: bridgeDb, atomicGroups: true, firestore: new FirestoreMirror({ firestore: fs, conflicts: bridgeDb }) });
    const p = (id: string) => `items/rg-real-${id}`;
    const commit = async (writes: Record<string, Data | null>) => {
      const batch = userDb.batch();
      for (const [id, d] of Object.entries(writes)) if (d) batch.set(userDb.doc(p(id)), d); else batch.delete(userDb.doc(p(id)));
      const res = await batch.commit();
      const id = Object.keys(writes)[0];
      const { commits } = await real.commits(p(id), res.writes[0].version - 1);
      const c = commits[0];
      assert.deepEqual(c.writes.map((w) => [w.path, w.version]), res.writes.map((w) => [w.path, w.version]));
      assert.deepEqual([c.complete, c.origin], [true, "user:u1"]);
      return Object.entries(writes).map(([id, d], i): DocumentEvent => ({
        type: `dev.flyerbase.document.v1.${d ? "updated" : "deleted"}`, subject: `documents/${p(id)}`, time: c.time, sequence: res.writes[i].version,
        authtype: "user", authid: "u1", transactionid: c.transactionId, data: d ? { new: d } : {},
      }));
    };
    const has = (...ids: string[]) => ids.map((id) => (fs.data(p(id)) as { n: number } | undefined)?.n);
    // Mirrored from Firestore before, so nothing older belongs to it.
    fs.now = 1;
    fs.native(p("d"), { n: 0 });
    await new Mirror({ db: bridgeDb }).apply({ path: p("d"), data: { n: 0 }, time: at(1), origin: "user:old" });
    fs.now = 1000;
    const a = await commit({ h: { n: 1 }, d: { n: 1 } });
    const b = await commit({ d: null, x: { n: 2 } });
    const c = await commit({ x: { n: 3 }, y: { n: 3 } });
    assert.equal(await bridge().handle(b[0]), "applied");
    assert.deepEqual(has("h", "d", "x", "y"), [1, undefined, 3, 3]);
    for (const e of [...c, ...a, ...b]) assert.equal(await bridge().handle(e), "duplicate");

    // More commits than a page holds.
    let last: DocumentEvent[] = [];
    await commit({ many: { n: 0 }, z: { n: 1 } });
    for (let n = 1; n <= 130; n++) last = [{ ...last[0], sequence: (await userDb.doc(p("many")).set({ n })).version }];
    const { commits, lost } = await real.commits(p("many"), 0);
    assert.deepEqual([commits.length, lost], [131, false]);
    const e: DocumentEvent = { type: "dev.flyerbase.document.v1.updated", subject: `documents/${p("many")}`, time: commits[130].time, sequence: last[0].sequence, authtype: "user", authid: "u1", data: { new: { n: 130 } } };
    assert.equal(await bridge().handle(e), "applied");
    assert.deepEqual(has("many", "z"), [130, 1]);
  });

  test("a reader between any two deliveries, in any order", async () => {
    let seed = Number(process.env.SEED ?? 1);
    const rand = (n: number) => {
      seed = (Math.imul(seed, 1103515245) + 12345) & 0x7fffffff;
      return (seed >> 8) % n;
    };
    const ids = ["0", "1", "2", "3"];
    for (let r = 0; r < Number(process.env.ROUNDS ?? 20); r++) {
      const w = new World(`r${r}`);
      const log: string[] = [];
      const queue: DocumentEvent[] = [];
      const have = new Map<string, Data | null>();
      const step = async () => {
        const i = rand(queue.length);
        const e = queue[i];
        log.push(`deliver ${e.subject} of ${e.time}: ${await w.deliver(e)}`);
        if (rand(5) > 0) queue.splice(i, 1);
        w.whole(ids, log);
      };
      for (let n = 1; n <= 6; n++) {
        const writes: Record<string, Data | null> = {};
        for (let k = rand(3) + 1; k > 0; k--) {
          const id = ids[rand(4)];
          writes[id] = have.get(id) && rand(4) === 0 ? null : { n: n * 10 + k };
        }
        const commit = async () => {
          for (const [id, d] of Object.entries(writes)) have.set(id, d);
          log.push(`commit ${n} ${JSON.stringify(writes)}`);
          queue.push(...(await w.commit(n, writes)));
        };
        if (queue.length > 0 && rand(3) === 0) {
          w.midway = commit;
          await step();
          if (w.midway) { w.midway = undefined; await commit(); }
        } else await commit();
        while (queue.length > 0 && rand(3) === 0) await step();
      }
      while (queue.length > 0) await step();
      for (const id of ids) assert.deepEqual(w.fs.data(w.p(id)), have.get(id) ?? undefined, `${id} at the end of\n${log.join("\n")}`);
    }
  });

  test("an independent reader of the Firestore emulator", { skip: process.env.FIRESTORE_EMULATOR_HOST ? false : "set FIRESTORE_EMULATOR_HOST" }, async () => {
    const app = initializeApp({ projectId: `demo-reverse-${process.pid}` }, `reverse${process.pid}`);
    try {
      const fs: Firestore = getFirestore(app);
      const w = new World("fsemu");
      const refs = ["a", "b"].map((id) => fs.doc(w.p(id)));
      const seen = new Set<string>();
      let reading = true;
      // The emulator, unlike Firestore, can return a commit's first document from before it
      // and the second from after it: with getAll, with a query and in a read-only transaction.
      // A transaction that could write is right, but holds locks that a delivery waits for. So
      // read twice: what is the same both times was there together in between.
      const look = async () => (await fs.getAll(...refs)).map((s) => ({ n: s.data()?.n ?? null, at: s.updateTime?.valueOf() ?? null }));
      const read = async () => {
        const one = await look();
        if (isDeepStrictEqual(one, await look())) seen.add(JSON.stringify(one.map((d) => d.n)));
      };
      const reader = (async () => {
        while (reading) await read();
      })();
      const events: DocumentEvent[] = [];
      for (let n = 1; n <= 8; n++) events.push(...(await w.commit(n, { a: { n }, b: n % 3 === 0 ? null : { n } })));
      // All at once, twice, the latest first.
      // On a slow machine the emulator gives up on a lock (ABORTED), and a delivery that
      // fails is made again, as Eventarc does.
      const deliver = async (e: DocumentEvent) => {
        for (let left = 5; ; left--) {
          try {
            return await w.bridge(fs as unknown as FsLike).handle(e);
          } catch (err) {
            if ((err as { code?: number }).code !== 10 || left === 0) throw err;
          }
        }
      };
      try {
        await Promise.all([...events, ...events].reverse().map(deliver));
      } finally {
        reading = false;
        await reader;
      }
      await read();
      assert.ok(seen.has("[8,8]"), [...seen].join(" "));
      for (const s of seen) {
        const [a, b] = JSON.parse(s) as (number | null)[];
        assert.ok(b === a || (b === null && a! % 3 === 0), `a reader saw a at ${a} and b at ${b}`);
      }
    } finally {
      await deleteApp(app);
    }
  });
});
