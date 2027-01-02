import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, Timestamp } from "@flyerbase/web";
import { parseStorageURL, rewriteCollection, rewriteURLs, storageAPIPath } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const dl = "https://firebasestorage.googleapis.com/v0/b/acme.appspot.com/o/users%2Fu1%2Fa%20b.png?alt=media&token=1a2b";

describe("parseStorageURL", () => {
  test("the three Firebase forms, and nothing else", () => {
    assert.deepEqual(parseStorageURL(dl), { bucket: "acme.appspot.com", name: "users/u1/a b.png" });
    assert.deepEqual(parseStorageURL("https://storage.googleapis.com/acme.appspot.com/users/u1/a%20b.png"), {
      bucket: "acme.appspot.com",
      name: "users/u1/a b.png",
    });
    assert.deepEqual(parseStorageURL("gs://acme.appspot.com/users/u1/a.png"), { bucket: "acme.appspot.com", name: "users/u1/a.png" });
    for (const s of [
      "https://example.com/v0/b/acme/o/x",
      "https://firebasestorage.googleapis.com/v0/b/acme/o",
      "https://firebasestorage.googleapis.com/v0/b/acme/o/%E0%A4%A",
      "gs://acme",
      "gs://acme/",
      "users/u1/a.png",
      "not a url",
    ]) {
      assert.equal(parseStorageURL(s), undefined, s);
    }
  });
});

describe("rewriteURLs", () => {
  test("replaces mapped buckets at any depth and lists each rewrite", () => {
    const { data, rewrites } = rewriteURLs(
      {
        title: "Jazz night",
        photo: dl,
        gallery: [{ url: "gs://acme.appspot.com/flyers/1.png" }, { url: "gs://other-bucket/x.png" }],
        n: 3,
      },
      { buckets: { "acme.appspot.com": "uploads" } },
    );
    assert.deepEqual(data, {
      title: "Jazz night",
      photo: "/v1/buckets/uploads/objects/users/u1/a%20b.png",
      gallery: [{ url: "/v1/buckets/uploads/objects/flyers/1.png" }, { url: "gs://other-bucket/x.png" }],
      n: 3,
    });
    assert.deepEqual(
      rewrites.map((r) => r.field),
      ["photo", "gallery.0.url"],
    );
    assert.equal(rewrites[0].from, dl);
  });

  test("values that are no maps stay what they are", () => {
    const at = new Timestamp(5, 6000);
    const { data } = rewriteURLs({ a: dl, at, list: [{ at, u: dl }] }, { buckets: { "acme.appspot.com": "uploads" } });
    assert.equal(data.at, at);
    assert.equal((data.list as { at: unknown }[])[0].at, at);
  });

  test("to and rename", () => {
    const { data } = rewriteURLs(
      { a: dl },
      { buckets: { "acme.appspot.com": "uploads" }, rename: (n) => `imported/${n}`, to: (b, n) => `flyerbase://${b}/${n}` },
    );
    assert.deepEqual(data, { a: "flyerbase://uploads/imported/users/u1/a b.png" });
    assert.equal(storageAPIPath("b", "x/y z"), "/v1/buckets/b/objects/x/y%20z");
  });
});

describe("rewriteCollection against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  const settle = async (coll: string, n: number) => {
    for (let i = 0; i < 100 && (await db.collection(coll).limit(1000).get()).size !== n; i++) await new Promise((r) => setTimeout(r, 20));
  };

  test("dry run, then rewrite, then a second run finds nothing", async () => {
    const coll = "items/u1/photos";
    for (let i = 0; i < 5; i++) await db.doc(`${coll}/p${i}`).set({ text: i % 2 === 0 ? `gs://acme.appspot.com/p${i}.png` : "no link" });
    await settle(coll, 5);
    const opts = { db, collection: coll, buckets: { "acme.appspot.com": "uploads" }, pageSize: 2 };

    const dry = await rewriteCollection({ ...opts, dryRun: true });
    assert.deepEqual(dry, { scanned: 5, rewritten: 0, wouldRewrite: 3, changed: 0, fields: 3 });
    assert.equal((await db.doc(`${coll}/p0`).get()).data()?.text, "gs://acme.appspot.com/p0.png");

    const seen: string[] = [];
    const rep = await rewriteCollection({ ...opts, onDocument: (path, _r, outcome) => seen.push(`${path.split("/").pop()}:${outcome}`) });
    assert.equal(rep.scanned, 5);
    assert.equal(rep.rewritten, 3);
    assert.equal(rep.changed, 0);
    assert.deepEqual(seen.sort(), ["p0:rewritten", "p2:rewritten", "p4:rewritten"]);
    for (let i = 0; i < 100 && !String((await db.doc(`${coll}/p4`).get()).data()?.text).startsWith("/v1/"); i++) {
      await new Promise((r) => setTimeout(r, 20));
    }
    assert.equal((await db.doc(`${coll}/p4`).get()).data()?.text, "/v1/buckets/uploads/objects/p4.png");
    for (let i = 0; i < 100 && (await db.collection(coll).limit(1000).get()).docs.some((d) => String(d.data()?.text).startsWith("gs://")); i++) {
      await new Promise((r) => setTimeout(r, 20));
    }
    const again = await rewriteCollection(opts);
    assert.equal(again.rewritten, 0);
    assert.equal(again.scanned, 5);
  });

  test("times, bytes and the other types of a rewritten document stay", async () => {
    const ref = db.doc("items/u3/photos/p");
    const types = { at: "timestamp", "list.0.at": "timestamp", raw: "bytes", where: "geopoint", score: "double", none: "double" };
    const data = {
      text: dl, at: "2026-05-01T10:00:00.000005Z", list: [{ at: "2026-05-02T10:00:00.000000Z", u: dl }], raw: "AQI=", where: { latitude: 1, longitude: 2 }, score: 7, none: "NaN",
    };
    await db.request("POST", "/v1/batch", { writes: [{ op: "set", path: ref.path, data, types }] });
    await settle("items/u3/photos", 1);
    const before = await ref.get({ consistency: "strong" });
    assert.ok(before.get("at") instanceof Timestamp);
    const rep = await rewriteCollection({ db, collection: "items/u3/photos", buckets: { "acme.appspot.com": "uploads" } });
    assert.equal(rep.fields, 2);
    const after = await ref.get({ consistency: "strong" });
    const to = "/v1/buckets/uploads/objects/users/u1/a%20b.png";
    assert.deepEqual(after.raw(), { ...before.raw(), text: to, list: [{ at: (before.raw()!.list as { at: string }[])[0].at, u: to }] });
    assert.deepEqual(after.types, before.types);
    assert.equal(Object.keys(after.types!).length, 6);
  });

  test("a document written meanwhile is counted as changed", async () => {
    const coll = "items/u2/photos";
    await db.doc(`${coll}/a`).set({ text: "gs://acme.appspot.com/a.png" });
    await settle(coll, 1);
    const stale = await db.collection(coll).get();
    await db.doc(`${coll}/a`).set({ text: "gs://acme.appspot.com/a2.png" });
    // A client that read before the write: its version is stale now.
    const fake = Object.create(db) as Flyerbase;
    fake.collection = ((path: string) => {
      const real = db.collection(path);
      return Object.assign(Object.create(real), { limit: () => ({ get: async () => stale }) });
    }) as Flyerbase["collection"];
    const rep = await rewriteCollection({ db: fake, collection: coll, buckets: { "acme.appspot.com": "uploads" } });
    assert.equal(rep.changed, 1);
    assert.equal(rep.rewritten, 0);
    const again = await rewriteCollection({ db, collection: coll, buckets: { "acme.appspot.com": "uploads" } });
    assert.ok(again.rewritten + again.changed === 1);
  });
});
