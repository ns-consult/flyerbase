// increment(), arrayUnion(), serverTimestamp() and merges against the
// emulator: what other clients, listeners and the offline queue make of them.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { arrayRemove, arrayUnion, Flyerbase, increment, memoryCache, serverTimestamp, Timestamp, type DocumentSnapshot, type QuerySnapshot } from "../src/index.js";
import { takeFieldValues, transformed } from "../src/field-values.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const isRef = (v: unknown): v is { path: string } => false;

test("field values leave the data and become transforms", () => {
  const taken = takeFieldValues("merge", { a: { n: increment(1), s: "x", e: {} }, "b.c": { d: undefined } }, isRef);
  assert.deepEqual(taken, {
    data: { "a.s": "x", "a.e": {}, "`b.c`.d": undefined },
    transforms: [{ field: "a.n", op: "increment", value: 1 }],
  });
  assert.throws(() => increment(NaN), /not a number/);
  const ref = new Flyerbase({ url: "http://nowhere" }).doc("a/b");
  assert.throws(() => ref.set({ l: [{ at: serverTimestamp() }] }), /serverTimestamp\(\) can't be in a list or a filter/);
  assert.throws(() => ref.parent.where("n", "==", increment(1)), /increment\(\) can't be in a list or a filter/);
});

test("lists are changed here as on the server", () => {
  const at = "2026-01-02T03:04:05.000000Z";
  const types = { "l.0": "timestamp", "l.2.at": "timestamp" };
  const cur = [at, "x", { at }];
  assert.deepEqual(transformed({ field: "l", op: "arrayUnion", value: [at, { at }], types: { "value.1.at": "timestamp" } }, cur, types), {
    value: [at, "x", { at }, at],
    types,
  });
  assert.deepEqual(transformed({ field: "l", op: "arrayRemove", value: [at, "x"], types: { "value.0": "timestamp" } }, cur, types), {
    value: [{ at }],
    types: { "l.0.at": "timestamp" },
  });
});

describe("field values against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  before(async () => {
    emu = await startEmulator();
  });
  after(async () => {
    assert.deepEqual(await emu.mismatches(), []);
    await emu.stop();
  });

  const post = (extra: object) => ({ owner: "alice", readers: [], visibility: "public", published: true, title: "t", ...extra });
  const client = () => {
    const net = { online: true };
    const db = new Flyerbase({
      url: emu.url,
      token: () => token("alice"),
      cache: memoryCache(),
      offlineWrites: true,
      fetch: ((...a: Parameters<typeof fetch>) => (net.online ? fetch(...a) : Promise.reject(new TypeError("offline")))) as typeof fetch,
    });
    return { net, db };
  };
  const until = async (ok: () => boolean | Promise<boolean>) => {
    for (let i = 0; i < 500 && !(await ok()); i++) await new Promise((r) => setTimeout(r, 10));
    assert.ok(await ok(), `timed out: ${ok}`);
  };

  test("clients that count at once all count, also one that was offline", async () => {
    const a = client();
    const b = client();
    const ref = a.db.doc("posts/count");
    await ref.create(post({ body: { n: 0, who: [] } }));
    await b.db.doc("posts/count").get({ consistency: "strong" });
    b.net.online = false;
    const late = [1, 2].map((i) => b.db.doc("posts/count").update({ "body.n": increment(1), "body.who": arrayUnion(`b${i}`) }));
    await until(async () => (await b.db.pendingWrites()).length === 2);
    assert.deepEqual((await b.db.doc("posts/count").get()).get("body"), { n: 2, who: ["b1", "b2"] }, "what the offline client sees");
    await Promise.all(Array.from({ length: 5 }, () => a.db.doc("posts/count").set({ body: { n: increment(1), who: arrayUnion("a") } }, { merge: true })));
    b.net.online = true;
    await b.db.flushPendingWrites();
    await Promise.all(late);
    const got = await ref.get({ consistency: "strong" });
    assert.deepEqual(got.get("body"), { n: 7, who: ["a", "b1", "b2"] });
    assert.deepEqual((await b.db.doc("posts/count").get({ source: "cache" })).data(), got.data(), "and its cache in the end");
  });

  test("a listener shows the write at once, then the server's values", async () => {
    const { db } = client();
    const ref = db.doc("posts/live");
    const before = Timestamp.fromMillis(5);
    await ref.create(post({ body: { n: 1, log: [before] } }));
    const docs: DocumentSnapshot[] = [];
    const queries: QuerySnapshot[] = [];
    const stops = [
      ref.onSnapshot((s) => docs.push(s), assert.fail, { includeMetadataChanges: true }),
      db.collection("posts").where("owner", "==", "alice").limit(10).onSnapshot((s) => queries.push(s), assert.fail),
    ];
    await until(() => docs.length > 0 && queries.length > 0);
    const shown = docs.length;
    const w = ref.update({ "body.n": increment(4), "body.at": serverTimestamp(), "body.log": arrayRemove("no") });
    const first = docs[shown];
    assert.ok(first.hasPendingWrites);
    const body = first.get("body") as { n: number; at: Timestamp; log: unknown[] };
    assert.equal(body.n, 5);
    assert.ok(Math.abs(body.at.toMillis() - Date.now()) < 5000);
    assert.deepEqual(body.log, [before]);
    const r = await w;
    await until(() => !docs.at(-1)!.hasPendingWrites && docs.at(-1)!.version === r.version);
    stops.forEach((stop) => stop());
    const server = (await ref.get({ minVersion: r.version, source: "server" })).data();
    assert.deepEqual(docs.at(-1)!.data(), server);
    for (const d of docs.slice(shown)) assert.equal((d.get("body") as { n: number }).n, 5, "counted once in every view");
    assert.deepEqual(queries.at(-1)!.docs.find((d) => d.id === "live")!.data(), server);
  });
});
