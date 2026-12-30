import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { chmodSync, cpSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { networkInterfaces, tmpdir } from "node:os";
import path from "node:path";
import { describe, test } from "node:test";
import { fileURLToPath } from "node:url";

const bridgeRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const mainScript = path.join(bridgeRoot, "dist/src/run-function-main.js");
const bridgeNodeModules = path.join(bridgeRoot, "node_modules");

function randHex(bytes = 4): string {
  return randomBytes(bytes).toString("hex");
}

async function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = createServer();
    srv.unref();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const addr = srv.address();
      if (!addr || typeof addr === "string") {
        srv.close(() => reject(new Error("failed to allocate port")));
        return;
      }
      const { port } = addr;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

interface AppDir {
  dir: string;
  cleanup(): void;
}

/** Creates a temp app directory with node_modules wired (optionally with its own copied firebase-functions). */
function makeAppDir(opts: { ownFirebaseFunctionsVersion?: string; cjs?: boolean } = {}): AppDir {
  const dir = realpathSync(mkdtempSync(path.join(tmpdir(), "fb-run-fn-")));
  writeFileSync(path.join(dir, "package.json"), JSON.stringify({ name: "test-app", type: opts.cjs ? "commonjs" : "module" }));
  const nm = path.join(dir, "node_modules");
  mkdirSync(nm, { recursive: true });
  for (const entry of readdirSync(bridgeNodeModules)) {
    if (entry === ".bin") continue;
    const src = path.join(bridgeNodeModules, entry);
    const dst = path.join(nm, entry);
    if (opts.ownFirebaseFunctionsVersion && entry === "firebase-functions") {
      cpSync(realpathSync(src), dst, { recursive: true, dereference: true });
      const pkgPath = path.join(dst, "package.json");
      chmodSync(pkgPath, 0o644);
      const pkg = JSON.parse(readFileSync(pkgPath, "utf8")) as Record<string, unknown>;
      pkg.version = opts.ownFirebaseFunctionsVersion;
      writeFileSync(pkgPath, JSON.stringify(pkg, null, 2));
    } else {
      symlinkSync(realpathSync(src), dst);
    }
  }
  return {
    dir,
    cleanup() {
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

interface RunningRunner {
  port: number;
  url: string;
  logs(): string;
  post(headers: Record<string, string>, body?: unknown): Promise<{ status: number; text: string }>;
  stop(): Promise<void>;
}

async function startRunner(modulePath: string, exportName: string, opts: { cwd?: string; env?: Record<string, string> } = {}): Promise<RunningRunner> {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}/`;
  let output = "";
  let exited = false;
  let exitCode: number | null = null;

  const child: ChildProcess = spawn(process.execPath, [mainScript, modulePath, exportName], {
    cwd: opts.cwd ?? bridgeRoot,
    env: { ...process.env, PORT: String(port), GCLOUD_PROJECT: "demo-project", ...opts.env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout?.on("data", (c: Buffer) => {
    output += c.toString("utf8");
  });
  child.stderr?.on("data", (c: Buffer) => {
    output += c.toString("utf8");
  });
  child.on("exit", (code) => {
    exited = true;
    exitCode = code;
  });

  const stop = async () => {
    if (exited) return;
    child.kill("SIGTERM");
    await new Promise<void>((resolve) => {
      const timer = setTimeout(() => {
        if (!exited) child.kill("SIGKILL");
        resolve();
      }, 3000);
      child.once("exit", () => {
        clearTimeout(timer);
        resolve();
      });
    });
  };

  // Wait up to 10s for the port to accept TCP connections.
  const deadline = Date.now() + 10_000;
  while (Date.now() < deadline) {
    if (exited) {
      throw new Error(`runner exited early with code ${exitCode}:\n${output}`);
    }
    const ready = await new Promise<boolean>((resolve) => {
      const req = fetch(url, { method: "HEAD", signal: AbortSignal.timeout(500) });
      req.then(() => resolve(true), () => resolve(false));
    });
    if (ready) break;
    await new Promise((r) => setTimeout(r, 50));
  }
  if (exited) {
    throw new Error(`runner exited before listening (code ${exitCode}):\n${output}`);
  }

  return {
    port,
    url,
    logs: () => output,
    async post(headers: Record<string, string>, body?: unknown) {
      const raw = typeof body === "string" ? body : body === undefined ? "" : JSON.stringify(body);
      const res = await fetch(url, {
        method: "POST",
        headers: { "content-type": "application/json", ...headers },
        body: raw,
        signal: AbortSignal.timeout(10_000),
      });
      const text = await res.text();
      return { status: res.status, text };
    },
    stop,
  };
}

async function runUntilExit(args: string[], opts: { cwd?: string; env?: Record<string, string> } = {}): Promise<{ code: number | null; output: string }> {
  const port = await freePort();
  return new Promise((resolve, reject) => {
    let output = "";
    const child = spawn(process.execPath, [mainScript, ...args], {
      cwd: opts.cwd ?? bridgeRoot,
      env: { ...process.env, PORT: String(port), GCLOUD_PROJECT: "demo-project", ...opts.env },
      stdio: ["ignore", "pipe", "pipe"],
    });
    child.stdout?.on("data", (c: Buffer) => {
      output += c.toString("utf8");
    });
    child.stderr?.on("data", (c: Buffer) => {
      output += c.toString("utf8");
    });
    const timer = setTimeout(() => {
      child.kill("SIGKILL");
      reject(new Error(`process did not exit within 10s (output: ${output})`));
    }, 10_000);
    child.on("exit", (code) => {
      clearTimeout(timer);
      resolve({ code, output });
    });
    child.on("error", (err) => {
      clearTimeout(timer);
      reject(err);
    });
  });
}

function docHeaders(kind: "created" | "updated" | "deleted", docPath: string, id: string, time: string): Record<string, string> {
  return {
    "ce-specversion": "1.0",
    "ce-id": id,
    "ce-type": `dev.flyerbase.document.v1.${kind}`,
    "ce-source": "//flyerbase/projects/demo-project/envs/prod/databases/default",
    "ce-subject": `documents/${docPath}`,
    "ce-time": time,
  };
}

function readRecords(file: string): unknown[] {
  if (!existsSync(file)) return [];
  const raw = readFileSync(file, "utf8").trim();
  if (!raw) return [];
  return raw.split("\n").map((line) => JSON.parse(line));
}

describe("run-function", () => {
  test("demo", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "receipts.jsonl");
    const appMod = path.join(app.dir, "index.js");
    writeFileSync(
      appMod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";

export const sendNotification = onDocumentCreated("orders/{orderId}", async (event) => {
  const d = event.data.data();
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    id: event.id,
    time: event.time,
    orderId: event.params.orderId,
    total: d.total,
    when: d.when.toDate().toISOString(),
    owner: d.owner.path,
    raw: Buffer.from(d.raw).toString("utf8"),
    lat: d.loc.latitude,
    lng: d.loc.longitude,
  }) + "\\n");
});
`,
    );

    console.log("program: node dist/src/run-function-main.js ./app/index.js sendNotification");
    if (!existsSync(mainScript)) {
      console.log("result: dist/src/run-function-main.js does not exist yet");
      app.cleanup();
      assert.fail("dist/src/run-function-main.js is missing");
    }

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(appMod, "sendNotification");
      const okRes = await runner.post(
        docHeaders("created", "orders/ord-1", "evt-demo-1", "2026-12-29T12:00:00.123456Z"),
        {
          new: {
            total: 42,
            when: "2026-12-29T12:00:00.123456Z",
            owner: "users/ada",
            raw: Buffer.from("hello").toString("base64"),
            loc: { latitude: 52.5, longitude: 13.4 },
          },
          types: { when: "timestamp", owner: "reference", raw: "bytes", loc: "geopoint" },
        },
      );
      const okClass = okRes.status >= 200 && okRes.status < 300 ? "2xx" : String(okRes.status);
      console.log(`POST document.v1.created orders/ord-1 -> ${okClass}`);

      const recs = readRecords(outFile) as Array<Record<string, unknown>>;
      if (recs.length > 0) {
        const r = recs[0];
        console.log(`received: orderId=${r.orderId} total=${r.total} when=${r.when} owner=${r.owner} raw=${r.raw} loc=${r.lat},${r.lng}`);
      } else {
        console.log("received: none");
      }

      const badRes = await runner.post(
        docHeaders("deleted", "orders/ord-1", "evt-demo-2", "2026-12-29T12:01:00.000000Z"),
        { old: { total: 42 } },
      );
      console.log(`POST document.v1.deleted orders/ord-1 -> ${badRes.status}`);

      assert.ok(okRes.status >= 200 && okRes.status < 300, `expected 2xx, got ${okRes.status}: ${okRes.text}`);
      assert.equal(recs.length, 1);
      assert.deepEqual(recs[0], {
        id: "evt-demo-1",
        time: "2026-12-29T12:00:00.123456Z",
        orderId: "ord-1",
        total: 42,
        when: "2026-12-29T12:00:00.123Z",
        owner: "users/ada",
        raw: "hello",
        lat: 52.5,
        lng: 13.4,
      });
      assert.equal(badRes.status, 400);
      assert.equal(readRecords(outFile).length, 1);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("onDocumentCreated delivers params, metadata, and Firebase value types", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "created.jsonl");
    const markerFile = path.join(app.dir, "done.marker");
    const appMod = path.join(app.dir, "index.js");

    const orgId = `org-${randHex()}`;
    const uid = `u_${randHex()}-a.b`;
    const pid = `p-${randHex()}-café`;
    const refTarget = `users/owner-${randHex()}`;
    const refNested = `teams/t-${randHex()}`;
    const evtId1 = `evt-${randHex(6)}`;
    const evtId2 = `evt-${randHex(6)}`;
    const evtId3 = `evt-${randHex(6)}`;
    const binTop = Buffer.from([0x00, 0x01, 0x7f, 0x80, 0xff, ...randomBytes(4)]);
    const binArr = Buffer.from([0xde, 0xad, 0xbe, 0xef]);
    const lat1 = -33.8688;
    const lng1 = 151.2093;
    const lat2 = 48.8566;
    const lng2 = 2.3522;
    const ts1 = "2026-06-15T08:09:10.654321Z";
    const ts2 = "2025-01-02T03:04:05.000123Z";

    writeFileSync(
      appMod,
      `
import { appendFileSync, writeFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";
import { Timestamp, GeoPoint, DocumentReference } from "firebase-admin/firestore";

export const onPost = onDocumentCreated({ document: "orgs/{orgId}/users/{uid}/posts/{pid}" }, async (event) => {
  await new Promise((r) => setTimeout(r, 80));
  const snap = event.data;
  const d = snap.data();
  const rec = {
    id: event.id,
    time: event.time,
    params: event.params,
    exists: snap.exists,
    docId: snap.id,
    refPath: snap.ref.path,
    keys: Object.keys(d).sort(),
  };
  if (Object.keys(d).length > 0) {
    Object.assign(rec, {
      str: d.str,
      intVal: d.intVal,
      negVal: d.negVal,
      floatVal: d.floatVal,
      boolT: d.boolT,
      boolF: d.boolF,
      nilVal: d.nilVal,
      emptyArr: d.emptyArr,
      emptyMap: d.emptyMap,
      tsOk: d.at instanceof Timestamp && d.at.seconds === Math.floor(Date.parse(${JSON.stringify(ts1)}) / 1000) && d.at.nanoseconds === 654321000 && typeof d.at.toDate === "function",
      refOk: d.owner instanceof DocumentReference && d.owner.path === ${JSON.stringify(refTarget)} && typeof d.owner.collection === "function",
      bytesOk: (Buffer.isBuffer(d.raw) || d.raw instanceof Uint8Array) && Buffer.from(d.raw).toString("hex") === ${JSON.stringify(binTop.toString("hex"))},
      geoOk: d.loc instanceof GeoPoint && d.loc.latitude === ${lat1} && d.loc.longitude === ${lng1} && d.loc.isEqual(new GeoPoint(${lat1}, ${lng1})),
      nestedTsOk: d.meta.at instanceof Timestamp && d.meta.at.nanoseconds === 123000,
      nestedRefOk: d.meta.team instanceof DocumentReference && d.meta.team.path === ${JSON.stringify(refNested)},
      arrTsOk: d.items[0] instanceof Timestamp && d.items[0].nanoseconds === 123000,
      arrGeoOk: d.items[1] instanceof GeoPoint && d.items[1].latitude === ${lat2} && d.items[1].longitude === ${lng2},
      arrBytesOk: (Buffer.isBuffer(d.items[2]) || d.items[2] instanceof Uint8Array) && Buffer.from(d.items[2]).toString("hex") === ${JSON.stringify(binArr.toString("hex"))},
      arrRefOk: d.items[3] instanceof DocumentReference && d.items[3].path === ${JSON.stringify(refNested)},
    });
  }
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify(rec) + "\\n");
  writeFileSync(${JSON.stringify(markerFile)}, event.id);
});

export const onSingleton = onDocumentCreated("settings/main", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    singleton: true,
    id: event.id,
    params: event.params,
    docId: event.data.id,
    refPath: event.data.ref.path,
    mode: event.data.data().mode,
  }) + "\\n");
});
`,
    );

    let runner1: RunningRunner | undefined;
    let runner2: RunningRunner | undefined;
    try {
      // Test relative module path from app.dir too.
      runner1 = await startRunner("./index.js", "onPost", { cwd: app.dir });
      const docPath = `orgs/${orgId}/users/${uid}/posts/${pid}`;
      const res1 = await runner1.post(docHeaders("created", docPath, evtId1, ts1), {
        new: {
          str: `hello-${randHex()}`,
          intVal: 0,
          negVal: -99,
          floatVal: 3.14159,
          boolT: true,
          boolF: false,
          nilVal: null,
          emptyArr: [],
          emptyMap: {},
          at: ts1,
          owner: refTarget,
          raw: binTop.toString("base64"),
          loc: { latitude: lat1, longitude: lng1 },
          meta: { at: ts2, team: refNested },
          items: [ts2, { latitude: lat2, longitude: lng2 }, binArr.toString("base64"), refNested],
        },
        types: {
          at: "timestamp",
          owner: "reference",
          raw: "bytes",
          loc: "geopoint",
          "meta.at": "timestamp",
          "meta.team": "reference",
          "items.0": "timestamp",
          "items.1": "geopoint",
          "items.2": "bytes",
          "items.3": "reference",
        },
      });
      assert.ok(res1.status >= 200 && res1.status < 300, `status=${res1.status}: ${res1.text}`);
      // Marker must ALREADY be written before 2xx returned (proves awaited async handler).
      assert.equal(readFileSync(markerFile, "utf8"), evtId1);

      // Empty document create must also succeed.
      const resEmpty = await runner1.post(docHeaders("created", docPath, evtId2, ts2), { new: {} });
      assert.ok(resEmpty.status >= 200 && resEmpty.status < 300, `empty doc status=${resEmpty.status}: ${resEmpty.text}`);

      const recs = readRecords(outFile) as Array<Record<string, unknown>>;
      assert.equal(recs.length, 2);
      const r0 = recs[0];
      assert.equal(r0.id, evtId1);
      assert.equal(r0.time, ts1);
      assert.deepEqual(r0.params, { orgId, uid, pid });
      assert.equal(r0.exists, true);
      assert.equal(r0.docId, pid);
      assert.equal(r0.refPath, docPath);
      assert.equal(r0.intVal, 0);
      assert.equal(r0.negVal, -99);
      assert.equal(r0.floatVal, 3.14159);
      assert.equal(r0.boolT, true);
      assert.equal(r0.boolF, false);
      assert.equal(r0.nilVal, null);
      assert.deepEqual(r0.emptyArr, []);
      assert.deepEqual(r0.emptyMap, {});
      assert.equal(r0.tsOk, true, "top-level Timestamp check failed");
      assert.equal(r0.refOk, true, "top-level DocumentReference check failed");
      assert.equal(r0.bytesOk, true, "top-level Bytes check failed");
      assert.equal(r0.geoOk, true, "top-level GeoPoint check failed");
      assert.equal(r0.nestedTsOk, true, "nested Timestamp check failed");
      assert.equal(r0.nestedRefOk, true, "nested DocumentReference check failed");
      assert.equal(r0.arrTsOk, true, "array Timestamp check failed");
      assert.equal(r0.arrGeoOk, true, "array GeoPoint check failed");
      assert.equal(r0.arrBytesOk, true, "array Bytes check failed");
      assert.equal(r0.arrRefOk, true, "array DocumentReference check failed");

      const r1 = recs[1];
      assert.equal(r1.id, evtId2);
      assert.equal(r1.exists, true);
      assert.deepEqual(r1.keys, []);

      // Fixed path without wildcards ("settings/main").
      runner2 = await startRunner(appMod, "onSingleton");
      const modeVal = `mode-${randHex()}`;
      const resSingle = await runner2.post(docHeaders("created", "settings/main", evtId3, ts2), { new: { mode: modeVal } });
      assert.ok(resSingle.status >= 200 && resSingle.status < 300, `singleton status=${resSingle.status}: ${resSingle.text}`);
      const resWrongSingle = await runner2.post(docHeaders("created", "settings/other", `evt-${randHex()}`, ts2), { new: { mode: "x" } });
      assert.equal(resWrongSingle.status, 400);

      const allRecs = readRecords(outFile) as Array<Record<string, unknown>>;
      assert.equal(allRecs.length, 3);
      assert.deepEqual(allRecs[2], { singleton: true, id: evtId3, params: {}, docId: "main", refPath: "settings/main", mode: modeVal });
    } finally {
      await runner1?.stop();
      await runner2?.stop();
      app.cleanup();
    }
  });

  test("onDocumentUpdated, onDocumentDeleted, and onDocumentWritten", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "docs.jsonl");
    const appMod = path.join(app.dir, "index.js");

    const uid = `u-${randHex()}`;
    const nid = `n-${randHex()}`;
    const docPath = `users/${uid}/notes/${nid}`;
    const oldTitle = `old-${randHex()}`;
    const newTitle = `new-${randHex()}`;
    const refPath = `authors/a-${randHex()}`;
    const ts = "2026-11-10T09:08:07.111222Z";
    const blob = Buffer.from(`bin-${randHex()}`);

    writeFileSync(
      appMod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentUpdated, onDocumentDeleted, onDocumentWritten } from "firebase-functions/v2/firestore";
import { Timestamp, GeoPoint, DocumentReference } from "firebase-admin/firestore";

export const onUpd = onDocumentUpdated("users/{uid}/notes/{nid}", (event) => {
  const before = event.data.before;
  const after = event.data.after;
  const ad = after.data();
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "updated",
    id: event.id,
    time: event.time,
    params: event.params,
    beforeExists: before.exists,
    beforeTitle: before.data()?.title,
    afterExists: after.exists,
    afterTitle: ad?.title,
    typesOk: ad?.at instanceof Timestamp && ad?.at.nanoseconds === 111222000 &&
      ad?.author instanceof DocumentReference && ad?.author.path === ${JSON.stringify(refPath)} &&
      (Buffer.isBuffer(ad?.blob) || ad?.blob instanceof Uint8Array) && Buffer.from(ad?.blob).toString("hex") === ${JSON.stringify(blob.toString("hex"))} &&
      ad?.pos instanceof GeoPoint && ad?.pos.latitude === 12.5 && ad?.pos.longitude === -4.25,
  }) + "\\n");
});

export const onDel = onDocumentDeleted("users/{uid}/notes/{nid}", (event) => {
  const snap = event.data;
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "deleted",
    id: event.id,
    time: event.time,
    params: event.params,
    exists: snap.exists,
    docId: snap.id,
    refPath: snap.ref.path,
    oldTitle: snap.data()?.title,
  }) + "\\n");
});

export const onWrt = onDocumentWritten("users/{uid}/notes/{nid}", (event) => {
  const before = event.data.before;
  const after = event.data.after;
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "written",
    id: event.id,
    params: event.params,
    beforeExists: before.exists,
    beforeData: before.data() ?? null,
    afterExists: after.exists,
    afterTitle: after.data()?.title ?? null,
    afterTsOk: after.exists ? after.data()?.at instanceof Timestamp : null,
  }) + "\\n");
});
`,
    );

    const newPayload = {
      title: newTitle,
      at: ts,
      author: refPath,
      blob: blob.toString("base64"),
      pos: { latitude: 12.5, longitude: -4.25 },
    };
    const types = { at: "timestamp", author: "reference", blob: "bytes", pos: "geopoint" };

    let rUpd: RunningRunner | undefined;
    let rDel: RunningRunner | undefined;
    let rWrt: RunningRunner | undefined;
    try {
      // 1. onDocumentUpdated
      rUpd = await startRunner(appMod, "onUpd");
      const idUpd = `evt-u-${randHex()}`;
      const resU = await rUpd.post(docHeaders("updated", docPath, idUpd, ts), { old: { title: oldTitle }, new: newPayload, types });
      assert.ok(resU.status >= 200 && resU.status < 300, `onUpd status=${resU.status}: ${resU.text}`);
      // Wrong kinds refused with 400.
      assert.equal((await rUpd.post(docHeaders("created", docPath, `e-${randHex()}`, ts), { new: newPayload, types })).status, 400);
      assert.equal((await rUpd.post(docHeaders("deleted", docPath, `e-${randHex()}`, ts), { old: { title: oldTitle } })).status, 400);
      await rUpd.stop();

      // 2. onDocumentDeleted
      rDel = await startRunner(appMod, "onDel");
      const idDel = `evt-d-${randHex()}`;
      const resD = await rDel.post(docHeaders("deleted", docPath, idDel, ts), { old: { title: oldTitle } });
      assert.ok(resD.status >= 200 && resD.status < 300, `onDel status=${resD.status}: ${resD.text}`);
      assert.equal((await rDel.post(docHeaders("created", docPath, `e-${randHex()}`, ts), { new: { title: newTitle } })).status, 400);
      assert.equal((await rDel.post(docHeaders("updated", docPath, `e-${randHex()}`, ts), { old: { title: oldTitle }, new: { title: newTitle } })).status, 400);
      await rDel.stop();

      // 3. onDocumentWritten accepts created, updated, and deleted; rejects schedule and wrong path.
      rWrt = await startRunner(appMod, "onWrt");
      const idWC = `evt-wc-${randHex()}`;
      const idWU = `evt-wu-${randHex()}`;
      const idWD = `evt-wd-${randHex()}`;
      assert.ok((await rWrt.post(docHeaders("created", docPath, idWC, ts), { new: newPayload, types })).status < 300);
      assert.ok((await rWrt.post(docHeaders("updated", docPath, idWU, ts), { old: { title: oldTitle }, new: newPayload, types })).status < 300);
      assert.ok((await rWrt.post(docHeaders("deleted", docPath, idWD, ts), { old: { title: oldTitle } })).status < 300);
      assert.equal(
        (
          await rWrt.post(
            {
              "ce-specversion": "1.0",
              "ce-id": `s-${randHex()}`,
              "ce-type": "dev.flyerbase.schedule.v1.fired",
              "ce-source": "//flyerbase/schedules",
              "ce-subject": "schedules/nightly",
              "ce-time": ts,
            },
            { schedule: "nightly" },
          )
        ).status,
        400,
      );
      assert.equal((await rWrt.post(docHeaders("created", `other/${uid}/notes/${nid}`, `e-${randHex()}`, ts), { new: { title: "x" } })).status, 400);

      const recs = readRecords(outFile) as Array<Record<string, unknown>>;
      assert.equal(recs.length, 5);
      assert.deepEqual(recs[0], {
        kind: "updated",
        id: idUpd,
        time: ts,
        params: { uid, nid },
        beforeExists: true,
        beforeTitle: oldTitle,
        afterExists: true,
        afterTitle: newTitle,
        typesOk: true,
      });
      assert.deepEqual(recs[1], {
        kind: "deleted",
        id: idDel,
        time: ts,
        params: { uid, nid },
        exists: true,
        docId: nid,
        refPath: docPath,
        oldTitle,
      });
      assert.deepEqual(recs[2], {
        kind: "written",
        id: idWC,
        params: { uid, nid },
        beforeExists: false,
        beforeData: null,
        afterExists: true,
        afterTitle: newTitle,
        afterTsOk: true,
      });
      assert.deepEqual(recs[3], {
        kind: "written",
        id: idWU,
        params: { uid, nid },
        beforeExists: true,
        beforeData: { title: oldTitle },
        afterExists: true,
        afterTitle: newTitle,
        afterTsOk: true,
      });
      assert.deepEqual(recs[4], {
        kind: "written",
        id: idWD,
        params: { uid, nid },
        beforeExists: true,
        beforeData: { title: oldTitle },
        afterExists: false,
        afterTitle: null,
        afterTsOk: null,
      });
    } finally {
      await rUpd?.stop();
      await rDel?.stop();
      await rWrt?.stop();
      app.cleanup();
    }
  });

  test("onSchedule runs when a schedule fires", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "sched.jsonl");
    const markerFile = path.join(app.dir, "sched.marker");
    const appMod = path.join(app.dir, "index.js");
    const schedName = `digest-${randHex()}`;
    const errSentinel = `sched-boom-${randHex(6)}`;
    const fireTime1 = "2026-12-29T02:00:00.000Z";
    const fireTime2 = "2026-12-29T02:05:00.000Z";

    writeFileSync(
      appMod,
      `
import { appendFileSync, writeFileSync } from "node:fs";
import { onSchedule } from "firebase-functions/v2/scheduler";

let count = 0;
export const nightly = onSchedule({ schedule: "0 2 * * *", timeZone: "UTC" }, async (event) => {
  await new Promise((r) => setTimeout(r, 60));
  count++;
  if (count === 2) {
    throw new Error(${JSON.stringify(errSentinel)});
  }
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ count, jobName: event.jobName ?? "", scheduleTime: event.scheduleTime ?? "" }) + "\\n");
  writeFileSync(${JSON.stringify(markerFile)}, String(count));
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(appMod, "nightly");
      const fireHeaders = (id: string, time: string) => ({
        "ce-specversion": "1.0",
        "ce-id": id,
        "ce-type": "dev.flyerbase.schedule.v1.fired",
        "ce-source": "//flyerbase/schedules",
        "ce-subject": `schedules/${schedName}`,
        "ce-time": time,
      });

      // 1. Valid schedule firing -> 2xx after async completion.
      const res1 = await runner.post(fireHeaders(`schedule-${schedName}-1`, fireTime1), { schedule: schedName, cron: "0 2 * * *", every: "", timeZone: "UTC" });
      assert.ok(res1.status >= 200 && res1.status < 300, `schedule status=${res1.status}: ${res1.text}`);
      assert.equal(readFileSync(markerFile, "utf8"), "1");

      // 2. Wrong event kind (document event) -> 400 and handler NOT called.
      const resBad = await runner.post(docHeaders("created", "items/x", `e-${randHex()}`, fireTime1), { new: { a: 1 } });
      assert.equal(resBad.status, 400);
      assert.ok(resBad.text.trim().length > 0, "400 should explain why");

      // 3. Handler rejects -> 500 and error appears in logs.
      const resFail = await runner.post(fireHeaders(`schedule-${schedName}-2`, fireTime2), { schedule: schedName, cron: "0 2 * * *", every: "", timeZone: "UTC" });
      assert.equal(resFail.status, 500);
      await new Promise((r) => setTimeout(r, 50));
      assert.ok(runner.logs().includes(errSentinel), `expected error ${errSentinel} in logs:\n${runner.logs()}`);

      // 4. Subsequent firing still succeeds (server stays up).
      const res3 = await runner.post(fireHeaders(`schedule-${schedName}-3`, fireTime2), { schedule: schedName, cron: "0 2 * * *", every: "", timeZone: "UTC" });
      assert.ok(res3.status >= 200 && res3.status < 300, `third firing status=${res3.status}: ${res3.text}`);

      const recs = readRecords(outFile) as Array<{ count: number; jobName: string; scheduleTime: string }>;
      assert.equal(recs.length, 2);
      assert.equal(recs[0].scheduleTime, fireTime1);
      assert.equal(recs[1].scheduleTime, fireTime2);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("errors return 500 with log and bad events return 400 without calling handler", async () => {
    const app = makeAppDir();
    const callsFile = path.join(app.dir, "calls.jsonl");
    const appMod = path.join(app.dir, "index.js");
    const syncErr = `sync-err-${randHex(6)}`;
    const asyncErr = `async-err-${randHex(6)}`;
    const ts = "2026-12-29T12:00:00.000Z";

    writeFileSync(
      appMod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";

export const handleItem = onDocumentCreated("items/{id}", (event) => {
  const mode = event.data.data()?.mode;
  appendFileSync(${JSON.stringify(callsFile)}, JSON.stringify({ id: event.id, mode }) + "\\n");
  if (mode === "sync-throw") {
    throw new Error(${JSON.stringify(syncErr)});
  }
  if (mode === "async-reject") {
    return Promise.reject(new Error(${JSON.stringify(asyncErr)}));
  }
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(appMod, "handleItem");

      // Bad events must all get 400 with a reason and NEVER invoke the handler.
      const badRequests: Array<{ name: string; headers: Record<string, string>; body: unknown }> = [
        { name: "wrong_doc_event_updated", headers: docHeaders("updated", "items/1", `e-${randHex()}`, ts), body: { old: {}, new: {} } },
        { name: "wrong_doc_event_deleted", headers: docHeaders("deleted", "items/1", `e-${randHex()}`, ts), body: { old: {} } },
        {
          name: "wrong_event_object",
          headers: {
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.object.v1.finalized",
            "ce-source": "//flyerbase/storage",
            "ce-subject": "objects/a.txt",
            "ce-time": ts,
          },
          body: { bucket: "b", name: "a.txt" },
        },
        { name: "wrong_collection", headers: docHeaders("created", "other/1", `e-${randHex()}`, ts), body: { new: {} } },
        { name: "path_too_deep", headers: docHeaders("created", "items/1/sub/2", `e-${randHex()}`, ts), body: { new: {} } },
        { name: "path_too_short", headers: docHeaders("created", "items", `e-${randHex()}`, ts), body: { new: {} } },
        {
          name: "missing_documents_prefix",
          headers: { ...docHeaders("created", "items/1", `e-${randHex()}`, ts), "ce-subject": "items/1" },
          body: { new: {} },
        },
        {
          name: "missing_ce_type",
          headers: { "ce-id": `e-${randHex()}`, "ce-subject": "documents/items/1", "ce-time": ts },
          body: { new: {} },
        },
        {
          name: "missing_ce_subject",
          headers: { "ce-id": `e-${randHex()}`, "ce-type": "dev.flyerbase.document.v1.created", "ce-time": ts },
          body: { new: {} },
        },
        { name: "malformed_json", headers: docHeaders("created", "items/1", `e-${randHex()}`, ts), body: "{not-json" },
      ];

      for (const b of badRequests) {
        const res = await runner.post(b.headers, b.body);
        assert.equal(res.status, 400, `${b.name}: got ${res.status} (${res.text}), want 400`);
        assert.ok(res.text.trim().length > 0, `${b.name}: expected 400 body explaining why`);
      }
      assert.equal(readRecords(callsFile).length, 0, "handler was called for a 400 bad event");

      // Sync throw -> 500 + error logged.
      const resSync = await runner.post(docHeaders("created", "items/s1", `e-${randHex()}`, ts), { new: { mode: "sync-throw" } });
      assert.equal(resSync.status, 500);

      // Async reject -> 500 + error logged.
      const resAsync = await runner.post(docHeaders("created", "items/a1", `e-${randHex()}`, ts), { new: { mode: "async-reject" } });
      assert.equal(resAsync.status, 500);

      await new Promise((r) => setTimeout(r, 50));
      const logs = runner.logs();
      assert.ok(logs.includes(syncErr), `sync error ${syncErr} missing from logs:\n${logs}`);
      assert.ok(logs.includes(asyncErr), `async error ${asyncErr} missing from logs:\n${logs}`);

      // Server remains healthy after 500s.
      const resOK = await runner.post(docHeaders("created", "items/ok1", `e-${randHex()}`, ts), { new: { mode: "ok" } });
      assert.ok(resOK.status >= 200 && resOK.status < 300, `post-error valid event status=${resOK.status}`);
      assert.equal(readRecords(callsFile).length, 3);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("startup errors stop with clear message and app keeps its own firebase-functions", async () => {
    const app = makeAppDir({ ownFirebaseFunctionsVersion: "6.9.0-app-own" });
    const cjsApp = makeAppDir({ cjs: true });
    const outFile = path.join(app.dir, "own.jsonl");
    const cjsOutFile = path.join(cjsApp.dir, "cjs.jsonl");

    const badMod = path.join(app.dir, "bad.js");
    const throwMod = path.join(app.dir, "throws.js");
    const ownMod = path.join(app.dir, "own.js");
    const cjsMod = path.join(cjsApp.dir, "index.cjs");
    const missingName = `noSuchExport_${randHex()}`;
    const missingFile = path.join(app.dir, `missing-${randHex()}.js`);
    const importBoom = `import-boom-${randHex()}`;

    writeFileSync(
      badMod,
      `
import { onRequest } from "firebase-functions/v2/https";
import { onObjectFinalized } from "firebase-functions/v2/storage";

export const httpFn = onRequest((_req, res) => res.send("hi"));
export const storageFn = onObjectFinalized(() => {});
export function plainFn() {}
`,
    );
    writeFileSync(throwMod, `throw new Error(${JSON.stringify(importBoom)});\n`);

    writeFileSync(
      ownMod,
      `
import { appendFileSync, existsSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import { onDocumentCreated } from "firebase-functions/v2/firestore";
import { Timestamp } from "firebase-admin/firestore";

const req = createRequire(import.meta.url);
let dir = path.dirname(req.resolve("firebase-functions/v2/firestore"));
while (!existsSync(path.join(dir, "package.json"))) {
  const parent = path.dirname(dir);
  if (parent === dir) break;
  dir = parent;
}
const pkg = JSON.parse(readFileSync(path.join(dir, "package.json"), "utf8"));

export const ownFn = onDocumentCreated("docs/{id}", (event) => {
  const d = event.data.data();
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    resolvedDir: dir,
    version: pkg.version,
    id: event.params.id,
    tsOk: d.when instanceof Timestamp,
  }) + "\\n");
});
`,
    );

    writeFileSync(
      cjsMod,
      `
const { appendFileSync } = require("node:fs");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");

exports.cjsFn = onDocumentCreated("docs/{id}", (event) => {
  appendFileSync(${JSON.stringify(cjsOutFile)}, JSON.stringify({
    id: event.params.id,
    val: event.data.data().val,
  }) + "\\n");
});
`,
    );

    let rOwn: RunningRunner | undefined;
    let rCjs: RunningRunner | undefined;
    try {
      // 1. Missing CLI args.
      const noArgs = await runUntilExit([]);
      assert.notEqual(noArgs.code, 0, "expected non-zero exit with no args");
      assert.ok(noArgs.output.trim().length > 0);

      // 2. Missing module file.
      const missModRes = await runUntilExit([missingFile, "fn"]);
      assert.notEqual(missModRes.code, 0);
      assert.ok(missModRes.output.includes(path.basename(missingFile)), `expected missing module name in output:\n${missModRes.output}`);

      // 3. Module throws on load.
      const throwModRes = await runUntilExit([throwMod, "fn"]);
      assert.notEqual(throwModRes.code, 0);
      assert.ok(throwModRes.output.includes(importBoom) || throwModRes.output.includes("throws.js"), `expected import error in output:\n${throwModRes.output}`);

      // 4. Missing export name.
      const missExpRes = await runUntilExit([badMod, missingName]);
      assert.notEqual(missExpRes.code, 0);
      assert.ok(missExpRes.output.includes(missingName), `expected missing export name ${missingName} in output:\n${missExpRes.output}`);

      // 5. Unsupported kinds: onRequest, onObjectFinalized, plain function.
      for (const exp of ["httpFn", "storageFn", "plainFn"]) {
        const res = await runUntilExit([badMod, exp]);
        assert.notEqual(res.code, 0, `expected non-zero exit for unsupported export ${exp}`);
        assert.ok(
          res.output.includes(exp) || /unsupported|not supported|https|storage/i.test(res.output),
          `expected ${exp} or unsupported kind in output:\n${res.output}`,
        );
      }

      // 6. App keeps its own firebase-functions version and runs unmodified.
      rOwn = await startRunner(ownMod, "ownFn");
      const docId = `own-${randHex()}`;
      const resOwn = await rOwn.post(docHeaders("created", `docs/${docId}`, `e-${randHex()}`, "2026-12-29T12:00:00Z"), {
        new: { when: "2026-12-29T12:00:00.000000Z" },
        types: { when: "timestamp" },
      });
      assert.ok(resOwn.status >= 200 && resOwn.status < 300, `ownFn status=${resOwn.status}: ${resOwn.text}`);
      const ownRecs = readRecords(outFile) as Array<{ resolvedDir: string; version: string; id: string; tsOk: boolean }>;
      assert.equal(ownRecs.length, 1);
      assert.equal(ownRecs[0].version, "6.9.0-app-own");
      assert.ok(ownRecs[0].resolvedDir.startsWith(app.dir), `expected app's own firebase-functions under ${app.dir}, got ${ownRecs[0].resolvedDir}`);
      assert.equal(ownRecs[0].id, docId);
      assert.equal(ownRecs[0].tsOk, true);

      // 7. CommonJS (.cjs) app module also works.
      rCjs = await startRunner(cjsMod, "cjsFn");
      const cjsId = `cjs-${randHex()}`;
      const cjsVal = `val-${randHex()}`;
      const resCjs = await rCjs.post(docHeaders("created", `docs/${cjsId}`, `e-${randHex()}`, "2026-12-29T12:00:00Z"), {
        new: { val: cjsVal },
      });
      assert.ok(resCjs.status >= 200 && resCjs.status < 300, `cjsFn status=${resCjs.status}: ${resCjs.text}`);
      assert.deepEqual(readRecords(cjsOutFile), [{ id: cjsId, val: cjsVal }]);
    } finally {
      await rOwn?.stop();
      await rCjs?.stop();
      app.cleanup();
      cjsApp.cleanup();
    }
  });

  test("typed old docs, maps in arrays, and quoted field names", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "typed.jsonl");
    const mod = path.join(app.dir, "typed.js");
    writeFileSync(
      mod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated, onDocumentUpdated, onDocumentDeleted } from "firebase-functions/v2/firestore";

function inspectTypes(obj) {
  const isTs = (v) => v != null && typeof v.toDate === "function" && typeof v.seconds === "number";
  const isRef = (v) => v != null && typeof v.path === "string" && typeof v.id === "string";
  const isBytes = (v) => v instanceof Uint8Array || Buffer.isBuffer(v) || (v != null && typeof v.toBase64 === "function");
  const isGeo = (v) => v != null && typeof v.latitude === "number" && typeof v.longitude === "number";
  return {
    atOk: isTs(obj?.at),
    atIso: isTs(obj?.at) ? obj.at.toDate().toISOString() : null,
    refPath: isRef(obj?.ref) ? obj.ref.path : null,
    rawOk: isBytes(obj?.raw),
    lat: isGeo(obj?.loc) ? obj.loc.latitude : null,
    lng: isGeo(obj?.loc) ? obj.loc.longitude : null,
  };
}

export const onCreateComplex = onDocumentCreated("records/{id}", (event) => {
  const d = event.data?.data() ?? {};
  const entry = Array.isArray(d.entries) ? d.entries[0] : null;
  const dotted = d["meta.created"];
  const dottedOk = dotted != null && typeof dotted.toDate === "function" && typeof dotted.seconds === "number";
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "create",
    id: event.params.id,
    entry: inspectTypes(entry),
    dottedOk,
    dottedIso: dottedOk ? dotted.toDate().toISOString() : null,
  }) + "\\n");
});

export const onUpdateTyped = onDocumentUpdated("records/{id}", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "update",
    before: inspectTypes(event.data?.before?.data()),
    after: inspectTypes(event.data?.after?.data()),
  }) + "\\n");
});

export const onDeleteTyped = onDocumentDeleted("records/{id}", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "delete",
    old: inspectTypes(event.data?.data()),
  }) + "\\n");
});
`,
    );

    let rCreate: Awaited<ReturnType<typeof startRunner>> | undefined;
    let rUpdate: Awaited<ReturnType<typeof startRunner>> | undefined;
    let rDelete: Awaited<ReturnType<typeof startRunner>> | undefined;
    try {
      const id = `rec-${randHex()}`;
      const ts1 = "2026-04-05T06:07:08.123000Z";
      const ts2 = "2026-04-05T07:08:09.456000Z";
      const rawB64 = Buffer.from(`bytes-${randHex()}`).toString("base64");

      // 1. Maps inside arrays + backtick-quoted dotted field name.
      rCreate = await startRunner(mod, "onCreateComplex");
      const cRes = await rCreate.post(docHeaders("created", `records/${id}`, `e-${randHex()}`, "2026-04-05T06:07:08.123456Z"), {
        new: {
          entries: [{ at: ts1, ref: "users/u-arr", raw: rawB64, loc: { latitude: 48.8566, longitude: 2.3522 } }],
          "meta.created": ts2,
        },
        types: {
          "entries.0.at": "timestamp",
          "entries.0.ref": "reference",
          "entries.0.raw": "bytes",
          "entries.0.loc": "geopoint",
          "`meta.created`": "timestamp",
        },
      });
      assert.ok(cRes.status >= 200 && cRes.status < 300, `onCreateComplex status=${cRes.status}: ${cRes.text}`);

      // 2. onDocumentUpdated with typed values on BOTH old and new.
      rUpdate = await startRunner(mod, "onUpdateTyped");
      const uRes = await rUpdate.post(docHeaders("updated", `records/${id}`, `e-${randHex()}`, "2026-04-05T07:08:09.123456Z"), {
        old: { at: ts1, ref: "users/u-old", raw: rawB64, loc: { latitude: 37.7749, longitude: -122.4194 } },
        new: { at: ts2, ref: "users/u-new", raw: rawB64, loc: { latitude: 51.5074, longitude: -0.1278 } },
        types: { at: "timestamp", ref: "reference", raw: "bytes", loc: "geopoint" },
      });
      assert.ok(uRes.status >= 200 && uRes.status < 300, `onUpdateTyped status=${uRes.status}: ${uRes.text}`);

      // 3. onDocumentDeleted with typed values on old.
      rDelete = await startRunner(mod, "onDeleteTyped");
      const dRes = await rDelete.post(docHeaders("deleted", `records/${id}`, `e-${randHex()}`, "2026-04-05T08:09:10.123456Z"), {
        old: { at: ts1, ref: "users/u-del", raw: rawB64, loc: { latitude: 35.6762, longitude: 139.6503 } },
        types: { at: "timestamp", ref: "reference", raw: "bytes", loc: "geopoint" },
      });
      assert.ok(dRes.status >= 200 && dRes.status < 300, `onDeleteTyped status=${dRes.status}: ${dRes.text}`);

      const recs = readRecords(outFile) as Array<Record<string, unknown>>;
      assert.equal(recs.length, 3);

      const cRec = recs[0] as { entry: { atOk: boolean; refPath: string; rawOk: boolean; lat: number }; dottedOk: boolean };
      assert.equal(cRec.entry.atOk, true, "map-in-array timestamp must be Firebase Timestamp");
      assert.equal(cRec.entry.refPath, "users/u-arr", "map-in-array reference must be DocumentReference");
      assert.equal(cRec.entry.rawOk, true, "map-in-array bytes must be Firebase bytes");
      assert.equal(cRec.entry.lat, 48.8566, "map-in-array geopoint must be GeoPoint");
      assert.equal(cRec.dottedOk, true, "quoted dotted field name must be Firebase Timestamp");

      const uRec = recs[1] as { before: { atOk: boolean; refPath: string; rawOk: boolean; lat: number }; after: { atOk: boolean; refPath: string; rawOk: boolean; lat: number } };
      assert.equal(uRec.before.atOk, true, "update old timestamp must be Firebase Timestamp");
      assert.equal(uRec.before.refPath, "users/u-old", "update old reference must be DocumentReference");
      assert.equal(uRec.before.rawOk, true, "update old bytes must be Firebase bytes");
      assert.equal(uRec.before.lat, 37.7749, "update old geopoint must be GeoPoint");
      assert.equal(uRec.after.atOk, true, "update new timestamp must be Firebase Timestamp");
      assert.equal(uRec.after.refPath, "users/u-new", "update new reference must be DocumentReference");

      const dRec = recs[2] as { old: { atOk: boolean; refPath: string; rawOk: boolean; lat: number } };
      assert.equal(dRec.old.atOk, true, "delete old timestamp must be Firebase Timestamp");
      assert.equal(dRec.old.refPath, "users/u-del", "delete old reference must be DocumentReference");
      assert.equal(dRec.old.rawOk, true, "delete old bytes must be Firebase bytes");
      assert.equal(dRec.old.lat, 35.6762, "delete old geopoint must be GeoPoint");
    } finally {
      await rCreate?.stop();
      await rUpdate?.stop();
      await rDelete?.stop();
      app.cleanup();
    }
  });

  test("schedule microsecond time, required headers, and missing export arg", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "sched_hdr.jsonl");
    const mod = path.join(app.dir, "sched_hdr.js");
    writeFileSync(
      mod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";
import { onSchedule } from "firebase-functions/v2/scheduler";

export const tick = onSchedule("every 5 minutes", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "sched",
    jobName: event.jobName ?? null,
    scheduleTime: event.scheduleTime,
  }) + "\\n");
});

export const onDoc = onDocumentCreated("items/{id}", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    kind: "doc",
    id: event.id,
    time: event.time,
  }) + "\\n");
});
`,
    );

    let rSched: Awaited<ReturnType<typeof startRunner>> | undefined;
    let rDoc: Awaited<ReturnType<typeof startRunner>> | undefined;
    try {
      // 1. Schedule event with microseconds in ce-time must preserve exact scheduleTime string.
      rSched = await startRunner(mod, "tick");
      const microTime = `2026-04-05T06:07:08.123456Z`;
      const sRes = await rSched.post(
        {
          "ce-specversion": "1.0",
          "ce-id": `sched-${randHex()}`,
          "ce-type": "dev.flyerbase.schedule.v1.fired",
          "ce-source": "//flyerbase/projects/demo-project/envs/prod/schedules",
          "ce-subject": "schedules/nightly",
          "ce-time": microTime,
        },
        { schedule: "nightly", every: "5m" },
      );
      assert.ok(sRes.status >= 200 && sRes.status < 300, `schedule microsecond status=${sRes.status}: ${sRes.text}`);

      // 2. Missing ce-id or ce-time must return 400 without calling the handler.
      rDoc = await startRunner(mod, "onDoc");
      const baseHdrs = docHeaders("created", `items/i-${randHex()}`, `e-${randHex()}`, microTime);
      const noId = { ...baseHdrs };
      delete noId["ce-id"];
      const resNoId = await rDoc.post(noId, { new: { a: 1 } });
      assert.equal(resNoId.status, 400, `missing ce-id: status=${resNoId.status} body=${resNoId.text}`);

      const noTime = { ...baseHdrs };
      delete noTime["ce-time"];
      const resNoTime = await rDoc.post(noTime, { new: { a: 1 } });
      assert.equal(resNoTime.status, 400, `missing ce-time: status=${resNoTime.status} body=${resNoTime.text}`);

      // 3. Running with only module path (missing export name) must exit non-zero naming the problem.
      const missExp = await runUntilExit([mod]);
      assert.notEqual(missExp.code, 0, "expected non-zero exit when export name argument is missing");
      assert.ok(missExp.output.trim().length > 0, "expected clear error message when export name argument is missing");

      const recs = readRecords(outFile) as Array<{ kind: string; scheduleTime?: string }>;
      assert.equal(recs.length, 1, `expected only schedule handler to run, got ${JSON.stringify(recs)}`);
      assert.equal(recs[0].kind, "sched");
      assert.equal(recs[0].scheduleTime, microTime, `scheduleTime must preserve microseconds verbatim, got ${recs[0].scheduleTime}`);
    } finally {
      await rSched?.stop();
      await rDoc?.stop();
      app.cleanup();
    }
  });

  test("default port 8080 and non-loopback bind", async () => {
    const app = makeAppDir();
    const outFile = path.join(app.dir, "net.jsonl");
    const mod = path.join(app.dir, "net.js");
    writeFileSync(
      mod,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";

export const onPing = onDocumentCreated("pings/{id}", (event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ id: event.params.id }) + "\\n");
});
`,
    );

    const isLoopbackOnlyInProcNet = (port: number): boolean => {
      const hexPort = port.toString(16).toUpperCase().padStart(4, "0");
      let foundWildcard = false;
      let foundLoopback = false;
      for (const file of ["/proc/net/tcp", "/proc/net/tcp6"]) {
        if (!existsSync(file)) continue;
        for (const line of readFileSync(file, "utf8").split("\n").slice(1)) {
          const cols = line.trim().split(/\s+/);
          if (cols.length < 4 || cols[3] !== "0A") continue; // 0A = TCP_LISTEN
          const [addr, p] = cols[1].split(":");
          if (p !== hexPort) continue;
          if (/^0+$/.test(addr)) {
            foundWildcard = true;
          } else {
            foundLoopback = true;
          }
        }
      }
      return !foundWildcard && foundLoopback;
    };

    let rBind: Awaited<ReturnType<typeof startRunner>> | undefined;
    let defaultChild: ChildProcess | undefined;
    try {
      // 1. Server must accept non-loopback connections (not bind exclusively to 127.0.0.1).
      rBind = await startRunner(mod, "onPing");
      let nonLoopbackIP: string | undefined;
      for (const addrs of Object.values(networkInterfaces())) {
        for (const a of addrs ?? []) {
          if (a.family === "IPv4" && !a.internal) {
            nonLoopbackIP = a.address;
            break;
          }
        }
        if (nonLoopbackIP) break;
      }
      if (nonLoopbackIP) {
        const extId = `ext-${randHex()}`;
        const extRes = await fetch(`http://${nonLoopbackIP}:${rBind.port}/`, {
          method: "POST",
          headers: { "content-type": "application/json", ...docHeaders("created", `pings/${extId}`, `e-${randHex()}`, "2026-04-05T06:07:08.123456Z") },
          body: JSON.stringify({ new: { ok: true } }),
          signal: AbortSignal.timeout(5_000),
        });
        assert.ok(extRes.status >= 200 && extRes.status < 300, `non-loopback ${nonLoopbackIP}:${rBind.port} status=${extRes.status}`);
      }
      assert.equal(
        isLoopbackOnlyInProcNet(rBind.port),
        false,
        `server on port ${rBind.port} appears bound only to loopback instead of all interfaces`,
      );
      await rBind.stop();
      rBind = undefined;

      // 2. When PORT is unset, server must default to port 8080.
      const envNoPort: NodeJS.ProcessEnv = { ...process.env, GCLOUD_PROJECT: "demo-project" };
      delete envNoPort.PORT;
      let defOut = "";
      let defExited = false;
      defaultChild = spawn(process.execPath, [mainScript, mod, "onPing"], {
        cwd: bridgeRoot,
        env: envNoPort,
        stdio: ["ignore", "pipe", "pipe"],
      });
      defaultChild.stdout?.on("data", (c: Buffer) => { defOut += c.toString("utf8"); });
      defaultChild.stderr?.on("data", (c: Buffer) => { defOut += c.toString("utf8"); });
      defaultChild.on("exit", () => { defExited = true; });

      const defUrl = "http://127.0.0.1:8080/";
      const deadline = Date.now() + 10_000;
      let ready = false;
      while (Date.now() < deadline && !defExited) {
        ready = await fetch(defUrl, { method: "HEAD", signal: AbortSignal.timeout(500) }).then(() => true, () => false);
        if (ready) break;
        await new Promise((r) => setTimeout(r, 50));
      }
      assert.ok(ready, `server with PORT unset did not listen on default port 8080 (exited=${defExited}, output=${defOut})`);

      const defId = `def-${randHex()}`;
      const defRes = await fetch(defUrl, {
        method: "POST",
        headers: { "content-type": "application/json", ...docHeaders("created", `pings/${defId}`, `e-${randHex()}`, "2026-04-05T06:07:08.123456Z") },
        body: JSON.stringify({ new: { ok: true } }),
        signal: AbortSignal.timeout(5_000),
      });
      assert.ok(defRes.status >= 200 && defRes.status < 300, `default port 8080 status=${defRes.status}`);

      const recs = readRecords(outFile) as Array<{ id: string }>;
      assert.ok(recs.some((r) => r.id === defId), `default port 8080 handler did not record ${defId}`);
    } finally {
      await rBind?.stop();
      if (defaultChild && defaultChild.exitCode === null) {
        defaultChild.kill("SIGTERM");
        await new Promise<void>((resolve) => {
          const t = setTimeout(() => { defaultChild?.kill("SIGKILL"); resolve(); }, 3000);
          defaultChild?.once("exit", () => { clearTimeout(t); resolve(); });
        });
      }
      app.cleanup();
    }
  });
});
