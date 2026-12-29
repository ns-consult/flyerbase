// Selected object metadata, edits of the metadata alone, and the check that
// compares both buckets (#1044).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "@flyerbase/web";
import {
  StorageClient,
  StorageMirror,
  md5,
  objectRecordPath,
  readCurrent,
  selectMetadata,
  storageParity,
  storageParityMetrics,
  type ObjectRecord,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeBucket, fakeStorageAPI } from "./fake-storage.js";

test("only what is listed is selected, and no credentials", () => {
  const meta = { metadata: { workflow: "in", stage: 2, firebaseStorageDownloadTokens: "t", note: "n" } };
  assert.deepEqual(selectMetadata(meta, { keys: ["workflow", "stage", "absent"] }), { metadata: { workflow: "in", stage: "2" }, omitted: ["firebaseStorageDownloadTokens", "note"] });
  assert.deepEqual(selectMetadata(meta, undefined).metadata, {});
  const make = (keys: string[], credentials?: boolean) => new StorageMirror({ metadata: { keys, credentials } } as never);
  assert.throws(() => make(["firebaseStorageDownloadTokens"], true), /not copied/);
  for (const k of ["uploadToken", "client_secret", "API-Key"]) {
    assert.throws(() => make([k]), /credential/);
    make([k], true);
  }
});

describe("object metadata", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let api: Awaited<ReturnType<typeof fakeStorageAPI>>;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    api = await fakeStorageAPI();
  });
  after(async () => {
    api?.close();
    await emu?.stop();
  });
  const metadata = { keys: ["workflow", "stage"] };
  const setup = (bucket: string, withMetadata = true) => {
    const src = new FakeBucket();
    const storage = new StorageClient({ url: api.url, token: () => "bridge-token" });
    const m = () => new StorageMirror({ db, storage, source: src, bucket, ...(withMetadata ? { metadata } : {}) });
    const record = async (name: string) => (await readCurrent(db, objectRecordPath(bucket, name))).data() as ObjectRecord | undefined;
    const check = async (more = {}) => {
      const { version } = await db.doc("_mirror/head").set({ path: `${Math.random()}` });
      await db.doc("_mirror/head").get({ minVersion: version });
      return storageParity({ db, storage, source: src, bucket, metadata, ...more });
    };
    return { src, m, record, check, puts: () => api.calls.filter((c) => c.startsWith(`PUT ${bucket}/`)).length };
  };

  test("an upload, a tag added and removed, a replacement and a delete", async () => {
    const { src, m, record, check, puts } = setup("tags");
    src.write("in/a.png", "v1", { workflow: "scan", firebaseStorageDownloadTokens: "secret-value" });
    assert.equal(await m().sync("in/a.png", "finalized"), "uploaded");
    const r = (await record("in/a.png"))!;
    const { meta } = src.objs.get("in/a.png")!;
    assert.deepEqual([r.metadata, r.omitted, r.size, r.md5Hash, r.contentType], [{ workflow: "scan" }, ["firebaseStorageDownloadTokens"], 2, md5(Buffer.from("v1")), "image/png"]);
    assert.deepEqual([r.source.bucket, r.source.name, r.source.generation, r.source.metageneration], ["acme.appspot.com", "in/a.png", meta.generation, "1"]);
    assert.ok(!JSON.stringify(r).includes("secret-value"));
    assert.equal(await m().sync("in/a.png", "finalized"), "duplicate");

    src.edit("in/a.png", { metadata: { workflow: "scan", stage: "2" } });
    assert.equal((await check()).counts.metadata_differs, 1);
    assert.equal(await m().sync("in/a.png", "metadataUpdated"), "metadata");
    assert.deepEqual((await record("in/a.png"))!.metadata, { workflow: "scan", stage: "2" });
    assert.equal((await record("in/a.png"))!.md5Hash, r.md5Hash);
    src.edit("in/a.png", { metadata: { stage: "2" } }, true); // within the same millisecond
    assert.equal(await m().sync("in/a.png", "metadataUpdated"), "metadata");
    assert.deepEqual((await record("in/a.png"))!.metadata, { stage: "2" });
    assert.equal(await m().sync("in/a.png", "metadataUpdated"), "duplicate");
    assert.equal(puts(), 1, "the file was uploaded once");
    const ok = await check({ bytes: true });
    assert.deepEqual([ok.total, ok.matched, ok.omitted], [0, 1, {}]);

    src.write("in/a.png", "version 2", { workflow: "done" });
    assert.equal(await m().sync("in/a.png", "finalized"), "uploaded");
    assert.deepEqual([(await record("in/a.png"))!.metadata, api.objs.get("tags/in/a.png")!.body.toString()], [{ workflow: "done" }, "version 2"]);
    src.objs.delete("in/a.png");
    assert.equal(await m().sync("in/a.png", "deleted"), "deleted");
    assert.equal(await record("in/a.png"), undefined);
    assert.equal(await m().sync("in/a.png", "metadataUpdated"), "duplicate", "an edit that arrives after the delete");
  });

  test("a slower instance can't put an older revision back", async () => {
    const { src, m, record, puts } = setup("slow");
    src.write("a", "v1", { workflow: "one" });
    await m().sync("a", "finalized");
    src.edit("a", { metadata: { workflow: "two" } });
    // This one reads revision 2, and another mirrors revision 3 before it writes.
    let other: Promise<unknown> = Promise.resolve();
    const slow = new StorageMirror({
      db, bucket: "slow", metadata, storage: new StorageClient({ url: api.url, token: () => "bridge-token" }),
      source: { file: (n, o) => ({ ...src.file(n, o), getMetadata: async () => {
        const got = await src.file(n, o).getMetadata();
        src.edit("a", { metadata: { workflow: "three" } }, true);
        await (other = m().sync("a", "metadataUpdated"));
        return got;
      } }) },
    });
    assert.equal(await slow.sync("a", "metadataUpdated"), "duplicate");
    assert.equal(await other, "metadata");
    assert.deepEqual((await record("a"))!.metadata, { workflow: "three" });
    assert.equal(puts(), 1);
  });

  test("metadata and bytes are of one generation", async () => {
    const { src, m, record } = setup("pair");
    src.write("a", "old", { workflow: "old" });
    src.midway = () => src.write("a", "new", { workflow: "new" });
    assert.equal(await m().sync("a", "finalized"), "duplicate", "replaced meanwhile");
    assert.equal(api.objs.has("pair/a"), false, "never the new bytes with the old metadata");
    assert.equal(await m().sync("a", "finalized"), "uploaded");
    assert.deepEqual([(await record("a"))!.metadata, api.objs.get("pair/a")!.body.toString()], [{ workflow: "new" }, "new"]);
  });

  test("turned on for objects that are mirrored already, and a longer list", async () => {
    const { src, m, record, puts } = setup("later");
    const before = setup("later", false);
    src.write("a", "v1", { workflow: "one", note: "n" });
    before.src.objs = src.objs;
    assert.equal(await before.m().sync("a", "finalized"), "uploaded");
    assert.equal(await record("a"), undefined);
    assert.equal(await m().sync("a", "metadataUpdated"), "metadata");
    assert.deepEqual((await record("a"))!.metadata, { workflow: "one" });
    const longer = new StorageMirror({ db, bucket: "later", source: src, storage: new StorageClient({ url: api.url, token: () => "bridge-token" }), metadata: { keys: ["workflow", "note"] } });
    assert.equal(await longer.sync("a", "metadataUpdated"), "metadata");
    assert.deepEqual((await record("a"))!.metadata, { workflow: "one", note: "n" });
    assert.equal(puts(), 1);
  });

  test("the check finds every kind of difference", async () => {
    const { src, m, check } = setup("check");
    const names = ["same", "size", "bytes", "type", "tag", "gone", "x/y/deep", "x/only-firebase", "zipped"];
    for (const n of names) src.write(n, `text of ${n}`, { workflow: "w", private: "p" }, n === "zipped" ? { contentEncoding: "gzip", size: "5", md5Hash: "AAAA" } : {});
    src.write("folder/", "");
    for (const n of names) await m().sync(n, "finalized");
    assert.equal((await check()).total, 0);
    const put = (n: string, body: string, type = "image/png") => api.objs.set(`check/${n}`, { body: Buffer.from(body), type });
    put("size", "short");
    put("bytes", "TEXT of bytes");
    src.edit("type", { contentType: "image/jpeg" });
    await m().sync("type", "metadataUpdated");
    src.edit("tag", { metadata: { workflow: "other" } });
    src.objs.delete("gone");
    api.objs.delete("check/x/only-firebase");
    put("x/unknown", "?");
    src.write("x/unknown", "?");
    const r = await check();
    const kinds = Object.fromEntries(r.differences.map((d) => [d.name, d.kind]));
    const expected = { size: "bytes_differ", type: "content_type_differs", tag: "metadata_differs", gone: "missing_in_firebase", "x/only-firebase": "missing_in_flyerbase", "x/unknown": "unproven" };
    assert.deepEqual(kinds, expected);
    assert.deepEqual([r.firebase, r.flyerbase, r.matched, r.omitted, r.unsupported], [9, 9, 4, { private: 7 }, { contentEncoding: 1 }]);
    const deep = await check({ bytes: true });
    const { "x/unknown": _, ...rest } = expected;
    assert.deepEqual(Object.fromEntries(deep.differences.map((d) => [d.name, d.kind])), { ...rest, bytes: "bytes_differ" });
    const part = await check({ prefix: "x/" });
    assert.deepEqual([part.firebase, part.flyerbase, part.total], [3, 2, 2]);
    assert.match(storageParityMetrics(r), /^firebase_storage_parity_differences\{bucket="check",kind="unproven"\} 1$/m);
    assert.equal((await check({ now: () => new Date(Date.UTC(2026, 11, 20, 12)) })).skipped, 9, "changed just now");
  });
});
