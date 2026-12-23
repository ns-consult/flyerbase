import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Bytes, DocumentReference, Flyerbase, GeoPoint, Timestamp } from "@flyerbase/web";
import {
  Mirror,
  RefPath,
  canonicalJSON,
  toFlyerbase,
  conflictCollection,
  decide,
  hashData,
  ledgerPath,
  normTime,
  type Change,
  type LedgerEntry,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

describe("rule", () => {
  test("normTime keeps nanoseconds and compares as strings", () => {
    assert.equal(normTime("2026-12-20T08:00:00.123456Z"), "2026-12-20T08:00:00.123456000Z");
    assert.equal(normTime("2026-12-20T03:00:00.5-05:00"), "2026-12-20T08:00:00.500000000Z");
    assert.equal(normTime(new Date("2026-12-20T08:00:00.007Z")), "2026-12-20T08:00:00.007000000Z");
    assert.ok(normTime("2026-12-20T08:00:00.000001Z") > normTime("2026-12-20T08:00:00Z"));
    assert.throws(() => normTime("yesterday"));
  });

  test("hashes ignore key order", () => {
    assert.equal(canonicalJSON({ b: 1, a: { d: [1, { z: 1, y: 2 }], c: null } }), '{"a":{"c":null,"d":[1,{"y":2,"z":1}]},"b":1}');
    assert.equal(hashData({ a: 1, b: 2 }), hashData({ b: 2, a: 1 }));
    assert.equal(hashData(null), "");
  });

  test("decide: newer applies, older or equal loses", () => {
    const t1 = normTime("2026-12-20T08:00:00Z");
    const t2 = normTime("2026-12-20T08:00:01Z");
    assert.equal(decide({ hash: "" }, t1, "h"), "apply");
    assert.equal(decide({ time: t1, hash: "h" }, t2, "x"), "apply");
    assert.equal(decide({ time: t2, hash: "h" }, t1, "h"), "duplicate");
    assert.equal(decide({ time: t2, hash: "h" }, t1, "x"), "conflict");
    assert.equal(decide({ time: t1, hash: "h" }, t1, "x"), "conflict");
    assert.equal(decide({ time: "native", hash: "h" }, t2, "x"), "conflict");
  });

  test("ledger paths are stable and safe", () => {
    assert.equal(ledgerPath("items/a"), ledgerPath("items/a"));
    assert.notEqual(ledgerPath("items/a"), ledgerPath("items/b"));
    assert.match(ledgerPath("items/a/sub/b"), /^_mirror\/[0-9a-f]{32}$/);
  });
});

describe("against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let mirror: Mirror;
  const outcomes: string[] = [];
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    mirror = new Mirror({ db, ignoreOrigins: ["sa:reverse-bridge"], onOutcome: (_c, o) => outcomes.push(o) });
  });
  after(async () => emu?.stop());

  const at = (s: number) => `2026-12-20T08:00:${String(s).padStart(2, "0")}.000001Z`;
  let seen = 0;
  const apply = async (c: Change) => {
    const r = await mirror.apply(c);
    seen = Math.max(seen, r.version);
    return r.outcome;
  };
  const get = (path: string) => db.doc(path).get({ minVersion: seen });
  const change = (path: string, data: Change["data"], s: number, origin = "user:u1"): Change => ({ path, data, time: at(s), origin });

  test("applies in order and keeps the ledger", async () => {
    assert.equal(await apply(change("items/a", { name: "one", n: 1 }, 1)), "applied");
    assert.equal(await apply(change("items/a", { name: "two", n: 2 }, 2)), "applied");
    assert.deepEqual((await get("items/a")).data(), { name: "two", n: 2 });
    const l = (await get(ledgerPath("items/a"))).data() as unknown as LedgerEntry;
    assert.equal(l.time, normTime(at(2)));
    assert.equal(l.origin, "user:u1");
    assert.equal(l.hash, hashData({ name: "two", n: 2 }));
  });

  test("value types keep their types, and the same change is a duplicate", async () => {
    const fsTs = { seconds: 1766217600, nanoseconds: 123456789, toDate: () => new Date(1766217600123) };
    const data = toFlyerbase({
      at: fsTs,
      where: { latitude: 51.5, longitude: -0.12, isEqual: () => false },
      author: { path: "users/u1", firestore: {}, collection: () => undefined },
      blob: Buffer.from("hi"),
      log: [fsTs],
    }) as Change["data"];
    assert.equal(await apply(change("items/typed", data, 1)), "applied");
    const snap = await get("items/typed");
    assert.deepEqual(snap.types, { at: "timestamp", where: "geopoint", author: "reference", blob: "bytes", "log.0": "timestamp" });
    const d = snap.data()!;
    assert.ok((d.at as Timestamp).isEqual(new Timestamp(1766217600, 123456000)));
    assert.ok(d.where instanceof GeoPoint);
    assert.equal((d.author as DocumentReference).path, "users/u1");
    assert.equal((d.blob as Bytes).toBase64(), "aGk=");
    assert.equal(hashData(d), hashData(data), "Flyerbase's copy hashes as the Firestore change does");
    assert.equal(await apply(change("items/typed", data, 1)), "duplicate");
    // A string is not a timestamp: the hashes differ.
    assert.notEqual(hashData({ at: (d.at as Timestamp).valueOf() }), hashData({ at: d.at }));
    assert.equal(canonicalJSON(new RefPath("a/b")), canonicalJSON(db.doc("a/b")));
  });

  test("duplicates and out-of-order deliveries change nothing", async () => {
    assert.equal(await apply(change("items/a", { n: 2, name: "two" }, 2)), "duplicate");
    assert.equal(await apply(change("items/a", { name: "one", n: 1 }, 1)), "conflict");
    assert.deepEqual((await get("items/a")).data(), { name: "two", n: 2 });
    let conflicts = await db.collection(conflictCollection).where("path", "==", "items/a").get();
    for (let i = 0; i < 50 && conflicts.docs.length === 0; i++) {
      await new Promise((r) => setTimeout(r, 20)); // the conflict record's projection
      conflicts = await db.collection(conflictCollection).where("path", "==", "items/a").get();
    }
    assert.equal(conflicts.docs.length, 1);
    assert.equal(conflicts.docs[0].get("heldTime"), normTime(at(2)));
    assert.equal(conflicts.docs[0].get("origin"), "user:u1");
  });

  test("deletes leave a tombstone that older writes lose to", async () => {
    await apply(change("items/d", { name: "x" }, 10));
    assert.equal(await apply(change("items/d", null, 12)), "applied");
    assert.equal((await get("items/d")).exists, false);
    // The create from before the delete arrives late.
    assert.equal(await apply(change("items/d", { name: "x" }, 11)), "conflict");
    assert.equal((await get("items/d")).exists, false);
    assert.equal(await apply(change("items/d", null, 12)), "duplicate");
    // A delete of a document the target never had still records its time.
    assert.equal(await apply(change("items/never", null, 20)), "applied");
    assert.equal(await apply(change("items/never", { name: "late" }, 19)), "conflict");
    // And a newer create after a delete applies.
    assert.equal(await apply(change("items/d", { name: "back" }, 13)), "applied");
    assert.equal((await get("items/d")).get("name"), "back");
  });

  test("a write made on Flyerbase directly wins over mirrored changes", async () => {
    await apply(change("items/n", { name: "mirrored" }, 30));
    const alice = new Flyerbase({ url: emu.url, token: token({ sub: "alice" }) });
    const w = await alice.doc("items/n").set({ name: "native" });
    seen = Math.max(seen, w.version);
    assert.equal(await apply(change("items/n", { name: "newer in firestore" }, 31)), "conflict");
    assert.equal((await get("items/n")).get("name"), "native");
  });

  test("echoes from the reverse bridge are dropped", async () => {
    assert.equal(await apply(change("items/e", { name: "back again" }, 40, "sa:reverse-bridge")), "echo");
    assert.equal((await get("items/e")).exists, false);
  });

  test("concurrent deliveries: the newest wins, whatever the order", async () => {
    const changes = Array.from({ length: 6 }, (_, i) => change("items/race", { name: `v${i}`, n: i }, 50 + i));
    const shuffled = [changes[3], changes[5], changes[0], changes[4], changes[1], changes[2], changes[5]];
    const results = await Promise.all(shuffled.map((c) => apply(c)));
    assert.ok(results.includes("applied"));
    assert.deepEqual((await get("items/race")).data(), { name: "v5", n: 5 });
    const l = (await get(ledgerPath("items/race"))).data() as unknown as LedgerEntry;
    assert.equal(l.time, normTime(at(55)));
  });

  test("a projection that lags the log cannot decide a losing outcome", async () => {
    // Document reads served from a snapshot taken earlier, as a projection
    // that has not applied the latest writes yet serves them. The lag ends
    // once the client commits or checks a transaction, so a client that
    // never does keeps deciding on the old state.
    const frozen = new Map<string, { status: number; body: string; version: number }>();
    let recording = false;
    let lagging = false;
    let stale = 0;
    const lagged = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      const read = (init?.method ?? "GET") === "GET" && url.pathname.startsWith("/v1/documents/");
      const old = read ? frozen.get(url.pathname) : undefined;
      if (old && lagging && Number(url.searchParams.get("minVersion") ?? 0) <= old.version) {
        stale++;
        return new Response(old.body, { status: old.status, headers: { "Content-Type": "application/json" } });
      }
      const res = await fetch(input, init);
      if (url.pathname === "/v1/transactions/commit") lagging = false;
      if (read && recording) {
        const body = await res.clone().text();
        frozen.set(url.pathname, { status: res.status, body, version: seen }); // the projection had applied up to seen
      }
      return res;
    }) as typeof fetch;
    const ldb = new Flyerbase({ url: emu.url, fetch: lagged, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    const lm = new Mirror({ db: ldb });
    const snapshot = async (path: string) => {
      recording = true;
      await ldb.doc(path).get({ minVersion: seen });
      await ldb.doc(ledgerPath(path)).get({ minVersion: seen });
      recording = false;
    };
    const lag = (path: string) => {
      lagging = true;
      stale = 0;
      return path;
    };

    // A replay of an update from before a delete: the stale pair still
    // holds that update, which reads as a duplicate.
    assert.equal(await apply(change("items/lag", { name: "one" }, 1)), "applied");
    await snapshot("items/lag");
    assert.equal(await apply(change("items/lag", null, 2)), "applied");
    assert.equal((await lm.apply(change(lag("items/lag"), { name: "one" }, 1))).outcome, "conflict");
    assert.ok(stale >= 3, `the stale document and ledger were served (${stale})`);

    // A write made on Flyerbase directly, then adopted into the ledger
    // with its commit time, as the reverse bridge does. The stale pair
    // still reads "native", which a newer mirrored change would lose to.
    const alice = new Flyerbase({ url: emu.url, token: token({ sub: "alice" }) });
    seen = Math.max(seen, (await alice.doc("items/adopted").set({ name: "native" })).version);
    await snapshot("items/adopted");
    const entry: LedgerEntry = { path: "items/adopted", time: normTime(at(3)), origin: "user:alice", hash: hashData({ name: "native" }), deleted: false };
    seen = Math.max(seen, (await db.doc(ledgerPath("items/adopted")).set(entry as unknown as Record<string, unknown>)).version);
    const r = await lm.apply(change(lag("items/adopted"), { name: "newer in firestore" }, 4));
    assert.equal(r.outcome, "applied");
    assert.ok(stale >= 3, `stale reads (${stale})`);
    assert.deepEqual((await db.doc("items/adopted").get({ minVersion: r.version })).data(), { name: "newer in firestore" });
    const conflicts = await db.collection(conflictCollection).where("path", "==", "items/adopted").get({ minVersion: r.version });
    assert.equal(conflicts.docs.length, 0, "no conflict was recorded from the stale read");
  });

  test("onOutcome sees every change", () => {
    assert.ok(outcomes.length >= 15);
    assert.ok(outcomes.includes("echo") && outcomes.includes("duplicate"));
  });
});
