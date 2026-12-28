// Strict groups: a reader on Flyerbase never sees part of a transaction,
// also when members changed again or triggers come out of order (#1040).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { deleteApp, initializeApp } from "firebase-admin/app";
import { FieldValue, Timestamp, getFirestore } from "firebase-admin/firestore";
import { Flyerbase, type Data } from "@flyerbase/web";
import {
  GroupError,
  Mirror,
  applyGroup,
  cutoverCheck,
  firestoreGroupSource,
  groupCollection,
  groupManifest,
  groupMetrics,
  groupRecordPath,
  ledgerPath,
  normTime,
  outstandingGroups,
  readCurrent,
  replayGroup,
  timestampString,
  type Change,
  type CommittedGroup,
  type GroupMember,
  type GroupOptions,
  type GroupRecord,
  type GroupSource,
  type LedgerEntry,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

const start = Date.now() - 3600_000;
const at = (n: number) => new Date(start + n * 1000).toISOString();

/** A Firestore with transactions: what each committed, its manifest, and the current documents. */
class Source implements GroupSource {
  docs = new Map<string, { data: Data; time: string }>();
  commits: { time: string; writes: Map<string, Data | null> }[] = [];
  groups: CommittedGroup[] = [];
  /** Runs once, after the next read of the documents. */
  afterRead?: () => void;
  constructor(readonly name: string) {}
  /** One transaction at step n; returns the changes its triggers deliver. */
  commit(n: number, writes: Record<string, Data | null>): Change[] {
    const time = normTime(at(n));
    const entries = Object.entries(writes);
    for (const [p, d] of entries) {
      if (d) this.docs.set(p, { data: d, time });
      else this.docs.delete(p);
    }
    this.commits.push({ time, writes: new Map(entries) });
    if (entries.length > 1) this.groups.push({ id: `${this.name}-${n}`, time, paths: entries.map(([p]) => p), deletes: entries.filter(([, d]) => !d).map(([p]) => p) });
    return entries.map(([path, data]) => ({ path, data, time: at(n), origin: "user:u1" }));
  }
  async manifest(path: string, time: string) {
    return this.groups.find((g) => g.time === time && g.paths.includes(path));
  }
  async manifests(path: string | undefined, after: string | undefined) {
    return this.groups.filter((g) => (path === undefined || g.paths.includes(path)) && (after === undefined || g.time >= after));
  }
  async getAll(paths: string[]): Promise<GroupMember[]> {
    const out = paths.map((path) => {
      const d = this.docs.get(path);
      return d ? { path, exists: true, data: d.data, updateTime: d.time } : { path, exists: false };
    });
    const then = this.afterRead;
    this.afterRead = undefined;
    then?.();
    return out;
  }
}

describe("strict groups", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  /** A trigger's delivery, on a new instance each time. */
  const deliver = (src: Source, c: Change, opts: GroupOptions = {}) => applyGroup(src, new Mirror({ db }), c, { strict: true, ...opts });

  /** What an independent reader sees of paths, with the source's time of each. */
  const read = (paths: string[]) =>
    db.runTransaction(async (tx) => {
      const out = new Map<string, { data: Data | undefined; time: string }>();
      for (const p of paths) {
        const data = (await tx.get(db.doc(p))).data();
        const l = (await tx.get(db.doc(ledgerPath(p)))).data() as LedgerEntry | undefined;
        out.set(p, { data, time: l?.time ?? "" });
      }
      tx.set(db.doc("_mirror/reader"), { path: "reader" }); // so that the reads are checked together
      return out;
    }, { maxAttempts: 30 });

  /** No transaction in scope may be visible in part. */
  const checkWhole = async (src: Source, paths: string[], log: string[] = []) => {
    const seen = await read(paths);
    for (const g of src.groups) {
      const members = g.paths.filter((p) => seen.has(p));
      const has = members.map((p) => seen.get(p)!.time >= g.time);
      assert.ok(has.every((h) => h === has[0]), `part of ${g.id} (${members.map((p, i) => `${p}:${has[i]}`).join(" ")}) after\n${log.join("\n")}`);
    }
    for (const [p, s] of seen) {
      if (/001Z$/.test(s.time)) { // gone, at a time its own trigger will bring
        assert.equal(s.data, undefined);
        continue;
      }
      const last = src.commits.filter((c) => c.writes.has(p) && c.time <= s.time).at(-1);
      assert.deepEqual(s.data, last?.writes.get(p) ?? undefined, `${p} at ${s.time}`);
    }
    return Object.fromEntries([...seen].map(([p, s]) => [p, s.data]));
  };

  const [h, d, x] = ["items/sg-h", "items/sg-d", "items/sg-x"];

  for (const first of ["the header's trigger", "the newer detail's trigger", "the older detail's trigger"] as const) {
    test(`a detail that changed again: ${first} runs first`, async () => {
      const name = `sg${first.length}`;
      const [hh, dd] = [`${h}${name}`, `${d}${name}`];
      const src = new Source(name);
      const [header, detail] = src.commit(10, { [hh]: { n: 1 }, [dd]: { n: 1 } });
      const [again] = src.commit(20, { [dd]: { n: 2 } });
      const order = { "the header's trigger": [header, again, detail], "the newer detail's trigger": [again, header, detail], "the older detail's trigger": [detail, again, header] }[first];
      for (const c of [...order, ...order]) {
        await deliver(src, c);
        assert.deepEqual(await checkWhole(src, [hh, dd]), { [hh]: { n: 1 }, [dd]: { n: 2 } });
      }
    });
  }

  test("without strict, a reader can see the header alone", async () => {
    const [hh, dd] = [`${h}loose`, `${d}loose`];
    const src = new Source("loose");
    const [header] = src.commit(10, { [hh]: { n: 1 }, [dd]: { n: 1 } });
    src.commit(20, { [dd]: { n: 2 } });
    await deliver(src, header, { strict: false });
    await assert.rejects(checkWhole(src, [hh, dd]), /part of/);
  });

  test("deleted and created again, and a member deleted since", async () => {
    const [hh, dd, xx] = [`${h}del`, `${d}del`, `${x}del`];
    const src = new Source("del");
    const a = src.commit(10, { [hh]: { n: 1 }, [dd]: { n: 1 }, [xx]: { n: 1 } });
    const b = src.commit(20, { [dd]: null, [xx]: { n: 2 } });
    const c = src.commit(30, { [dd]: { n: 3 } });
    const e = src.commit(40, { [xx]: null });
    // The oldest trigger first: the source's state of now, all of it.
    await deliver(src, a[0]);
    assert.deepEqual(await checkWhole(src, [hh, dd, xx]), { [hh]: { n: 1 }, [dd]: { n: 3 }, [xx]: undefined });
    for (const t of [e[0], b[1], c[0], b[0], a[2], a[1]]) {
      await deliver(src, t);
      await checkWhole(src, [hh, dd, xx]);
    }
    const l = (await readCurrent(db, ledgerPath(xx))).data() as unknown as LedgerEntry;
    assert.equal(l.time, normTime(at(40)), "the delete's own trigger brings its time");
  });

  test("a transaction that commits while the group is read", async () => {
    const [hh, dd, xx] = [`${h}race`, `${d}race`, `${x}race`];
    const src = new Source("race");
    const [header] = src.commit(10, { [hh]: { n: 1 }, [dd]: { n: 1 } });
    let late: Change[] = [];
    src.afterRead = () => (late = src.commit(20, { [dd]: { n: 2 }, [xx]: { n: 2 } }));
    await deliver(src, header);
    await checkWhole(src, [hh, dd, xx]);
    for (const t of late) await deliver(src, t);
    assert.deepEqual(await checkWhole(src, [hh, dd, xx]), { [hh]: { n: 1 }, [dd]: { n: 2 }, [xx]: { n: 2 } });
  });

  test("only the slice in scope has to be whole", async () => {
    const [hh, dd, xx] = [`${h}inc`, `${d}inc`, `${x}inc`];
    const src = new Source("inc");
    const [header] = src.commit(10, { [hh]: { n: 1 }, [dd]: { n: 1 }, [xx]: { n: 1 } });
    src.commit(20, { [xx]: { n: 2 }, [`${x}inc-other`]: { n: 2 } });
    const { results } = await deliver(src, header, { include: (p) => p !== xx });
    assert.equal(results.length, 2);
    assert.deepEqual(await checkWhole(src, [hh, dd]), { [hh]: { n: 1 }, [dd]: { n: 1 } });
    assert.equal((await readCurrent(db, xx)).exists, false);
  });

  test("groups that hang together and are too many are held back whole, and replayed", async () => {
    const src = new Source("chain");
    const p = (i: number) => `items/chain${i}`;
    const part = (from: number, n: number, v: number) => Object.fromEntries(Array.from({ length: n }, (_, i) => [p(from + i), { n: v }]));
    const a = src.commit(10, part(0, 200, 1));
    const b = src.commit(20, part(199, 100, 2)); // shares one document with the first
    for (const t of [a[0], b[5]]) await assert.rejects(deliver(src, t), (e) => e instanceof GroupError && e.reason === "too_large" && e.paths.length === 299);
    assert.equal((await readCurrent(db, p(0))).exists, false);
    const rec = (await readCurrent(db, groupRecordPath("chain-10"))).data() as unknown as GroupRecord;
    assert.deepEqual([rec.strict, rec.members], [true, 299]);

    const open = await outstandingGroups(src, db);
    assert.equal(open.count, 2);
    assert.equal(open.oldest, normTime(at(10)));
    assert.match(groupMetrics(open), new RegExp(`^firebase_groups_oldest_timestamp_seconds ${Math.floor((start + 10_000) / 1000)}$`, "m"));
    const check = () => cutoverCheck({ source: new FakeSource(), db, name: "chain", scope: ["items/none/docs", "items"], boundary: at(30), groups: src, lagSeconds: 0 });
    const blocked = await check();
    assert.equal(blocked.unresolved, 2);
    assert.equal(blocked.oldestGroup, normTime(at(10)));

    await assert.rejects(replayGroup(src, new Mirror({ db }), "chain-10"), GroupError);
    assert.equal((await replayGroup(src, new Mirror({ db }), "chain-10", { split: true })).length, 299);
    await replayGroup(src, new Mirror({ db }), "chain-20");
    assert.equal((await readCurrent(db, p(199))).get("n"), 2);
    const after = await outstandingGroups(src, db);
    assert.equal(after.count, 0, JSON.stringify(after));
    assert.match(groupMetrics(after), /^firebase_groups_oldest_timestamp_seconds 0$/m);
  });

  test("a change older than manifests are kept is no proof of a whole group", async () => {
    const src = new Source("old");
    const c: Change = { path: `${h}old`, data: null, time: new Date(Date.now() - 6.5 * 864e5).toISOString(), origin: "user:u1" };
    let id = "";
    await assert.rejects(deliver(src, c), (e) => e instanceof GroupError && e.reason === "unproven" && !!(id = e.group!));
    await assert.rejects(replayGroup(src, new Mirror({ db }), id), /not known any more/);
    const res = await replayGroup(src, new Mirror({ db }), id, { split: true });
    assert.deepEqual(res.map((r) => r.outcome), ["applied"]);
    const l = (await readCurrent(db, ledgerPath(c.path))).data() as unknown as LedgerEntry;
    assert.equal(l.time, normTime(c.time));
  });

  test("a group nobody has delivered yet is outstanding", async () => {
    const src = new Source("undelivered");
    const [first] = src.commit(10, { [`${h}un`]: { n: 1 }, [`${d}un`]: { n: 1 } });
    src.commit(20, { [`${x}un`]: { n: 1 } });
    assert.deepEqual((await outstandingGroups(src, db)).groups.map((g) => g.id), ["undelivered-10"]);
    assert.equal((await outstandingGroups(src, db, { since: at(11) })).count, 0);
    assert.equal((await outstandingGroups(src, db, { include: () => false })).count, 0);
    await deliver(src, first);
    assert.equal((await outstandingGroups(src, db)).count, 0);
  });

  test("a list that lags behind has no settled group", async () => {
    const src = new Source("lag");
    const [first] = src.commit(10, { [`${h}lag`]: { n: 1 }, [`${d}lag`]: { n: 1 } });
    const record = { group: "lag-settled", reason: "too_large", time: normTime(at(5)) };
    await deliver(src, first);
    // A client whose plain reads and queries are from before the delivery, with a record that is gone since.
    const stale = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    const doc = stale.doc.bind(stale);
    const collection = stale.collection.bind(stale);
    stale.doc = (path) => {
      const ref = doc(path);
      const get = ref.get.bind(ref);
      return Object.assign(ref, { get: async (o?: Parameters<typeof get>[0]) => (o?.minVersion ? get(o) : { exists: false, version: 0, data: (): undefined => undefined }) });
    };
    stale.collection = (path) => {
      const c = collection(path);
      const docs = [{ path: groupRecordPath("lag-settled"), data: () => record }];
      const q = { where: () => q, limit: () => q, get: async () => ({ docs, size: 1 }) };
      return Object.assign(c, q) as unknown as typeof c;
    };
    assert.deepEqual((await outstandingGroups(src, stale)).groups, []);
  });

  test("a reader between any two deliveries, in any order", async () => {
    let seed = Number(process.env.SEED ?? 1);
    const rand = (n: number) => {
      seed = (Math.imul(seed, 1103515245) + 12345) & 0x7fffffff;
      return (seed >> 8) % n;
    };
    for (let r = 0; r < Number(process.env.ROUNDS ?? 25); r++) {
      const src = new Source(`r${r}`);
      const paths = [0, 1, 2, 3].map((i) => `items/sgr${r}-${i}`);
      const log: string[] = [];
      const queue: { what: string; c: Change }[] = [];
      const step = async () => {
        const i = rand(queue.length);
        const { what, c } = queue[i];
        log.push(`deliver ${what}`);
        await deliver(src, c);
        if (rand(5) > 0) queue.splice(i, 1);
        await checkWhole(src, paths, log);
      };
      for (let n = 1; n <= 6; n++) {
        const writes: Record<string, Data | null> = {};
        for (let k = rand(3) + 1; k > 0; k--) {
          const p = paths[rand(paths.length)];
          writes[p] = src.docs.has(p) && rand(4) === 0 ? null : { n: n * 10 + k };
        }
        const commit = () => {
          log.push(`commit ${n} ${JSON.stringify(writes)}`);
          for (const c of src.commit(n, writes)) queue.push({ what: `${c.path} of ${n}`, c });
        };
        if (queue.length > 0 && rand(3) === 0) {
          src.afterRead = commit; // in the middle of a delivery
          await step();
          if (src.afterRead) { src.afterRead = undefined; commit(); }
        } else commit();
        while (queue.length > 0 && rand(3) === 0) await step();
      }
      while (queue.length > 0) await step();
      const end = await checkWhole(src, paths, log);
      for (const p of paths) assert.deepEqual(end[p], src.docs.get(p)?.data, `${p} at the end of\n${log.join("\n")}`);
    }
  });

  test("against the Firestore emulator", { skip: process.env.FIRESTORE_EMULATOR_HOST ? false : "set FIRESTORE_EMULATOR_HOST" }, async () => {
    const app = initializeApp({ projectId: `demo-strict-${process.pid}` }, `strict${process.pid}`);
    try {
      const fs = getFirestore(app);
      const source = firestoreGroupSource(fs as never, (t) => Timestamp.fromDate(t));
      const [hh, dd, xx] = ["items/fs-h", "items/fs-d", "items/fs-x"].map((p) => fs.doc(p));
      const commit = async (writes: [typeof hh, Data | null][]) => {
        const b = fs.batch();
        for (const [ref, data] of writes) if (data) b.set(ref, data); else b.delete(ref);
        const m = groupManifest(writes.map(([ref, data]) => ({ path: ref.path, deleted: !data })), FieldValue.serverTimestamp(), Timestamp.fromMillis(Date.now() + 7 * 864e5));
        if (m) b.set(fs.collection(groupCollection).doc(), m);
        const [res] = await b.commit();
        return writes.map(([ref, data]): Change => ({ path: ref.path, data, time: timestampString(res.writeTime), origin: "user:u1" }));
      };
      const a = await commit([[hh, { n: 1 }], [dd, { n: 1 }]]);
      const b = await commit([[dd, { n: 2 }], [xx, { n: 2 }]]);
      const c = await commit([[xx, null]]);
      const mirror = new Mirror({ db });
      assert.equal((await outstandingGroups(source, db)).count, 2);
      const { group } = await applyGroup(source, mirror, a[0], { strict: true });
      assert.ok(group);
      const seen = async () => Object.fromEntries([...(await read([hh.path, dd.path, xx.path]))].map(([p, s]) => [p, s.data]));
      const want = { [hh.path]: { n: 1 }, [dd.path]: { n: 2 }, [xx.path]: undefined };
      assert.deepEqual(await seen(), want);
      for (const t of [...c, ...b, ...a]) await applyGroup(source, mirror, t, { strict: true });
      assert.deepEqual(await seen(), want);
      assert.equal((await outstandingGroups(source, db)).count, 0);
    } finally {
      await deleteApp(app);
    }
  });
});
