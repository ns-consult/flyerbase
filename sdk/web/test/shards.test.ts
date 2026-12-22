import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, FlyerbaseError } from "../src/index.js";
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

  test("realtime answers 501", async () => {
    const res = await fetch(`${emu.url}/v1/listen`);
    assert.equal(res.status, 501);
  });

  test("Data API traffic matches the OpenAPI document", async () => {
    assert.deepEqual(await emu.mismatches(), []);
  });
});
