// Who made the Firestore write behind a mirrored event, however late a
// handler asks (#1038).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, type Data } from "@flyerbase/web";
import {
  Mirror,
  applyGroup,
  backfill,
  bridgeWorkload,
  changeFromEvent,
  eventCollection,
  groupRecordPath,
  ledgerPath,
  normTime,
  readCurrent,
  replayGroup,
  sourceOfEvent,
  sourceOfTrigger,
  type CommittedGroup,
  type DocumentEvent,
  type GroupMember,
  type GroupSource,
  type SourceContext,
  type WrittenEventLike,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

const source = "projects/demo/databases/(default)";
const start = Math.floor(Date.now() / 1000) * 1000 - 60_000;
const at = (n: number) => new Date(start + n * 1000).toISOString().replace(".000Z", ".000001Z");
const stamp = (n: number) => ({ seconds: Date.parse(at(n).replace(".000001", "")) / 1000, nanoseconds: 1000, toDate: () => new Date(at(n)) });

describe("where a mirrored change came from", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let userDb: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    userDb = new Flyerbase({ url: emu.url, token: token({ sub: "u1", kind: "user", roles: [], emailVerified: true }) });
  });
  after(async () => emu?.stop());

  /** A Firestore whose triggers the test delivers, and the events Flyerbase has for them. */
  class World implements GroupSource {
    docs = new Map<string, { data: Data; n: number }>();
    groups: CommittedGroup[] = [];
    events: DocumentEvent[] = [];
    constructor(readonly name: string) {}
    p = (id: string) => `items/or-${this.name}-${id}`;
    /** A new mirror each time: nothing may live in memory. */
    get mirror() {
      return new Mirror({ db, origins: { source } });
    }
    async manifests(path: string | undefined, from: string | undefined) {
      return this.groups.filter((g) => (path === undefined || g.paths.includes(path)) && (from === undefined || g.time >= normTime(from)));
    }
    async manifest(path: string, time: string) {
      return this.groups.find((g) => g.paths.includes(path) && g.time === normTime(time));
    }
    async getAll(paths: string[]): Promise<GroupMember[]> {
      return paths.map((path) => {
        const d = this.docs.get(path);
        return d ? { path, exists: true, data: d.data, updateTime: at(d.n) } : { path, exists: false };
      });
    }
    /** One Firestore commit by uid; returns its triggers' events. */
    commit(n: number, uid: string, writes: Record<string, Data | null>): WrittenEventLike[] {
      const ids = Object.keys(writes);
      for (const id of ids) {
        const d = writes[id];
        if (d) this.docs.set(this.p(id), { data: d, n });
        else this.docs.delete(this.p(id));
      }
      if (ids.length > 1) this.groups.push({ id: `${this.name}-${n}`, time: normTime(at(n)), paths: ids.map(this.p), deletes: ids.filter((id) => !writes[id]).map(this.p) });
      return ids.map((id) => ({
        id: `ce-${this.name}-${n}-${id}`, document: this.p(id), time: at(n), authType: "user", authId: uid,
        data: { after: { exists: writes[id] !== null, data: () => writes[id] ?? undefined, updateTime: stamp(n) } },
      }));
    }
    /** Runs fn and gives the document events it caused on Flyerbase. */
    async caused(ids: string[], fn: () => Promise<unknown>): Promise<Record<string, DocumentEvent>> {
      const read = () => Promise.all(ids.map((id) => db.runTransaction(async (tx) => {
        const s = await tx.get(db.doc(this.p(id)));
        tx.set(db.doc("_mirror/read"), { path: id }); // makes the read count
        return s;
      }, { maxAttempts: 20 })));
      const was = await read();
      await fn();
      const is = await read();
      const ledger = await Promise.all(ids.map((id) => readCurrent(db, ledgerPath(this.p(id)))));
      return Object.fromEntries(ids.flatMap((id, i) => {
        const [a, b] = [was[i], is[i]];
        if (a.exists === b.exists && a.version === b.version) return [];
        const e: DocumentEvent = {
          type: `dev.flyerbase.document.v1.${b.exists ? "updated" : "deleted"}`, subject: `documents/${this.p(id)}`, time: new Date().toISOString(),
          // A document that is gone has no version. Its ledger entry is from the same commit.
          sequence: b.exists ? b.version : ledger[i].version, authtype: "workload", authid: bridgeWorkload.split(":")[1], data: b.exists ? { new: b.data() as Data } : {},
        };
        return [[id, e]];
      }));
    }
    deliver = (e: WrittenEventLike, strict = false) => applyGroup(this, this.mirror, changeFromEvent(e), { strict });
  }
  const who = (c: SourceContext) => (c.actor.known ? `${c.actor.type}:${c.actor.id}` : "unknown");

  test("a late handler of an earlier update finds its own writer", async () => {
    const w = new World("late");
    const [alice] = w.commit(1, "alice", { a: { n: 1 } });
    const first = await w.caused(["a"], () => w.deliver(alice));
    const [bob] = w.commit(2, "bob", { a: { n: 2 } });
    const second = await w.caused(["a"], () => w.deliver(bob));
    const [carol] = w.commit(3, "carol", { a: null });
    const third = await w.caused(["a"], () => w.deliver(carol));
    await w.deliver(alice).catch(() => {}); // delivered again, after everything
    const got = await Promise.all([first.a, second.a, third.a].map((e) => sourceOfEvent(db, e)));
    assert.deepEqual(got.map(who), ["user:alice", "user:bob", "user:carol"]);
    assert.deepEqual(got.map((c) => [c.kind, c.eventId, c.time, c.executor, c.source]), [alice, bob, carol].map((e, i) => ["live", e.id, normTime(at(i + 1)), bridgeWorkload, source]));
    // The handler on Firebase has the same key, for each of them.
    assert.deepEqual(got.map((c) => c.key), [alice, bob, carol].map((e) => sourceOfTrigger(e, source).key));
    assert.equal(new Set(got.map((c) => c.key)).size, 3);
    assert.equal(who(sourceOfTrigger(alice, source)), "user:alice");
  });

  test("the same data written twice", async () => {
    const w = new World("same");
    const seen: string[] = [];
    for (const [n, uid] of [[1, "alice"], [2, "bob"], [3, "carol"]] as const) {
      const [e] = w.commit(n, uid, { a: n === 2 ? { n: 5 } : { n: 1 } });
      seen.push(who(await sourceOfEvent(db, (await w.caused(["a"], () => w.deliver(e))).a)));
    }
    assert.deepEqual(seen, ["user:alice", "user:bob", "user:carol"]);
  });

  for (const strict of [false, true]) {
    test(`a transaction is one commit, whichever trigger comes first (${strict ? "strict" : "default"})`, async () => {
      const w = new World(`tx${strict}`);
      const triggers = w.commit(1, "alice", { a: { n: 1 }, b: { n: 1 } });
      const ev = await w.caused(["a", "b"], () => w.deliver(triggers[1], strict));
      const [a, b] = await Promise.all([ev.a, ev.b].map((e) => sourceOfEvent(db, e)));
      assert.deepEqual([who(a), who(b), a.commit, b.commit], ["user:alice", "user:alice", w.groups[0].id, w.groups[0].id]);
      assert.deepEqual([a.eventId, b.eventId], [undefined, triggers[1].id]);
      assert.notEqual(a.key, b.key);
      await w.deliver(triggers[0], strict);
      const later = await sourceOfEvent(db, ev.a);
      assert.deepEqual(later, { ...a, eventId: triggers[0].id }, "nothing else changes once its own trigger came");
      assert.deepEqual([a.key, b.key], triggers.map((e) => sourceOfTrigger(e, source).key));
    });
  }

  test("strict: a member of another commit is unknown until its trigger comes", async () => {
    const w = new World("other");
    const first = w.commit(1, "alice", { a: { n: 1 }, b: { n: 1 }, c: { n: 1 } });
    const [bob] = w.commit(2, "bob", { b: { n: 2 } });
    const [carol] = w.commit(3, "carol", { c: null });
    const ev = await w.caused(["a", "b", "c"], () => w.deliver(first[1], true));
    assert.equal(ev.c, undefined, "it never was on Flyerbase");
    const b = await sourceOfEvent(db, ev.b);
    assert.deepEqual([who(b), b.time, b.kind], ["unknown", normTime(at(2)), "live"]);
    assert.match(b.actor.known ? "" : b.actor.reason, /has not been mirrored yet/);
    assert.equal(who(await sourceOfEvent(db, ev.a)), "user:alice");
    await w.deliver(bob, true);
    await w.deliver(carol, true);
    assert.equal(who(await sourceOfEvent(db, ev.b)), "user:bob");
  });

  test("strict: a delete that was found before its trigger", async () => {
    const w = new World("gone");
    const start = w.commit(1, "alice", { a: { n: 1 }, b: { n: 1 } });
    await w.deliver(start[0], true);
    const next = w.commit(2, "alice", { a: { n: 2 }, b: { n: 2 } });
    const [bob] = w.commit(3, "bob", { b: null });
    const ev = await w.caused(["a", "b"], () => w.deliver(next[0], true));
    const b = await sourceOfEvent(db, ev.b);
    assert.deepEqual([who(b), b.time], ["unknown", undefined], "nobody has said when");
    await w.deliver(bob, true);
    const known = await sourceOfEvent(db, ev.b);
    assert.deepEqual([who(known), known.time, known.key], ["user:bob", normTime(at(3)), sourceOfTrigger(bob, source).key]);

    // A client whose plain queries are from before bob's trigger, as a projection that lags the log gives them.
    let asked = 0;
    const lagged = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const q = String(input).endsWith("/v1/query") ? JSON.parse(String(init?.body)) : undefined;
      const res = await fetch(input, init);
      if (!q || !JSON.stringify(q).includes(eventCollection)) return res;
      asked++;
      return q.consistency === "strong" ? res : Response.json({ ...(await res.json()), documents: [] });
    }) as typeof fetch;
    const ldb = new Flyerbase({ url: emu.url, fetch: lagged, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    assert.deepEqual(await sourceOfEvent(ldb, ev.b), known);
    assert.equal(asked, 1);
  });

  test("a backfill, a repair and a replay say so", async () => {
    const w = new World("kinds");
    const fake = new FakeSource();
    fake.put(w.p("a"), { n: 1 }, 5);
    const ev = await w.caused(["a"], () => backfill({ name: "origins", source: { ...fakeOf(fake) }, mirror: w.mirror, collections: ["items"] }));
    const a = await sourceOfEvent(db, ev.a);
    assert.deepEqual([a.kind, who(a), a.time], ["backfill", "unknown", normTime("2026-12-20T10:00:05.000001Z")]);
    assert.match(a.actor.known ? "" : a.actor.reason, /backfill/);

    const rep = await w.caused(["b"], () => w.mirror.apply({ path: w.p("b"), data: { n: 1 }, time: at(6), origin: "reverse-repair", kind: "repair" }));
    const r = await sourceOfEvent(db, rep.b);
    assert.deepEqual([r.kind, who(r)], ["repair", "unknown"]);

    const n = 300;
    const many = w.commit(7, "alice", Object.fromEntries(Array.from({ length: n }, (_, i) => [`m${i}`, { n: i }])));
    await assert.rejects(w.deliver(many[0]));
    assert.ok((await db.doc(groupRecordPath("kinds-7")).get({ source: "server" })) !== undefined);
    const back = await w.caused(["m0", "m1"], () => replayGroup(w, w.mirror, "kinds-7", { split: true }));
    const [m0, m1] = await Promise.all([back.m0, back.m1].map((e) => sourceOfEvent(db, e)));
    assert.deepEqual([m0.kind, who(m0), m0.eventId], ["replay", "user:alice", many[0].id]);
    assert.deepEqual([m1.kind, who(m1), m1.eventId, m1.commit], ["replay", "user:alice", undefined, "kinds-7"]);
  });

  test("a write on Flyerbase is its own original, and one without a record is unknown", async () => {
    const w = new World("own");
    const { version } = await userDb.doc(w.p("a")).set({ n: 1 });
    const e: DocumentEvent = { type: "dev.flyerbase.document.v1.created", subject: `documents/${w.p("a")}`, time: at(9), sequence: version, authtype: "user", authid: "u1", data: { new: { n: 1 } } };
    const c = await sourceOfEvent(db, e);
    assert.deepEqual([who(c), c.kind, c.source, c.executor], ["user:u1", "live", "flyerbase", "user:u1"]);

    const old = new Mirror({ db });
    const [alice] = w.commit(1, "alice", { b: { n: 1 } });
    const before = await w.caused(["b"], () => old.apply(changeFromEvent(alice)));
    const [bob] = w.commit(2, "bob", { b: { n: 2 } });
    await w.deliver(bob);
    const [carol] = w.commit(3, "carol", { b: { n: 3 } });
    const after = await w.caused(["b"], () => old.apply(changeFromEvent(carol)));
    for (const ev of [before.b, after.b]) {
      const u = await sourceOfEvent(db, ev);
      assert.deepEqual([u.kind, who(u), u.time], ["unknown", "unknown", undefined]);
    }
  });

  test("each of 249 members is attributed", async () => {
    const w = new World("full");
    const ids = Array.from({ length: 249 }, (_, i) => `f${i}`);
    const triggers = w.commit(1, "alice", Object.fromEntries(ids.map((id, i) => [id, { n: i }])));
    const ev = await w.caused(["f0", "f248"], () => w.deliver(triggers[5]));
    for (const e of [ev.f0, ev.f248]) assert.equal(who(await sourceOfEvent(db, e)), "user:alice");
  });
});

const fakeOf = (f: FakeSource) => ({
  collections: (p?: string) => f.collections(p), page: (c: string, a: string | undefined, l: number) => f.page(c, a, l), ids: (c: string) => f.ids(c),
});
