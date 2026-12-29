import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { count, Flyerbase, FlyerbaseError, type DocumentSnapshot, type QuerySnapshot } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const SHARDS = 4;

const post = (owner: string, extra: Record<string, unknown> = {}) => ({
  owner,
  visibility: "private",
  published: false,
  readers: [],
  title: "t",
  ...extra,
});

/** The shard of a document, as internal/subject.ShardOf: FNV-1a 32 of "collection/id". */
function shardOf(path: string): number {
  const [coll, id] = path.split("/");
  let h = 0x811c9dc5;
  for (const b of new TextEncoder().encode(`${coll}/${id}`)) {
    h ^= b;
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h & (SHARDS - 1);
}

/** Post ids, one or more per shard, with their shard. */
function postsByShard(): Map<number, string[]> {
  const m = new Map<number, string[]>();
  for (let i = 0; m.size < SHARDS || [...m.values()].some((ids) => ids.length < 2); i++) {
    const id = `sh${i}`;
    const k = shardOf(`posts/${id}`);
    m.set(k, [...(m.get(k) ?? []), id]);
  }
  return m;
}

describe("a sharded database in the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let alice: Flyerbase;
  before(async () => {
    emu = await startEmulator({ shards: SHARDS });
    alice = new Flyerbase({ url: emu.url, token: () => token("alice") });
  });
  after(async () => emu?.stop());

  test("writes, reads and queries span every shard; versions name the shard", async () => {
    const byShard = postsByShard();
    // Two per shard: the rules let a query take at most 10.
    const ids = [...byShard.values()].flatMap((v) => v.slice(0, 2));
    const versions = new Map<string, number>();
    for (const id of ids) {
      const w = await alice.doc(`posts/${id}`).set(post("alice", { title: id }));
      versions.set(id, w.version);
      // seq * shards + shard (ADR-0013).
      assert.equal(w.version % SHARDS, shardOf(`posts/${id}`), `version of ${id}`);
      const snap = await alice.doc(`posts/${id}`).get({ minVersion: w.version });
      assert.equal(snap.get("title"), id);
    }
    // A query reads every shard's projection.
    let got: string[] = [];
    for (let i = 0; i < 50; i++) {
      const res = await alice.collection("posts").where("owner", "==", "alice").limit(10).get();
      got = res.docs.map((d) => d.id).filter((id) => id.startsWith("sh"));
      if (got.length === ids.length) break;
      await new Promise((r) => setTimeout(r, 100));
    }
    assert.deepEqual(got.sort(), [...ids].sort());
  });

  test("a query's positions name every shard, and the next page waits for them", async () => {
    const erin = new Flyerbase({ url: emu.url, token: () => token("erin") });
    const versions: number[] = [];
    for (const [k, ids] of postsByShard()) versions.push((await erin.doc(`posts/${ids[0]}-e${k}`).set(post("erin"))).version);
    const q = erin.collection("posts").where("owner", "==", "erin").limit(3);
    const page = await q.get({ consistency: "strong" });
    assert.equal(page.positions?.length, SHARDS);
    assert.equal(page.readAt, Math.min(...page.positions!) * SHARDS);
    for (const v of versions) assert.ok(page.positions![v % SHARDS] >= Math.floor(v / SHARDS), `${page.positions} has ${v}`);
    const rest = await q.startAfter(page.nextCursor!).get({ minPositions: page.positions });
    assert.equal(rest.size, 1);
    assert.deepEqual((await q.limit(10).aggregate({ n: count() }, { minPositions: page.positions })).positions, page.positions);
    const ahead = page.positions!.map((p) => p + 1000);
    await assert.rejects(q.get({ minPositions: ahead }), (e: FlyerbaseError) => e.status === 503);
  });

  test("a batch stays in one shard", async () => {
    const byShard = postsByShard();
    const [a, b] = byShard.get(0)!;
    const ok = await alice.batch().set(alice.doc(`posts/${a}`), post("alice", { title: "same" })).set(alice.doc(`posts/${b}`), post("alice", { title: "same" })).commit();
    assert.equal(ok.writes.length, 2);
    const other = byShard.get(1)![0];
    await assert.rejects(
      alice.batch().set(alice.doc(`posts/${a}`), post("alice")).set(alice.doc(`posts/${other}`), post("alice")).commit(),
      (e: FlyerbaseError) => e.status === 400,
    );
  });

  test("search finds documents of every shard", async () => {
    const byShard = postsByShard();
    const picks = [...byShard.entries()].map(([k, ids]) => ({ k, id: ids[0] }));
    for (const { id } of picks) {
      await alice.doc(`posts/${id}`).set(post("alice", { title: `jazz night number ${id}` }));
    }
    const want = picks.map((p) => p.id).sort();
    let hits: string[] = [];
    for (let i = 0; i < 50; i++) {
      const res = await alice.collection("posts").search("jazz night number", { limit: 20 });
      hits = res.hits.map((h) => h.doc.id).filter((id) => want.includes(id));
      if (hits.length === want.length) break;
      await new Promise((r) => setTimeout(r, 100));
    }
    assert.deepEqual(hits.sort(), want);
  });

  test("document listeners follow their shard", async () => {
    const ref = alice.doc("posts/rt1");
    const got: DocumentSnapshot[] = [];
    let wake = () => {};
    const next = async () => {
      for (let i = 0; got.length === 0 && i < 100; i++) await new Promise<void>((r) => ((wake = r), setTimeout(r, 50)));
      const s = got.shift();
      if (!s) throw new Error("no snapshot");
      return s;
    };
    const stop = ref.onSnapshot((s) => {
      got.push(s);
      wake();
    });
    try {
      assert.equal((await next()).exists, false);
      // Another client writes, so what the listener sees comes from the
      // server, not from a pending local write.
      const other = new Flyerbase({ url: emu.url, token: () => token("alice") });
      const w = await other.doc("posts/rt1").create(post("alice", { title: "live" }));
      assert.equal(w.version % SHARDS, shardOf("posts/rt1"));
      const s = await next();
      assert.equal(s.exists, true);
      assert.equal(s.get("title"), "live");
      assert.equal(s.version, w.version);
    } finally {
      stop();
    }
  });

  test("query listeners see writes in every shard", async () => {
    const carol = new Flyerbase({ url: emu.url, token: () => token("carol") });
    const got: QuerySnapshot[] = [];
    const stop = carol
      .collection("posts")
      .where("owner", "==", "carol")
      .limit(10)
      .onSnapshot((s) => got.push(s));
    try {
      const other = new Flyerbase({ url: emu.url, token: () => token("carol") });
      // One new post in each shard.
      const byShard = new Map<number, string>();
      for (let i = 0; byShard.size < SHARDS; i++) {
        const k = shardOf(`posts/ql${i}`);
        if (!byShard.has(k)) byShard.set(k, `ql${i}`);
      }
      const ids = [...byShard.values()];
      for (const id of ids) await other.doc(`posts/${id}`).set(post("carol"));
      let last: QuerySnapshot | undefined;
      for (let i = 0; i < 100; i++) {
        last = got.at(-1);
        if (last && !last.hasPendingWrites && last.docs.length === ids.length) break;
        await new Promise((r) => setTimeout(r, 50));
      }
      assert.deepEqual(last?.docs.map((d) => d.id).sort(), ids.sort());
      // readAt stays one number: the position every shard has passed.
      assert.ok(got.every((s) => Number.isFinite(s.readAt)), "readAt is a number");
    } finally {
      stop();
    }
  });

  test("Data API traffic matches the OpenAPI document", async () => {
    assert.deepEqual(await emu.mismatches(), []);
  });
});
