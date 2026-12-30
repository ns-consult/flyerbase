// The way back for Cloud Storage: what changed on Flyerbase reaches the
// Firebase bucket, and the report says when old readers can use it (#1045).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, type Data } from "@flyerbase/web";
import {
  StorageClient,
  StorageMirror,
  isReturned,
  md5,
  objectRecordPath,
  objectReferences,
  readCurrent,
  returnMark,
  startStorageSwitch,
  storageReturn,
  storageReturnPath,
  type StorageReturnOptions,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";
import { FakeBucket, fakeStorageAPI } from "./fake-storage.js";

const url = (name: string, token: string) => `https://firebasestorage.googleapis.com/v0/b/acme.appspot.com/o/${encodeURIComponent(name)}?alt=media&token=${token}`;

describe("a storage slice comes back", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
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

  /** A slice with five files under shared/, mirrored, and moved to Flyerbase. */
  const start = async (bucket: string, moved = true) => {
    const firebase = new FakeBucket();
    const storage = new StorageClient({ url: api.url, token: () => "bridge-token" });
    const metadata = { keys: ["workflow"] };
    const opts: StorageReturnOptions = { name: bucket, db, storage, firebase, bucket, prefix: "shared/", metadata, firebaseBucket: "acme.appspot.com", references: [] };
    const mirror = (owns?: (n: string) => boolean) => new StorageMirror({ db, storage, source: firebase, bucket, metadata, owns });
    for (const n of ["keep", "over", "gone", "tags", "sub/deep"]) {
      firebase.write(`shared/${n}`, `${n} from firebase`, { workflow: "w", firebaseStorageDownloadTokens: `t-${n}` });
      await mirror().sync(`shared/${n}`, "finalized");
    }
    firebase.write("private/x", "not in the slice");
    if (moved) assert.deepEqual((await startStorageSwitch(opts)).baseline.equal, true);
    // Firebase's clock goes on from the real time, as the baseline has it.
    firebase.clock = Date.now() + 5;
    firebase.writes = [];
    const key = (n: string) => `${bucket}/shared/${n}`;
    const put = (n: string, body: string, type = "text/plain") => api.objs.set(key(n), { body: Buffer.from(body), type });
    /** What a Firebase client gets. */
    const reads = (n: string) => {
      const o = firebase.objs.get(`shared/${n}`);
      return o && [o.body.toString(), o.meta.contentType, o.meta.metadata?.workflow, o.meta.metadata?.firebaseStorageDownloadTokens];
    };
    const change = () => {
      put("new", "new on flyerbase");
      put("over", "over on flyerbase", "image/png");
      api.objs.delete(key("gone"));
    };
    return { firebase, opts, mirror, put, reads, change, key };
  };

  test("a new file, an overwritten one and a deleted one, with a crash on the way", async () => {
    const w = await start("ret");
    w.change();
    const ref = objectRecordPath("ret", "shared/tags");
    await db.doc(ref).set({ ...(await readCurrent(db, ref)).data(), metadata: { workflow: "changed" } } as Data);
    let n = 0;
    w.firebase.before = () => {
      if (++n === 2) throw new Error("the connection broke");
    };
    const first = await storageReturn(w.opts);
    assert.deepEqual([first.ready, first.counts.failed], [false, 1]);
    assert.match(first.problems.map((p) => p.problem).join(), /connection broke/);
    w.firebase.before = undefined;
    const second = await storageReturn(w.opts);
    assert.deepEqual([second.ready, second.reasons, second.verified, second.counts.failed], [true, [], 5, undefined]);
    assert.deepEqual([w.reads("new"), w.reads("over"), w.reads("gone"), w.reads("keep"), w.reads("tags")], [
      ["new on flyerbase", "text/plain", undefined, undefined],
      ["over on flyerbase", "image/png", "w", "t-over"],
      undefined,
      ["keep from firebase", "image/png", "w", "t-keep"],
      ["tags from firebase", "image/png", "changed", "t-tags"],
    ]);
    assert.deepEqual([...w.firebase.writes].sort(), ["delete shared/gone", "metadata shared/tags", "save shared/new", "save shared/over"], "each once, and nothing outside the slice");
    const third = await storageReturn(w.opts);
    assert.deepEqual([third.ready, third.counts], [true, { duplicate: 5 }]);
    assert.equal(w.firebase.writes.length, 4);
    assert.equal(((await readCurrent(db, storageReturnPath("ret"))).data() as { ready: boolean }).ready, true);
  });

  test("copied objects don't come round again, and the next upload does", async () => {
    const w = await start("loop");
    w.change();
    // While Flyerbase owns the prefix, a late event of an old upload does nothing.
    api.calls.length = 0;
    assert.equal(await w.mirror((n) => !n.startsWith("shared/")).sync("shared/over", "finalized"), "echo");
    assert.ok((await storageReturn(w.opts)).ready);
    // Firebase owns it again: its triggers bring what was copied, twice.
    for (const n of ["new", "over", "new", "over"]) assert.ok(["echo", "duplicate"].includes(await w.mirror().sync(`shared/${n}`, "finalized")));
    assert.equal(await w.mirror().sync("shared/gone", "deleted"), "duplicate");
    assert.deepEqual(api.calls.filter((c) => c.startsWith("PUT")), []);
    const o = w.firebase.objs.get("shared/new")!;
    assert.ok(isReturned(o.meta) && o.meta.metadata![returnMark] === md5(o.body));
    w.firebase.write("shared/new", "by an old client");
    assert.equal(await w.mirror().sync("shared/new", "finalized"), "uploaded");
    assert.equal(api.objs.get(w.key("new"))!.body.toString(), "by an old client");
    assert.deepEqual((await readCurrent(db, objectRecordPath("loop", "shared/new"))).data()!.omitted, [], "the mark isn't the app's");
  });

  test("an upload that Firebase took after the switch stays, and blocks", async () => {
    const w = await start("late");
    w.change();
    w.firebase.write("shared/over", "late client");
    w.firebase.write("shared/gone", "late client");
    w.firebase.write("shared/only-there", "late client");
    const r = await storageReturn(w.opts);
    assert.deepEqual([r.ready, r.counts.conflict, r.counts.copied], [false, 3, 1]);
    assert.deepEqual([w.reads("over")![0], w.reads("gone")![0], w.reads("only-there")![0]], ["late client", "late client", "late client"]);
  });

  test("a stale copy loses to one that was faster", async () => {
    const w = await start("race");
    w.put("over", "one");
    w.firebase.before = (what, name) => {
      if (what !== "save" || name !== "shared/over") return;
      w.firebase.before = undefined;
      // Another run copies a later version first.
      w.put("over", "two");
      w.firebase.write(name, "two", { [returnMark]: md5(Buffer.from("two")) }, { contentType: "text/plain" });
    };
    const r = await storageReturn(w.opts);
    assert.deepEqual([r.ready, w.reads("over")![0]], [true, "two"]);
    assert.deepEqual(w.firebase.writes.filter((x) => x === "save shared/over"), [], "the older copy was refused");
  });

  test("without proof nothing is deleted or overwritten", async () => {
    const w = await start("noproof", false);
    w.change();
    const r = await storageReturn(w.opts);
    assert.deepEqual([r.ready, r.counts.unproven, r.counts.copied], [false, 2, 1]);
    assert.match(r.reasons.join(), /no baseline/);
    assert.deepEqual([w.reads("gone")![0], w.reads("over")![0]], ["gone from firebase", "over from firebase"]);

    // A baseline that wasn't equal is no proof of a delete either.
    const v = await start("unequal", false);
    v.firebase.write("shared/never-mirrored", "x");
    assert.equal((await startStorageSwitch(v.opts)).baseline.equal, false);
    const q = await storageReturn(v.opts);
    assert.deepEqual([q.ready, v.reads("never-mirrored")![0]], [false, "x"]);
  });

  test("a listing that breaks off, and missing bytes, block it", async () => {
    const w = await start("broken");
    w.change();
    const list = w.firebase.getFiles.bind(w.firebase);
    w.firebase.getFiles = async (q) => {
      if (q.pageToken) throw new Error("listing failed");
      return list(q);
    };
    const r = await storageReturn(w.opts);
    assert.equal(r.ready, false);
    assert.match(r.reasons.join(), /could not be listed or compared in full: listing failed/);
    assert.ok(w.reads("gone"), "nothing is done on half a list");
    w.firebase.getFiles = list;

    const get = w.opts.storage.get.bind(w.opts.storage);
    w.opts.storage.get = async (b, n) => {
      if (n === "shared/keep") throw new Error("the store answered 500");
      return get(b, n);
    };
    const s = await storageReturn(w.opts);
    assert.deepEqual([s.ready, s.counts.failed], [false, 1]);
    assert.ok(w.reads("keep"));
  });

  test("records that plain reads don't show yet don't spoil the baseline", async () => {
    const w = await start("lag", false);
    // The projection lags for as long as nobody asks for a version.
    const late = new Flyerbase({
      url: emu.url,
      token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }),
      fetch: async (input, init) => {
        const read = (init?.method ?? "GET") === "GET" && !String(input).includes("minVersion=");
        return read ? new Response('{"error":"not found"}', { status: 404 }) : fetch(input, init);
      },
    });
    const { baseline, report } = await startStorageSwitch({ ...w.opts, db: late });
    assert.deepEqual([baseline.equal, report.matched, report.counts], [true, 5, {}]);
  });

  test("references in documents still open", async () => {
    const w = await start("refs");
    w.change();
    const docs = new FakeSource();
    docs.put("posts/p1", { cover: url("shared/over", "t-over"), gallery: [{ src: "gs://acme.appspot.com/shared/new" }], other: "https://example.com/a.png" }, 1);
    docs.put("posts/p1/notes/n1", { file: url("shared/sub/deep", "t-sub/deep") }, 1);
    docs.put("posts/p2", { elsewhere: "gs://another-bucket/x" }, 1);
    const refs = () => objectReferences(docs, ["posts"], 1);
    const r = await storageReturn({ ...w.opts, references: refs() });
    assert.deepEqual([r.ready, r.references, r.broken], [true, 3, 0], JSON.stringify(r));

    docs.put("posts/p3", { a: url("shared/gone", "t-gone"), b: url("shared/keep", "another"), c: "/v1/buckets/refs/objects/shared/keep" }, 1);
    const s = await storageReturn({ ...w.opts, references: refs() });
    assert.deepEqual([s.ready, s.references, s.broken], [false, 6, 3]);
    assert.deepEqual(s.problems.map((p) => p.name), ["posts/p3 a", "posts/p3 b", "posts/p3 c"]);
    assert.match((await storageReturn({ ...w.opts, references: undefined })).reasons.join(), /not checked/);
  });
});
