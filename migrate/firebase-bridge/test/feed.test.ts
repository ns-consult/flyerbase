// The feed of Firestore writes: every transition stays, whatever order the
// triggers run in (#1039).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, Timestamp, type Data } from "@flyerbase/web";
import {
  Mirror,
  applyGroup,
  beforeOf,
  beforeOmitted,
  changeFromEvent,
  checkFeed,
  checkHandoff,
  eventCollection,
  handledBy,
  normTime,
  pruneRecords,
  readCurrent,
  sourceOfTrigger,
  transitionOf,
  transitions,
  type DocumentEvent,
  type Transition,
  type WrittenEventLike,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const source = "projects/demo/databases/(default)";
const start = Math.floor(Date.now() / 1000) * 1000 - 3600_000;
/** Each test has a hundred seconds of its own. */
let slot = 0;

describe("the feed of source writes", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  const reverse = "service_account:reverse@acme";
  class World {
    readonly base = start + 100_000 * slot++;
    docs = new Map<string, { data: Data; n: number }>();
    at = (n: number) => new Date(this.base + n * 1000).toISOString().replace(".000Z", ".000001Z");
    stamp = (n: number) => ({ seconds: this.base / 1000 + n, nanoseconds: 1000, toDate: () => new Date(this.at(n)) });
    p = (id: string) => `items/fd-${this.base}-${id}`;
    range = { since: this.at(0), until: this.at(99) };
    /** A new mirror each time: nothing may live in memory. */
    mirror(since = this.at(0)) {
      return new Mirror({ db, ignoreOrigins: [reverse], origins: { source, feed: { since } } });
    }
    /** A Firestore write at second n, and its trigger's event. */
    write(n: number, id: string, data: Data | null, by = "user:u1"): WrittenEventLike {
      const path = this.p(id);
      const was = this.docs.get(path);
      if (data) this.docs.set(path, { data, n }); else this.docs.delete(path);
      const [authType, authId] = by.split(":");
      return {
        id: `ce-${n}-${id}`, document: path, time: this.at(n), authType, authId,
        data: {
          before: { exists: !!was, data: () => was?.data, updateTime: was && this.stamp(was.n) },
          after: { exists: !!data, data: () => data ?? undefined, updateTime: data ? this.stamp(n) : undefined },
        },
      };
    }
    deliver = (e: WrittenEventLike) => this.mirror().apply(changeFromEvent(e));
    async feed(opts = {}): Promise<Transition[]> {
      const { version } = await db.doc("_mirror/head").set({ path: `${Math.random()}` });
      await db.doc("_mirror/head").get({ minVersion: version }); // the queries lag no more
      const out: Transition[] = [];
      for await (const t of transitions(db, { ...this.range, ...opts })) out.push(t);
      return out;
    }
    /** Firestore as it is now. */
    source = { get: async (path: string) => { const d = this.docs.get(path); return d && { path, data: d.data, updateTime: this.at(d.n) }; } };
  }
  const brief = (ts: Transition[]) => ts.map((t) => [t.type, (t.before as Data | undefined)?.state, (t.after as Data | undefined)?.state, t.origin]);

  test("updates out of order, duplicates, a delete and a restart", async () => {
    const w = new World();
    const draft = w.write(5, "a", { state: "draft" }, "user:alice");
    const approved = w.write(10, "a", { state: "approved", when: new Timestamp(5, 1000) }, "user:bob");
    const closed = w.write(20, "a", { state: "closed" }, "user:carol");
    const gone = w.write(30, "a", null, "user:dave");
    const again = w.write(40, "a", { state: "draft" }, "user:alice");
    assert.equal((await w.deliver(closed)).outcome, "applied");
    assert.equal((await w.deliver(approved)).outcome, "conflict");
    assert.deepEqual((await readCurrent(db, w.p("a"))).data(), { state: "closed" }, "the later state stays");
    for (const e of [again, gone, draft, approved, closed, gone]) await w.deliver(e);
    assert.deepEqual((await readCurrent(db, w.p("a"))).data(), { state: "draft" });

    const all = await w.feed({ pageSize: 2 });
    assert.deepEqual(brief(all), [
      ["created", undefined, "draft", "user:alice"],
      ["updated", "draft", "approved", "user:bob"],
      ["updated", "approved", "closed", "user:carol"],
      ["deleted", "closed", undefined, "user:dave"],
      ["created", undefined, "draft", "user:alice"],
    ]);
    assert.deepEqual(all.map((t) => [t.key, t.eventId, t.time]), [draft, approved, closed, gone, again].map((e) => [sourceOfTrigger(e, source).key, e.id, normTime(e.time)]));
    assert.deepEqual((all[1].after as Data).when, new Timestamp(5, 1000), "values keep their types");
    assert.deepEqual(await checkFeed(db, { ...w.range, source: w.source }), { transitions: 5, paths: 1, missing: [] });
  });

  test("a backfill, a repair and a second delivery are no transitions", async () => {
    const w = new World();
    const e = w.write(5, "a", { state: "one" });
    const image = { path: w.p("a"), data: { state: "one" }, time: w.at(5), origin: "backfill" };
    await w.mirror().apply({ ...image, kind: "backfill" });
    await w.mirror().apply({ ...image, path: w.p("b"), origin: "reverse-repair", kind: "repair" });
    assert.equal((await w.feed()).length, 0);
    for (let i = 0; i < 3; i++) assert.equal((await w.deliver(e)).outcome, "duplicate");
    assert.deepEqual(brief(await w.feed()), [["created", undefined, "one", "user:u1"]], "the write's own trigger makes it one, once");
  });

  test("a function's trigger gets each one once, with its values", async () => {
    const w = new World();
    const e = w.write(5, "a", { state: "one" });
    await w.deliver(e);
    const { key } = sourceOfTrigger(e, source);
    const rec = await readCurrent(db, `${eventCollection}/${key}`);
    const event: DocumentEvent = { type: "dev.flyerbase.document.v1.created", subject: `documents/${eventCollection}/${key}`, time: w.at(6), sequence: rec.version, data: { new: rec.data() as Data } };
    const t = transitionOf(event)!;
    assert.deepEqual([t.key, t.type, t.after, t.eventId], [key, "created", { state: "one" }, e.id]);
    assert.throws(() => transitionOf({ ...event, subject: "documents/items/a" }), /not in _mirror_events/);
  });

  test("a write that never arrived is missed", async () => {
    const w = new World();
    const [a1, , a3] = [w.write(1, "a", { state: "1" }), w.write(2, "a", { state: "2" }), w.write(3, "a", { state: "3" })];
    const [b1, , b3] = [w.write(4, "b", { state: "1" }), w.write(5, "b", null), w.write(6, "b", { state: "3" })];
    const [c1] = [w.write(7, "c", { state: "1" }), w.write(8, "c", { state: "2" })];
    const [d1] = [w.write(9, "d", { state: "1" }), w.write(10, "d", null)];
    for (const e of [a1, a3, b1, b3, c1, d1]) await w.deliver(e);
    await w.feed();
    const t = (n: number) => normTime(w.at(n));
    const { missing } = await checkFeed(db, { ...w.range, source: w.source });
    assert.deepEqual(missing.sort((x, y) => (x.path < y.path ? -1 : 1)), [
      { path: w.p("a"), time: t(2), after: t(1), before: t(3) },
      { path: w.p("b"), time: undefined, after: t(4), before: t(6) },
      { path: w.p("c"), time: t(8), after: t(7) },
      { path: w.p("d"), time: undefined, after: t(9) },
    ]);
  });

  test("coverage begins at since", async () => {
    const w = new World();
    const old = w.write(5, "a", { state: "one" });
    const next = w.write(15, "a", { state: "two" });
    const lost = w.write(16, "b", { state: "one" });
    const seen = w.write(17, "b", { state: "two" });
    for (const e of [old, next, seen]) await w.mirror(w.at(10)).apply(changeFromEvent(e));
    assert.deepEqual(brief(await w.feed()), [["updated", "one", "two", "user:u1"], ["updated", "one", "two", "user:u1"]], "the value from before is there all the same");
    const r = await checkFeed(db, { since: w.at(10), until: w.at(99), source: w.source });
    assert.deepEqual(r.missing, [{ path: w.p("b"), time: normTime(lost.time), before: normTime(seen.time) }]);
  });

  test("what the reverse bridge wrote is no transition, and no gap", async () => {
    const w = new World();
    const es = [w.write(1, "a", { state: "1" }), w.write(2, "a", { state: "2" }, reverse), w.write(3, "a", { state: "3" })];
    assert.deepEqual([(await w.deliver(es[2])).outcome, (await w.deliver(es[1])).outcome, (await w.deliver(es[0])).outcome], ["applied", "echo", "conflict"]);
    assert.deepEqual(brief(await w.feed()).map((x) => x[2]), ["1", "3"]);
    assert.equal((await w.feed({ echoes: true })).length, 3);
    assert.deepEqual((await checkFeed(db, { ...w.range, source: w.source })).missing, []);
  });

  test("a large value before is in the record of the write that made it", async () => {
    const w = new World();
    const text = "x".repeat(200_000);
    const [one, two] = [w.write(1, "a", { state: "1", text }), w.write(2, "a", { state: "2", text })];
    await w.deliver(two);
    const [t] = await w.feed();
    assert.ok(beforeOmitted(t));
    await assert.rejects(beforeOf(db, t), /no record of the write/);
    await w.deliver(one);
    assert.equal(((await beforeOf(db, t)) as Data).state, "1");
  });

  test("a strict group keeps the state that it skipped", async () => {
    const w = new World();
    const es = [w.write(1, "a", { state: "1" }), w.write(2, "a", { state: "2" })];
    const g = { id: "g", time: normTime(w.at(1)), paths: [w.p("a"), w.p("b")], deletes: [] };
    const src = {
      manifests: async (p?: string) => (p === undefined || g.paths.includes(p) ? [g] : []),
      manifest: async (p: string, t: string) => (g.paths.includes(p) && normTime(t) === g.time ? g : undefined),
      getAll: async (ps: string[]) => ps.map((path) => { const d = w.docs.get(path); return { path, exists: !!d, data: d?.data, updateTime: d && w.at(d.n) }; }),
    };
    for (const e of es) await applyGroup(src, w.mirror(), changeFromEvent(e), { strict: true });
    assert.deepEqual((await readCurrent(db, w.p("a"))).data(), { state: "2" });
    assert.deepEqual(brief(await w.feed()).map((x) => [x[0], x[1], x[2]]), [["created", undefined, "1"], ["updated", "1", "2"]]);
  });

  test("a function moves at a boundary: every write is handled once", async () => {
    const w = new World();
    let seed = Number(process.env.SEED ?? 1);
    const rand = (n: number) => {
      seed = (Math.imul(seed, 1103515245) + 12345) & 0x7fffffff;
      return (seed >> 8) % n;
    };
    const boundary = w.at(30);
    const writes = Array.from({ length: 60 }, (_, n) => {
      const id = String(rand(6));
      return w.write(n + 1, id, w.docs.has(w.p(id)) && rand(4) === 0 ? null : { state: String(n) });
    });
    // An effect that takes an idempotency key, and one that doesn't.
    const sink = new Map<string, string>();
    const plain: string[] = [];
    const act = (key: string, what: string) => {
      plain.push(key);
      if (!sink.has(key)) sink.set(key, what);
    };
    /** Both sides get each delivery at least once, in any order, and may stop between the effect and the answer. */
    const run = async <T>(items: T[], handle: (t: T) => Promise<void>) => {
      const queue = [...items, ...items.filter(() => rand(5) === 0)];
      while (queue.length > 0) {
        const [t] = queue.splice(rand(queue.length), 1);
        await handle(t);
        if (rand(8) === 0) queue.push(t); // it stopped before it could answer
      }
    };
    await run(writes, async (e) => {
      const c = sourceOfTrigger(e, source);
      if (handledBy(c.time!, boundary) === "firebase") act(c.key, `firebase ${c.time}`);
      await w.deliver(e);
    });
    await run(await w.feed(), async (t) => {
      if (handledBy(t.time, boundary) === "flyerbase") act(t.key, `flyerbase ${t.time}`);
    });
    const ok = await checkHandoff(transitions(db, w.range), sink.keys());
    assert.deepEqual(ok, { expected: 60, missing: [], duplicate: [], unexpected: [] });
    assert.equal([...sink.values()].filter((v) => v.startsWith("firebase")).length, 29);
    assert.ok((await checkHandoff(transitions(db, w.range), plain)).duplicate.length > 0, "without the key, retries act twice");
    const [first] = sink.keys();
    sink.delete(first);
    sink.set("other", "");
    assert.deepEqual(await checkHandoff(transitions(db, w.range), sink.keys()), { expected: 60, missing: [first], duplicate: [], unexpected: ["other"] });
  });

  test("records go after the time they are kept for", async () => {
    const w = new World();
    await w.deliver(w.write(1, "a", { state: "1" }));
    assert.equal(await pruneRecords(db, new Date(Date.now() - 3600_000)), 0);
    assert.ok((await pruneRecords(db, new Date(Date.now() + 1000))) > 100);
    assert.deepEqual(await w.feed(), []);
  });
});
