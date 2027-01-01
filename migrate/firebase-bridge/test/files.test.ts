// getStorage: the calls of firebase-admin/storage against the emulator's Storage API.

import assert from "node:assert/strict";
import { mkdtemp, readFile, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { after, before, describe, test } from "node:test";
import { getStorage, Storage, StorageError, type Bucket } from "../src/files.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const code = (c: number) => (err: unknown) => err instanceof StorageError && err.code === c;

describe("getStorage", { skip: pg ? false : "FLYERBASE_TEST_PG not set" }, () => {
  let emulator: Emulator;
  let dir: string;
  const storage = (sub = "shop") =>
    new Storage({ url: emulator.url, token: async () => token({ sub, kind: "workload", roles: [] }), buckets: { "acme.appspot.com": "uploads", "acme-old": "archive" } });
  let bucket: Bucket;
  before(async () => {
    dir = await mkdtemp(path.join(tmpdir(), "files-"));
    await writeFile(path.join(dir, "schema.cedarschema"), `
entity Workload = { roles: Set<String> };
entity User = { roles: Set<String>, emailVerified: Bool };
entity Item;
entity Folder in [Folder];
entity StorageObject in [Folder] = { path: String, owner?: User, size: Long, contentType: String };
action readObject, writeObject, deleteObject appliesTo { principal: [Workload, User], resource: [StorageObject], context: {} };
`);
    await writeFile(path.join(dir, "files.cedar"), `@id("shop") permit (principal == Workload::"shop", action, resource);\n`);
    emulator = await startEmulator(["-rules", dir, "-types", "items=Item"]);
    bucket = storage().bucket("acme.appspot.com");
  });
  after(() => emulator?.stop());

  test("writes, reads and deletes a file", async () => {
    const file = bucket.file("users/ana/Füße & co.png");
    assert.deepEqual(await file.exists(), [false]);
    await file.save(Buffer.from([1, 2, 3, 4, 5]));
    assert.deepEqual(await file.exists(), [true]);
    assert.deepEqual((await file.download())[0], Buffer.from([1, 2, 3, 4, 5]));
    assert.deepEqual((await file.download({ start: 1, end: 2 }))[0], Buffer.from([2, 3]));
    const [meta] = await file.getMetadata();
    assert.deepEqual([meta.name, meta.bucket, meta.size, meta.contentType], ["users/ana/Füße & co.png", "uploads", 5, "image/png"]);

    const empty = bucket.file("empty");
    await empty.save("", { metadata: { contentType: "text/x-none" }, resumable: false });
    assert.equal((await empty.download())[0].length, 0);
    const [{ size, contentType }] = await empty.getMetadata();
    assert.deepEqual([size, contentType], [0, "text/x-none"]);

    await file.delete();
    await assert.rejects(file.delete(), code(404));
    await file.delete({ ignoreNotFound: true });
    await assert.rejects(file.download(), code(404));
    await assert.rejects(file.getMetadata(), code(404));
    await assert.rejects(file.copy("other"), code(404));
  });

  test("streams, and files on the disk", async () => {
    const big = Buffer.alloc(3 << 20, "abcdefg");
    await pipeline(Readable.from([big.subarray(0, 1000), big.subarray(1000)]), bucket.file("big.bin").createWriteStream({ contentType: "video/mp4" }));
    const at = path.join(dir, "big.mp4");
    assert.equal((await bucket.file("big.bin").download({ destination: at }))[0].length, 0);
    assert.ok(big.equals(await readFile(at)));
    const [up] = await bucket.upload(at, { destination: "copies/big" });
    assert.deepEqual([up.name, (await up.getMetadata())[0].contentType], ["copies/big", "video/mp4"]);
    assert.equal((await bucket.upload(at))[0].name, "big.mp4");
    await assert.rejects(pipeline(bucket.file("none").createReadStream(), bucket.file("x").createWriteStream()), code(404));
    assert.deepEqual(await bucket.file("x").exists(), [false]);
  });

  test("copies and moves, also to another bucket", async () => {
    await bucket.file("c/a.txt").save("a");
    const [b] = await bucket.file("c/a.txt").copy("c/b.txt");
    const [c] = await b.move(storage().bucket("acme-old").file("c.txt"));
    assert.deepEqual([c.bucket.name, String((await c.download())[0]), (await c.getMetadata())[0].contentType], ["archive", "a", "text/plain"]);
    await bucket.file("c/a.txt").rename("c/d.txt");
    assert.deepEqual((await bucket.getFiles({ prefix: "c/" }))[0].map((f) => f.name), ["c/d.txt"]);
  });

  test("lists by a prefix as Cloud Storage does", async () => {
    const names = ["p/ana.txt", "p/ana/1.txt", "p/ana/deep/er/2.txt", "p/anabel/3.txt", "p/bob.txt", "pq.txt"];
    for (const n of names) await bucket.file(n).save(n);
    const list = async (prefix?: string) => (await bucket.getFiles({ prefix }))[0].map((f) => f.name);
    for (const prefix of ["p", "p/", "p/ana", "p/ana/", "p/ana/d", "p/anab", "p/x", "p/ana/deep/er/2.txt"]) {
      assert.deepEqual(await list(prefix), names.filter((n) => n.startsWith(prefix)).sort(), prefix);
    }
    assert.ok((await list()).length >= names.length);
    assert.equal((await bucket.getFiles({ prefix: "p/bob" }))[0][0].metadata.size, 9);
    await assert.rejects(bucket.deleteFiles({ prefix: "" }), /say a prefix/);
    await bucket.deleteFiles({ prefix: "p/ana" });
    assert.deepEqual(await list("p"), ["p/bob.txt", "pq.txt"]);
  });

  test("refuses what would get lost", async () => {
    const file = bucket.file("kept.txt");
    await file.save("1", { preconditionOpts: { ifGenerationMatch: 0 } });
    await assert.rejects(file.save("2", { preconditionOpts: { ifGenerationMatch: 0 } }), code(412));
    for (const lost of [{ metadata: { metadata: { owner: "ana" } } }, { metadata: { cacheControl: "no-cache" } }, { public: true }, { gzip: true }]) {
      await assert.rejects(file.save("2", lost as never), /has no (metadata|cacheControl|public|gzip)/);
      assert.throws(() => file.createWriteStream(lost as never), StorageError);
    }
    assert.equal(String((await file.download())[0]), "1");
    await assert.rejects(storage("somebody").bucket("uploads").file("kept.txt").download(), code(403));
  });

  test("a signed address lasts as long as it is asked for, or is an error", async () => {
    const file = bucket.file("signed.txt");
    await file.save("hello");
    const [url] = await file.getSignedUrl({ version: "v4", action: "read", expires: Date.now() + 15 * 60_000 });
    assert.equal(await (await fetch(url)).text(), "hello");
    await assert.rejects(file.getSignedUrl({ action: "read", expires: "03-09-2491" }), /before expires/);
    await assert.rejects(file.getSignedUrl({ action: "read", expires: "never" }), /before expires/);
    await assert.rejects(file.getSignedUrl({ action: "write" as never, expires: 0 }), /only for reading/);
  });
});

test("finds the bucket that Flyerbase has for a name", async () => {
  for (const name of ["FLYERBASE_STORAGE_URL", "FLYERBASE_BUCKETS", "FIREBASE_CONFIG"]) delete process.env[name];
  assert.equal(getStorage().bucket("uploads").name, "uploads");
  assert.throws(() => getStorage().bucket("acme.appspot.com"), /FLYERBASE_BUCKETS=acme.appspot.com=NAME/);
  assert.throws(() => getStorage().bucket(), /no default bucket/);
  process.env.FLYERBASE_BUCKETS = "acme.appspot.com=uploads";
  assert.equal(getStorage().bucket("gs://acme.appspot.com/").name, "uploads");
  assert.equal(getStorage({ name: "app" }).bucket().name, "uploads");
  process.env.FLYERBASE_BUCKETS = "media=uploads,uploads=old";
  assert.throws(() => getStorage().bucket("uploads"), /also the one that media is/);
  process.env.FLYERBASE_BUCKETS = "acme.appspot.com=uploads,b.acme.example=backups";
  assert.throws(() => getStorage().bucket(), /no default bucket/);
  process.env.FIREBASE_CONFIG = JSON.stringify({ storageBucket: "b.acme.example" });
  assert.equal(getStorage().bucket().name, "backups");
  await assert.rejects(getStorage().bucket().file("x").exists(), /getStorage needs FLYERBASE_STORAGE_URL/);
});
