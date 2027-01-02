import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { Flyerbase, type Data } from "@flyerbase/web";
import { StorageClient, StorageMirror, objectLedgerPath, type GcsBucket, type GcsMetadata } from "../src/index.js";
import { mirrorObjects } from "../src/functions.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

/** A Firebase bucket in memory. */
class FakeBucket implements GcsBucket {
  objs = new Map<string, { body: Buffer; meta: GcsMetadata }>();
  private gen = 1000;
  write(name: string, text: string, contentType = "image/png") {
    const g = ++this.gen;
    this.objs.set(name, { body: Buffer.from(text), meta: { name, generation: String(g), updated: new Date(Date.UTC(2026, 11, 20, 12, 0, 0, g)).toISOString(), contentType } });
  }
  file(name: string) {
    const gone = () => Object.assign(new Error("No such object"), { code: 404 });
    return {
      getMetadata: async (): Promise<[GcsMetadata]> => {
        const o = this.objs.get(name);
        if (!o) throw gone();
        return [{ ...o.meta }];
      },
      download: async (): Promise<[Buffer]> => {
        const o = this.objs.get(name);
        if (!o) throw gone();
        return [Buffer.from(o.body)];
      },
    };
  }
}

/** The Storage API's PUT and DELETE, in memory. */
async function fakeStorageAPI() {
  const objs = new Map<string, { body: string; type: string }>();
  const calls: string[] = [];
  const srv: Server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const m = /^\/v1\/buckets\/([^/]+)\/objects\/(.+)$/.exec(req.url ?? "");
      if (!m || req.headers.authorization !== "Bearer bridge-token") return res.writeHead(m ? 401 : 404).end();
      const key = `${decodeURIComponent(m[1])}/${m[2].split("/").map(decodeURIComponent).join("/")}`;
      calls.push(`${req.method} ${key}`);
      if (req.method === "PUT") {
        objs.set(key, { body: Buffer.concat(chunks).toString(), type: String(req.headers["content-type"]) });
        return res.writeHead(201, { "content-type": "application/json" }).end("{}");
      }
      if (req.method === "DELETE") {
        if (!objs.delete(key)) return res.writeHead(404).end('{"error":"not found"}');
        return res.writeHead(200, { "content-type": "application/json" }).end("{}");
      }
      res.writeHead(405).end();
    });
  });
  srv.listen(0, "127.0.0.1");
  await new Promise((r) => srv.once("listening", r));
  return { url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`, objs, calls, close: () => srv.close() };
}

describe("storage mirror", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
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
  const mirrorFor = (src: FakeBucket, rename?: (n: string) => string) =>
    new StorageMirror({ db, storage: new StorageClient({ url: api.url, token: () => "bridge-token" }), source: src, bucket: "uploads", rename });
  const ledger = async (name: string) => (await db.doc(objectLedgerPath("uploads", name)).get()).data() as Record<string, unknown> | undefined;
  /** Waits for the projection to show the ledger entry the last sync wrote. */
  const settled = async (name: string, src: FakeBucket) => {
    const o = src.objs.get(name);
    const ok = (l: Record<string, unknown> | undefined) => (o ? l?.hash === `gcs:${o.meta.generation}` : l?.deleted === true);
    for (let i = 0; i < 100 && !ok(await ledger(name)); i++) await new Promise((r) => setTimeout(r, 20));
    assert.ok(ok(await ledger(name)), `ledger of ${name}`);
  };

  test("uploads, updates and deletes converge, in any order and twice", async () => {
    const src = new FakeBucket();
    const m = mirrorFor(src);
    src.write("users/u1/a b.png", "v1");
    assert.equal(await m.sync("users/u1/a b.png", "finalized"), "uploaded");
    assert.deepEqual(api.objs.get("uploads/users/u1/a b.png"), { body: "v1", type: "image/png" });
    await settled("users/u1/a b.png", src);
    assert.equal(await m.sync("users/u1/a b.png", "finalized"), "duplicate", "a redelivery");

    src.write("users/u1/a b.png", "v2");
    assert.equal(await m.sync("users/u1/a b.png", "finalized"), "uploaded");
    await settled("users/u1/a b.png", src);
    // The v1 event arriving late reads the current state: nothing to do.
    assert.equal(await m.sync("users/u1/a b.png", "finalized"), "duplicate");
    assert.equal(api.objs.get("uploads/users/u1/a b.png")?.body, "v2");
    assert.equal((await ledger("users/u1/a b.png"))?.hash, `gcs:${src.objs.get("users/u1/a b.png")!.meta.generation}`);

    src.objs.delete("users/u1/a b.png");
    assert.equal(await m.sync("users/u1/a b.png", "deleted"), "deleted");
    assert.equal(api.objs.has("uploads/users/u1/a b.png"), false);
    await settled("users/u1/a b.png", src);
    assert.equal(await m.sync("users/u1/a b.png", "deleted"), "duplicate");
    // A finalized event delivered after the delete finds nothing to upload.
    assert.equal(await m.sync("users/u1/a b.png", "finalized"), "duplicate");
    assert.equal((await ledger("users/u1/a b.png"))?.deleted, true);
  });

  test("a name that a URL would turn into another one touches no other object", async () => {
    const src = new FakeBucket();
    const m = mirrorFor(src);
    src.write("odd/b.txt", "the good one");
    assert.equal(await m.sync("odd/b.txt", "finalized"), "uploaded");
    for (const name of ["odd/./b.txt", "odd/a/../b.txt", "odd//b.txt", "/odd/b.txt"]) {
      src.write(name, "another");
      await assert.rejects(m.sync(name, "finalized"), { status: 400 }, name);
      src.objs.delete(name);
      await assert.rejects(m.sync(name, "deleted"), { status: 400 }, name);
    }
    assert.equal(api.objs.get("uploads/odd/b.txt")?.body, "the good one");
  });

  test("the marker of an empty folder is no failure", async () => {
    const src = new FakeBucket();
    const m = mirrorFor(src);
    src.write("empty/", "");
    assert.equal(await m.sync("empty/", "finalized"), "folder");
    src.objs.delete("empty/");
    assert.equal(await m.sync("empty/", "deleted"), "folder");
  });

  test("a newer state mirrored during an upload is mirrored again", async () => {
    const src = new FakeBucket();
    const m = mirrorFor(src);
    src.write("race.png", "old");
    // Another instance already recorded a newer generation.
    await db.doc(objectLedgerPath("uploads", "race.png")).set({
      path: "objects/uploads/race.png", time: "2099-01-01T00:00:00.000000000Z", origin: "finalized", hash: "gcs:newer", deleted: false,
    } as Data);
    for (let i = 0; i < 100 && (await ledger("race.png"))?.hash !== "gcs:newer"; i++) await new Promise((r) => setTimeout(r, 20));
    api.calls.length = 0;
    assert.equal(await m.sync("race.png", "finalized"), "uploaded");
    assert.deepEqual(api.calls, ["PUT uploads/race.png", "PUT uploads/race.png"], "uploaded once more after losing the ledger");
  });

  test("a ledger entry that reads don't show yet is no failure", async () => {
    // The projection lags for as long as nobody asks for a version: reads show
    // the ledger as it was before the first sync.
    let lags = false;
    const late = new Flyerbase({
      url: emu.url,
      token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }),
      fetch: async (input, init) => {
        const read = (init?.method ?? "GET") === "GET" && !String(input).includes("minVersion=");
        if (lags && read) return new Response('{"error":"not found"}', { status: 404 });
        return fetch(input, init);
      },
    });
    const src = new FakeBucket();
    const m = new StorageMirror({ db: late, storage: new StorageClient({ url: api.url, token: () => "bridge-token" }), source: src, bucket: "uploads" });
    src.write("late.png", "v1");
    assert.equal(await m.sync("late.png", "finalized"), "uploaded");
    lags = true;
    src.objs.delete("late.png");
    assert.equal(await m.sync("late.png", "deleted"), "deleted");
    assert.equal(api.objs.has("uploads/late.png"), false);
    await settled("late.png", src);
  });

  test("rename maps names, and the triggers call sync", async () => {
    const src = new FakeBucket();
    const m = mirrorFor(src, (n) => `imported/${n}`);
    src.write("x.png", "x");
    const fns = mirrorObjects({ mirror: () => m, bucket: "acme.appspot.com" });
    const event = (type: string) => ({ type, data: { name: "x.png", bucket: "acme.appspot.com", generation: 1 } }) as never;
    assert.equal(await fns.finalized.run(event("google.cloud.storage.object.v1.finalized")), "uploaded");
    assert.equal(api.objs.get("uploads/imported/x.png")?.body, "x");
    src.objs.delete("x.png");
    await new Promise((r) => setTimeout(r, 50));
    assert.equal(await fns.deleted.run(event("google.cloud.storage.object.v1.deleted")), "deleted");
    assert.equal(api.objs.has("uploads/imported/x.png"), false);
  });
});
