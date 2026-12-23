import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Bytes, DocumentReference, Flyerbase, GeoPoint, Timestamp, type DocumentSnapshot } from "../src/index.js";
import { decodeData, encodeData, nextTypes, typePath } from "../src/types.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const post = (extra: Record<string, unknown> = {}) => ({ owner: "alice", visibility: "private", published: false, readers: [], title: "t", ...extra });
const isRef = (v: unknown): v is DocumentReference => v instanceof DocumentReference;

describe("value types", () => {
  test("Timestamp keeps microseconds and orders as its string", () => {
    const t = new Timestamp(1700000000, 123456789);
    const { data, types } = encodeData({ t }, isRef);
    assert.equal(data.t, "2023-11-14T22:13:20.123456Z");
    assert.deepEqual(types, { t: "timestamp" });
    const back = decodeData(structuredClone(data), types, (p) => p).t as Timestamp;
    assert.ok(back instanceof Timestamp);
    assert.deepEqual([back.seconds, back.nanoseconds], [1700000000, 123456000]);
    assert.ok(Timestamp.fromMillis(1000) < Timestamp.fromMillis(2000));
    assert.equal(Timestamp.fromDate(new Date(-1500)).toMillis(), -1500);
  });

  test("nested values, arrays and quoted names get type paths", () => {
    const d = { a: { "b c": new Date(0), list: [1, Bytes.fromUint8Array(new Uint8Array([1, 2]))] }, g: new GeoPoint(1, 2) };
    const { data, types } = encodeData(d, isRef);
    assert.deepEqual(types, { "a.`b c`": "timestamp", "a.list.1": "bytes", g: "geopoint" });
    assert.deepEqual(data, { a: { "b c": "1970-01-01T00:00:00.000000Z", list: [1, "AQI="] }, g: { latitude: 1, longitude: 2 } });
    assert.deepEqual(typePath("a.`b c`"), ["a", "b c"]);
    const back = decodeData(structuredClone(data), types, (p) => p);
    assert.ok((back.a as { list: unknown[] }).list[1] instanceof Bytes);
    assert.ok(back.g instanceof GeoPoint);
  });

  test("an update's keys are field paths, used as they are", () => {
    const { types } = encodeData({ "body.at": Timestamp.fromMillis(0) }, isRef, true);
    assert.deepEqual(types, { "body.at": "timestamp" });
    assert.deepEqual(nextTypes("update", { "body.at": "timestamp", x: "bytes" }, undefined, ["body"]), { x: "bytes" });
    assert.deepEqual(nextTypes("update", { x: "bytes" }, { "body.at": "timestamp" }, ["body.at"]), { x: "bytes", "body.at": "timestamp" });
    assert.equal(nextTypes("set", { x: "bytes" }, undefined, []), undefined);
  });
});

describe("value types against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: () => token("alice") });
  });
  after(async () => {
    assert.deepEqual(await emu.mismatches(), []);
    await emu?.stop();
  });

  test("writes and reads typed values", async () => {
    const ref = db.doc("posts/ty1");
    const at = new Timestamp(1700000000, 5000);
    const w = await ref.create(
      post({ at, when: new Date(86400000), photo: Bytes.fromBase64String("AAEC"), where: new GeoPoint(51.5, -0.1), link: db.doc("posts/other"), log: [at] }),
    );
    const snap = await ref.get({ minVersion: w.version });
    const d = snap.data()!;
    assert.ok((d.at as Timestamp).isEqual(at));
    assert.equal((d.when as Timestamp).toMillis(), 86400000);
    assert.deepEqual([...(d.photo as Bytes).toUint8Array()], [0, 1, 2]);
    assert.ok((d.where as GeoPoint).isEqual(new GeoPoint(51.5, -0.1)));
    assert.ok(d.link instanceof DocumentReference);
    assert.equal((d.link as DocumentReference).path, "posts/other");
    assert.ok(((d.log as unknown[])[0] as Timestamp).isEqual(at));
    assert.ok(snap.get("at") instanceof Timestamp);

    // An update types what it writes and keeps the rest.
    const u = await ref.update({ body: { edited: Timestamp.fromMillis(5) } });
    const after = (await ref.get({ minVersion: u.version })).data()!;
    assert.equal(((after.body as { edited: Timestamp }).edited).toMillis(), 5);
    assert.ok(after.at instanceof Timestamp);
    // A plain value replaces a typed one.
    const u2 = await ref.update({ body: "plain" });
    const again = await ref.get({ minVersion: u2.version });
    assert.equal(again.get("body"), "plain");
    assert.equal(again.types?.body, undefined);
  });

  test("queries filter on timestamps, batches and listeners carry types", async () => {
    let v = 0;
    const b = db.batch();
    for (let i = 0; i < 3; i++) b.set(db.doc(`posts/tq${i}`), post({ title: `tq${i}`, at: Timestamp.fromMillis(i * 1000) }));
    for (const r of (await b.commit()).writes) v = Math.max(v, r.version);
    const q = db.collection("posts").where("at", ">=", Timestamp.fromMillis(1000)).where("at", "<", new Date(1e6)).orderBy("at").limit(10);
    const res = await q.get({ minVersion: v });
    assert.deepEqual(
      res.docs.map((d) => d.id),
      ["tq1", "tq2"],
    );
    assert.equal((res.docs[1].get("at") as Timestamp).toMillis(), 2000);

    const seen: DocumentSnapshot[] = [];
    const stop = db.doc("posts/tq0").onSnapshot((s) => seen.push(s), undefined, { includeMetadataChanges: true });
    try {
      await waitFor(() => seen.length > 0);
      await db.doc("posts/tq0").update({ title: "moved" });
      await waitFor(() => seen.some((s) => s.get("title") === "moved" && !s.hasPendingWrites));
      assert.ok(seen.some((s) => s.hasPendingWrites), "a local snapshot came first");
      for (const s of seen) assert.ok(s.get("at") instanceof Timestamp, "every snapshot, local or from the server, has a Timestamp");
    } finally {
      stop();
    }
  });
});

async function waitFor(ok: () => boolean, ms = 5000) {
  const deadline = Date.now() + ms;
  while (!ok()) {
    if (Date.now() > deadline) throw new Error("timed out");
    await new Promise((r) => setTimeout(r, 25));
  }
}
