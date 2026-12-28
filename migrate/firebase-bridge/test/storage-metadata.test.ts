// Selected object metadata, edits of the metadata alone, and the check that
// compares both buckets (#1044).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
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
  type GcsListing,
  type GcsMetadata,
  type ObjectRecord,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

/** A Firebase bucket in memory, with generations and metadata revisions. */
export class FakeBucket implements GcsListing {
  objs = new Map<string, { body: Buffer; meta: GcsMetadata }>();
  private clock = Date.UTC(2026, 11, 20, 12);
  /** Runs once, between a read of the metadata and the download. */
  midway?: () => void;
  private stamp = () => new Date((this.clock += 1)).toISOString();
  write(name: string, text: string, metadata?: Record<string, string>, more: GcsMetadata = {}) {
    const updated = this.stamp();
    const body = Buffer.from(text);
    this.objs.set(name, { body, meta: { bucket: "acme.appspot.com", name, generation: String(this.clock * 1000), metageneration: "1", updated, contentType: "image/png", size: String(body.length), md5Hash: md5(body), metadata, ...more } });
  }
  edit(name: string, change: Partial<GcsMetadata>, sameTime = false) {
    const o = this.objs.get(name)!;
    o.meta = { ...o.meta, ...change, metageneration: String(Number(o.meta.metageneration) + 1), updated: sameTime ? o.meta.updated : this.stamp() };
  }
  file(name: string, opts: { generation?: string | number } = {}) {
    const get = () => {
      const o = this.objs.get(name);
      if (!o || (opts.generation !== undefined && String(opts.generation) !== o.meta.generation)) throw Object.assign(new Error("No such object"), { code: 404 });
      return o;
    };
    return {
      getMetadata: async (): Promise<[GcsMetadata]> => {
        const m = structuredClone(get().meta);
        const f = this.midway;
        this.midway = undefined;
        f?.();
        return [m];
      },
      download: async (): Promise<[Buffer]> => [Buffer.from(get().body)],
    };
  }
  async getFiles(q: { prefix?: string; pageToken?: string }): Promise<[{ name: string; metadata: GcsMetadata }[], { pageToken?: string } | null]> {
    const names = [...this.objs.keys()].filter((n) => n.startsWith(q.prefix ?? "")).sort();
    const from = q.pageToken ? names.indexOf(q.pageToken) : 0;
    const files = names.slice(from, from + 2).map((name) => ({ name, metadata: this.objs.get(name)!.meta }));
    return [files, from + 2 < names.length ? { pageToken: names[from + 2] } : null];
  }
}

/** The Storage API in memory: upload, signed download, delete and listing. */
export async function fakeStorageAPI() {
  const objs = new Map<string, { body: Buffer; type: string }>();
  const calls: string[] = [];
  const srv = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const u = new URL(req.url!, "http://x");
      const json = (status: number, v: unknown) => res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(v));
      if (u.pathname.startsWith("/signed/")) {
        const o = objs.get(decodeURIComponent(u.pathname.slice("/signed/".length)));
        return o && !req.headers.authorization ? res.writeHead(200).end(o.body) : res.writeHead(o ? 400 : 404).end();
      }
      if (req.headers.authorization !== "Bearer bridge-token") return json(401, {});
      const m = /^\/v1\/buckets\/([^/]+)\/objects(?:\/(.+))?$/.exec(u.pathname)!;
      const bucket = decodeURIComponent(m[1]);
      if (m[2] === undefined) {
        const folder = u.searchParams.get("folder") ? `${u.searchParams.get("folder")}/` : "";
        const below = [...objs].filter(([k]) => k.startsWith(`${bucket}/${folder}`)).map(([k, o]) => ({ name: k.slice(bucket.length + 1), size: o.body.length, contentType: o.type }));
        const all = [
          ...below.filter((f) => !f.name.slice(folder.length).includes("/")).map((file) => ({ file, folder: "" })),
          ...[...new Set(below.filter((f) => f.name.slice(folder.length).includes("/")).map((f) => folder + f.name.slice(folder.length).split("/")[0]))].map((name) => ({ file: undefined, folder: name })),
        ];
        const from = Number(u.searchParams.get("pageToken") ?? 0);
        const page = all.slice(from, from + 2);
        return json(200, { files: page.flatMap((x) => (x.file ? [x.file] : [])), folders: page.flatMap((x) => (x.folder ? [x.folder] : [])), ...(from + 2 < all.length ? { nextPageToken: String(from + 2) } : {}) });
      }
      const key = `${bucket}/${m[2].split("/").map(decodeURIComponent).join("/")}`;
      calls.push(`${req.method} ${key}`);
      const o = objs.get(key);
      if (req.method === "PUT") {
        const body = Buffer.concat(chunks);
        objs.set(key, { body, type: String(req.headers["content-type"]) });
        return json(201, { md5Hash: md5(body) });
      }
      if (!o) return json(404, { error: "not found" });
      if (req.method === "GET") return json(200, { url: `http://${req.headers.host}/signed/${encodeURIComponent(key)}` });
      objs.delete(key);
      return json(200, {});
    });
  });
  srv.listen(0, "127.0.0.1");
  await new Promise((r) => srv.once("listening", r));
  return { url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`, objs, calls, close: () => srv.close() };
}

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
