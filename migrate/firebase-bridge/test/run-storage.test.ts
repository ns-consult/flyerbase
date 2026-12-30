import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, test } from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
// Compiled, this file lives in dist/test/; source lives in test/.
const bridgeDir = path.basename(path.dirname(here)) === "dist" ? path.resolve(here, "../..") : path.resolve(here, "..");
const runnerMain = path.join(bridgeDir, "dist/src/run-function-main.js");

function randHex(n = 4): string {
  return randomBytes(n).toString("hex");
}

function makeAppDir(prefix: string): { dir: string; cleanup: () => void } {
  const dir = mkdtempSync(path.join(tmpdir(), `fb-storage-${prefix}-`));
  symlinkSync(path.join(bridgeDir, "node_modules"), path.join(dir, "node_modules"), "dir");
  return { dir, cleanup: () => rmSync(dir, { recursive: true, force: true }) };
}

function cleanEnv(extra: Record<string, string | undefined> = {}): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...process.env };
  delete env.FIREBASE_CONFIG;
  delete env.GCLOUD_PROJECT;
  delete env.GOOGLE_CLOUD_PROJECT;
  delete env.FLYERBASE_PROJECT;
  delete env.FLYERBASE_ISSUER;
  delete env.FLYERBASE_AUDIENCE;
  delete env.FLYERBASE_JWKS_URL;
  delete env.PORT;
  for (const [k, v] of Object.entries(extra)) {
    if (v === undefined) delete env[k];
    else env[k] = v;
  }
  return env;
}

interface RunningRunner {
  url: string;
  post: (headers: Record<string, string>, body: unknown) => Promise<{ status: number; text: string }>;
  stop: () => Promise<void>;
  output: () => string;
}

async function startRunner(modulePath: string, exportName: string, extraEnv: Record<string, string | undefined> = {}): Promise<RunningRunner> {
  const env = cleanEnv({ PORT: "0", ...extraEnv });
  const child: ChildProcess = spawn(process.execPath, [runnerMain, modulePath, exportName], {
    cwd: bridgeDir,
    env,
    stdio: ["ignore", "pipe", "pipe"],
  });
  let out = "";
  const portPromise = new Promise<number>((resolve, reject) => {
    const timer = setTimeout(() => {
      child.kill("SIGKILL");
      reject(new Error(`runner did not start within 10s:\n${out}`));
    }, 10_000);
    const onData = (chunk: Buffer) => {
      out += chunk.toString("utf8");
      const m = /listens on port (\d+)/.exec(out);
      if (m) {
        clearTimeout(timer);
        resolve(Number(m[1]));
      }
    };
    child.stdout?.on("data", onData);
    child.stderr?.on("data", onData);
    child.once("exit", (code, sig) => {
      clearTimeout(timer);
      reject(new Error(`runner exited before listening (code=${code}, sig=${sig}):\n${out}`));
    });
  });

  const port = await portPromise;
  const url = `http://127.0.0.1:${port}/`;

  return {
    url,
    output: () => out,
    async post(headers: Record<string, string>, body: unknown): Promise<{ status: number; text: string }> {
      const payload = typeof body === "string" ? body : JSON.stringify(body);
      const res: Response = await fetch(url, {
        method: "POST",
        headers: { "content-type": "application/json", ...headers },
        body: payload,
        signal: AbortSignal.timeout(10_000),
      });
      return { status: res.status, text: await res.text() };
    },
    async stop(): Promise<void> {
      if (child.exitCode !== null || child.signalCode !== null) return;
      const done = new Promise<void>((resolve) => {
        const timer = setTimeout(() => {
          child.kill("SIGKILL");
          resolve();
        }, 5_000);
        child.once("exit", () => {
          clearTimeout(timer);
          resolve();
        });
      });
      child.kill("SIGTERM");
      await done;
    },
  };
}

async function runUntilExit(args: string[], extraEnv: Record<string, string | undefined> = {}): Promise<{ code: number | null; output: string }> {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [runnerMain, ...args], {
      cwd: bridgeDir,
      env: cleanEnv({ PORT: "0", ...extraEnv }),
      stdio: ["ignore", "pipe", "pipe"],
    });
    let output = "";
    const timer = setTimeout(() => {
      child.kill("SIGKILL");
      reject(new Error(`process did not exit within 10s:\n${output}`));
    }, 10_000);
    child.stdout?.on("data", (c: Buffer) => (output += c.toString("utf8")));
    child.stderr?.on("data", (c: Buffer) => (output += c.toString("utf8")));
    child.once("exit", (code) => {
      clearTimeout(timer);
      resolve({ code, output });
    });
  });
}

function encodeHeaderUTF8(value: string): string {
  // Node fetch validates header values as ByteString (0x00-0xFF), matching how
  // Go's net/http writes raw UTF-8 bytes into CloudEvents headers.
  return Buffer.from(value, "utf8").toString("latin1");
}

function storageHeaders(kind: "finalized" | "deleted", bucket: string, name: string, id: string, time: string): Record<string, string> {
  return {
    "ce-specversion": "1.0",
    "ce-id": id,
    "ce-type": `dev.flyerbase.object.v1.${kind}`,
    "ce-source": "//storage/demo/dev",
    "ce-subject": encodeHeaderUTF8(`buckets/${bucket}/objects/${name}`),
    "ce-time": time,
  };
}

function readRecords(file: string): unknown[] {
  try {
    const text = readFileSync(file, "utf8").trim();
    if (!text) return [];
    return text.split("\n").map((line) => JSON.parse(line));
  } catch {
    return [];
  }
}

describe("storage trigger functions", () => {
  test("demo: runs onObjectFinalized on a Flyerbase upload event", async () => {
    const app = makeAppDir("demo");
    const outFile = path.join(app.dir, "events.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectFinalized } from "firebase-functions/v2/storage";

export const makeThumbnail = onObjectFinalized((event) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    id: event.id,
    type: event.type,
    bucket: event.bucket,
    time: event.time,
    data: {
      bucket: event.data.bucket,
      name: event.data.name,
      size: event.data.size,
      sizeType: typeof event.data.size,
      contentType: event.data.contentType,
      md5Hash: event.data.md5Hash,
      generation: event.data.generation,
      generationType: typeof event.data.generation,
      timeCreated: event.data.timeCreated,
      hasMetadata: "metadata" in event.data,
    },
  }) + "\\n");
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      try {
        runner = await startRunner(modPath, "makeThumbnail");
      } catch (err) {
        console.log(`start run-function-main.js makeThumbnail -> failed: ${(err as Error).message.split("\n").slice(0, 3).join(" | ")}`);
        throw err;
      }
      const evId = `ev-demo-${randHex()}`;
      const evTime = "2026-12-29T15:30:00Z";
      const gen = "01MA26QH58CQ8NBNTF9KGEM51Z";
      const res = await runner.post(storageHeaders("finalized", "uploads", "users/alice/flyers/jazz.png", evId, evTime), {
        bucket: "uploads",
        name: "users/alice/flyers/jazz.png",
        size: 48213,
        contentType: "image/png",
        md5Hash: "gaC+jQbpismomaQC0bjoDQ==",
        generation: gen,
      });

      const recs = readRecords(outFile) as Array<{
        id: string;
        type: string;
        bucket: string;
        time: string;
        data: {
          bucket: string;
          name: string;
          size: number;
          sizeType: string;
          contentType: string;
          md5Hash: string;
          generation: string;
          generationType: string;
          timeCreated: string;
          hasMetadata: boolean;
        };
      }>;

      console.log(`POST dev.flyerbase.object.v1.finalized buckets/uploads/objects/users/alice/flyers/jazz.png -> HTTP ${res.status}`);
      if (recs.length > 0) {
        const r = recs[0]!;
        console.log(`  event.type=${r.type} event.bucket=${r.bucket}`);
        console.log(`  data.name=${r.data.name} data.size=${r.data.size} (${r.data.sizeType}) data.contentType=${r.data.contentType}`);
        console.log(`  data.generation=${r.data.generation} (${r.data.generationType}) data.timeCreated=${r.data.timeCreated}`);
      }

      assert.ok(res.status >= 200 && res.status < 300, `expected 2xx, got ${res.status}: ${res.text}`);
      assert.equal(recs.length, 1);
      const got = recs[0]!;
      assert.equal(got.id, evId);
      assert.equal(got.type, "google.cloud.storage.object.v1.finalized");
      assert.equal(got.bucket, "uploads");
      assert.equal(got.time, evTime);
      assert.equal(got.data.bucket, "uploads");
      assert.equal(got.data.name, "users/alice/flyers/jazz.png");
      assert.equal(got.data.size, 48213);
      assert.equal(got.data.sizeType, "number");
      assert.equal(got.data.contentType, "image/png");
      assert.equal(got.data.md5Hash, "gaC+jQbpismomaQC0bjoDQ==");
      assert.equal(got.data.generation, gen);
      assert.equal(got.data.generationType, "string");
      assert.equal(got.data.timeCreated, evTime);
      assert.equal(got.data.hasMetadata, false);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("delivers all fields to onObjectFinalized and onObjectDeleted with and without bucket options", async () => {
    const app = makeAppDir("both");
    const finOut = path.join(app.dir, "fin.jsonl");
    const finOptOut = path.join(app.dir, "fin-opt.jsonl");
    const delOut = path.join(app.dir, "del.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectFinalized, onObjectDeleted } from "firebase-functions/v2/storage";

function record(file, event) {
  appendFileSync(file, JSON.stringify({
    id: event.id,
    type: event.type,
    bucket: event.bucket,
    time: event.time,
    dataKeys: Object.keys(event.data).sort(),
    data: event.data,
    sizeType: typeof event.data.size,
    genType: typeof event.data.generation,
    metadataVal: event.data.metadata,
    hasMetadata: "metadata" in event.data,
  }) + "\\n");
}

export const onUploadNoBucket = onObjectFinalized((event) => record(${JSON.stringify(finOut)}, event));
export const onUploadWithBucket = onObjectFinalized({ bucket: "legacy-firebase-bucket.appspot.com" }, (event) => record(${JSON.stringify(finOptOut)}, event));
export const onRemove = onObjectDeleted({ bucket: "another-firebase-bucket" }, (event) => record(${JSON.stringify(delOut)}, event));
`,
    );

    let rFin: RunningRunner | undefined;
    let rFinOpt: RunningRunner | undefined;
    let rDel: RunningRunner | undefined;
    try {
      // All three exports live in one app; no FIREBASE_CONFIG in env.
      rFin = await startRunner(modPath, "onUploadNoBucket");
      rFinOpt = await startRunner(modPath, "onUploadWithBucket");
      rDel = await startRunner(modPath, "onRemove");

      const bucketA = `bkt-${randHex()}`;
      const nameA = `photos/${randHex()}.jpg`;
      const idA = `id-${randHex()}`;
      const timeA = "2026-12-29T16:00:01Z";
      const genA = `gen-${randHex(8)}`;
      const md5A = Buffer.from(`hash-${randHex()}`).toString("base64");

      // 1. onObjectFinalized without bucket option, no timeCreated -> falls back to ce-time.
      const resA = await rFin.post(storageHeaders("finalized", bucketA, nameA, idA, timeA), {
        bucket: bucketA,
        name: nameA,
        size: 12345,
        contentType: "image/jpeg",
        md5Hash: md5A,
        generation: genA,
      });
      assert.ok(resA.status >= 200 && resA.status < 300, `fin status=${resA.status}: ${resA.text}`);

      // 2. Registered object with explicit timeCreated and zero bytes, no md5Hash (multipart copy).
      const idB = `id-${randHex()}`;
      const timeB = "2026-12-29T16:05:00Z";
      const origCreated = "2024-03-01T10:00:00.123456Z";
      const genB = `gen-${randHex(8)}`;
      const resB = await rFinOpt.post(storageHeaders("finalized", bucketA, "empty.bin", idB, timeB), {
        bucket: bucketA,
        name: "empty.bin",
        size: 0,
        contentType: "application/octet-stream",
        generation: genB,
        timeCreated: origCreated,
      });
      assert.ok(resB.status >= 200 && resB.status < 300, `finOpt status=${resB.status}: ${resB.text}`);

      // 3. onObjectDeleted with a different bucket in options -> still receives Flyerbase's bucket.
      const bucketC = `delbkt-${randHex()}`;
      const nameC = `archive/${randHex()}.csv`;
      const idC = `id-${randHex()}`;
      const timeC = "2026-12-29T16:10:00Z";
      const genC = `gen-${randHex(8)}`;
      const md5C = Buffer.from(`del-${randHex()}`).toString("base64");
      const resC = await rDel.post(storageHeaders("deleted", bucketC, nameC, idC, timeC), {
        bucket: bucketC,
        name: nameC,
        size: 9876,
        contentType: "text/csv",
        md5Hash: md5C,
        generation: genC,
      });
      assert.ok(resC.status >= 200 && resC.status < 300, `del status=${resC.status}: ${resC.text}`);

      type Rec = {
        id: string;
        type: string;
        bucket: string;
        time: string;
        data: Record<string, unknown>;
        sizeType: string;
        genType: string;
        metadataVal: unknown;
        hasMetadata: boolean;
      };
      const [recA] = readRecords(finOut) as Rec[];
      const [recB] = readRecords(finOptOut) as Rec[];
      const [recC] = readRecords(delOut) as Rec[];

      assert.ok(recA);
      assert.equal(recA.id, idA);
      assert.equal(recA.type, "google.cloud.storage.object.v1.finalized");
      assert.equal(recA.bucket, bucketA);
      assert.equal(recA.time, timeA);
      assert.equal(recA.data.bucket, bucketA);
      assert.equal(recA.data.name, nameA);
      assert.equal(recA.data.size, 12345);
      assert.equal(recA.sizeType, "number");
      assert.equal(recA.data.contentType, "image/jpeg");
      assert.equal(recA.data.md5Hash, md5A);
      assert.equal(recA.data.generation, genA);
      assert.equal(recA.genType, "string");
      assert.equal(recA.data.timeCreated, timeA);
      assert.equal(recA.metadataVal, undefined);
      assert.equal(recA.hasMetadata, false);

      assert.ok(recB);
      assert.equal(recB.bucket, bucketA, "bucket option must not override or reject Flyerbase bucket");
      assert.equal(recB.data.bucket, bucketA);
      assert.equal(recB.data.size, 0);
      assert.equal(recB.sizeType, "number");
      assert.equal(recB.data.timeCreated, origCreated, "explicit timeCreated from event data must be preserved");
      assert.equal(recB.data.generation, genB);
      assert.equal(recB.data.md5Hash, undefined);
      assert.equal(recB.hasMetadata, false);

      assert.ok(recC);
      assert.equal(recC.id, idC);
      assert.equal(recC.type, "google.cloud.storage.object.v1.deleted");
      assert.equal(recC.bucket, bucketC);
      assert.equal(recC.time, timeC);
      assert.equal(recC.data.bucket, bucketC);
      assert.equal(recC.data.name, nameC);
      assert.equal(recC.data.size, 9876);
      assert.equal(recC.sizeType, "number");
      assert.equal(recC.data.contentType, "text/csv");
      assert.equal(recC.data.md5Hash, md5C);
      assert.equal(recC.data.generation, genC);
      assert.equal(recC.genType, "string");
      assert.equal(recC.data.timeCreated, timeC);
      assert.equal(recC.hasMetadata, false);
    } finally {
      await rFin?.stop();
      await rFinOpt?.stop();
      await rDel?.stop();
      app.cleanup();
    }
  });

  test("preserves object names with spaces, slashes, umlauts, and percent signs", async () => {
    const app = makeAppDir("names");
    const finOut = path.join(app.dir, "fin.jsonl");
    const delOut = path.join(app.dir, "del.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectFinalized, onObjectDeleted } from "firebase-functions/v2/storage";

export const onFin = onObjectFinalized((event) => {
  appendFileSync(${JSON.stringify(finOut)}, JSON.stringify({ bucket: event.bucket, name: event.data.name }) + "\\n");
});
export const onDel = onObjectDeleted((event) => {
  appendFileSync(${JSON.stringify(delOut)}, JSON.stringify({ bucket: event.bucket, name: event.data.name }) + "\\n");
});
`,
    );

    let rFin: RunningRunner | undefined;
    let rDel: RunningRunner | undefined;
    try {
      rFin = await startRunner(modPath, "onFin");
      rDel = await startRunner(modPath, "onDel");

      const names = [
        `users/müller/my folder/report 100% ${randHex()}.pdf`,
        `a/b/über%20file%2Fname ${randHex()}.txt`,
        `straße/größe 50% + 50%/${randHex()}.png`,
      ];
      for (const name of names) {
        const bkt = `bkt-${randHex()}`;
        const r1 = await rFin.post(storageHeaders("finalized", bkt, name, `id-${randHex()}`, "2026-12-29T17:00:00Z"), {
          bucket: bkt,
          name,
          size: 42,
          contentType: "application/octet-stream",
          generation: `g-${randHex()}`,
        });
        assert.ok(r1.status >= 200 && r1.status < 300, `fin ${name}: status=${r1.status} ${r1.text}`);

        const r2 = await rDel.post(storageHeaders("deleted", bkt, name, `id-${randHex()}`, "2026-12-29T17:00:01Z"), {
          bucket: bkt,
          name,
          size: 42,
          contentType: "application/octet-stream",
          generation: `g-${randHex()}`,
        });
        assert.ok(r2.status >= 200 && r2.status < 300, `del ${name}: status=${r2.status} ${r2.text}`);
      }

      const finRecs = readRecords(finOut) as Array<{ name: string }>;
      const delRecs = readRecords(delOut) as Array<{ name: string }>;
      assert.deepEqual(finRecs.map((r) => r.name), names);
      assert.deepEqual(delRecs.map((r) => r.name), names);
    } finally {
      await rFin?.stop();
      await rDel?.stop();
      app.cleanup();
    }
  });

  test("returns 400 without calling the function for wrong or malformed events", async () => {
    const app = makeAppDir("bad");
    const callsFile = path.join(app.dir, "calls.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectFinalized, onObjectDeleted } from "firebase-functions/v2/storage";

export const onFin = onObjectFinalized((event) => {
  appendFileSync(${JSON.stringify(callsFile)}, JSON.stringify({ fn: "fin", id: event.id }) + "\\n");
});
export const onDel = onObjectDeleted((event) => {
  appendFileSync(${JSON.stringify(callsFile)}, JSON.stringify({ fn: "del", id: event.id }) + "\\n");
});
`,
    );

    let rFin: RunningRunner | undefined;
    let rDel: RunningRunner | undefined;
    try {
      rFin = await startRunner(modPath, "onFin");
      rDel = await startRunner(modPath, "onDel");

      const validData = {
        bucket: "uploads",
        name: "a/b.txt",
        size: 10,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      };

      const badForFin: Array<[string, Record<string, string>, unknown]> = [
        ["delete event to onObjectFinalized", storageHeaders("deleted", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), validData],
        [
          "document event to onObjectFinalized",
          {
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.document.v1.created",
            "ce-source": "//data/demo/dev",
            "ce-subject": "documents/orders/o1",
            "ce-time": "2026-12-29T18:00:00Z",
          },
          { new: { ok: true } },
        ],
        [
          "schedule event to onObjectFinalized",
          {
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.schedule.v1.fired",
            "ce-source": "//scheduler/demo/dev",
            "ce-subject": "schedules/nightly",
            "ce-time": "2026-12-29T18:00:00Z",
          },
          {},
        ],
        [
          "dry run to onObjectFinalized",
          { ...storageHeaders("finalized", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), "ce-flyerbasedryrun": "true" },
          validData,
        ],
        ["missing bucket in data", storageHeaders("finalized", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), { name: "a/b.txt", size: 10 }],
        ["missing name in data", storageHeaders("finalized", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), { bucket: "uploads", size: 10 }],
        ["non-JSON body", storageHeaders("finalized", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), "{not-json"],
      ];

      for (const [label, hdrs, body] of badForFin) {
        const res: { status: number; text: string } = await rFin.post(hdrs, body);
        assert.equal(res.status, 400, `${label}: expected 400, got ${res.status} (${res.text})`);
        assert.ok(res.text.trim().length > 0, `${label}: expected 400 body explaining why`);
      }

      // Finalize event sent to onObjectDeleted must also get 400 and not call handler.
      const resFinToDel = await rDel.post(storageHeaders("finalized", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T18:00:00Z"), validData);
      assert.equal(resFinToDel.status, 400, `finalized to onObjectDeleted: expected 400, got ${resFinToDel.status} (${resFinToDel.text})`);
      assert.ok(resFinToDel.text.trim().length > 0);

      assert.deepEqual(readRecords(callsFile), [], "neither function should have been called on 400 events");
    } finally {
      await rFin?.stop();
      await rDel?.stop();
      app.cleanup();
    }
  });

  test("waits for async handler before 2xx and returns 500 on throw or rejected promise", async () => {
    const app = makeAppDir("async");
    const doneFile = path.join(app.dir, "done.txt");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { writeFileSync } from "node:fs";
import { onObjectFinalized } from "firebase-functions/v2/storage";

export const handler = onObjectFinalized(async (event) => {
  if (event.data.name === "sync-throw.txt") {
    throw new Error("sync boom");
  }
  if (event.data.name === "async-reject.txt") {
    await new Promise((r) => setTimeout(r, 20));
    throw new Error("async boom");
  }
  await new Promise((r) => setTimeout(r, 120));
  writeFileSync(${JSON.stringify(doneFile)}, event.id);
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(modPath, "handler");

      const rSync = await runner.post(storageHeaders("finalized", "uploads", "sync-throw.txt", `e-${randHex()}`, "2026-12-29T19:00:00Z"), {
        bucket: "uploads",
        name: "sync-throw.txt",
        size: 1,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      assert.equal(rSync.status, 500, `sync throw: got ${rSync.status} (${rSync.text})`);

      const rAsync = await runner.post(storageHeaders("finalized", "uploads", "async-reject.txt", `e-${randHex()}`, "2026-12-29T19:00:01Z"), {
        bucket: "uploads",
        name: "async-reject.txt",
        size: 1,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      assert.equal(rAsync.status, 500, `async reject: got ${rAsync.status} (${rAsync.text})`);

      // Valid async upload: 2xx must only arrive once the promise is done.
      const okId = `ok-${randHex()}`;
      const t0 = Date.now();
      const rOk = await runner.post(storageHeaders("finalized", "uploads", "good.txt", okId, "2026-12-29T19:00:02Z"), {
        bucket: "uploads",
        name: "good.txt",
        size: 5,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      const elapsed = Date.now() - t0;
      assert.ok(rOk.status >= 200 && rOk.status < 300, `valid async: got ${rOk.status} (${rOk.text})`);
      assert.ok(elapsed >= 100, `expected response after async work (~120ms), returned in ${elapsed}ms`);
      assert.equal(readFileSync(doneFile, "utf8"), okId, "handler must have completed before HTTP response");
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("rejects onObjectArchived and onObjectMetadataUpdated at startup while allowing onObjectFinalized", async () => {
    const app = makeAppDir("unsupported");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { onObjectFinalized, onObjectArchived, onObjectMetadataUpdated } from "firebase-functions/v2/storage";

export const onFin = onObjectFinalized(() => {});
export const onArch = onObjectArchived(() => {});
export const onArchBucket = onObjectArchived({ bucket: "bkt" }, () => {});
export const onMeta = onObjectMetadataUpdated(() => {});
export const onMetaBucket = onObjectMetadataUpdated({ bucket: "bkt" }, () => {});
`,
    );

    let rFin: RunningRunner | undefined;
    try {
      rFin = await startRunner(modPath, "onFin");
      for (const exp of ["onArch", "onArchBucket", "onMeta", "onMetaBucket"]) {
        const res = await runUntilExit([modPath, exp]);
        assert.notEqual(res.code, 0, `${exp}: expected non-zero exit code`);
        assert.ok(res.output.trim().length > 0, `${exp}: expected error message`);
        assert.ok(
          res.output.includes(exp) || /archived|metadata|not supported|unsupported/i.test(res.output),
          `${exp}: expected clear reason in output:\n${res.output}`,
        );
      }
    } finally {
      await rFin?.stop();
      app.cleanup();
    }
  });

  test("keeps document triggers, onSchedule, onCall, and onRequest working as before", async () => {
    const app = makeAppDir("unchanged");
    const outFile = path.join(app.dir, "out.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";
import { onSchedule } from "firebase-functions/v2/scheduler";
import { onCall, onRequest } from "firebase-functions/v2/https";
import { onObjectFinalized } from "firebase-functions/v2/storage";

export const onDoc = onDocumentCreated("items/{id}", (e) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "doc", id: e.params.id }) + "\\n");
});
export const onTick = onSchedule("every 5 minutes", () => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "schedule" }) + "\\n");
});
export const onEcho = onCall((req) => ({ echoed: req.data }));
export const onHttp = onRequest((_req, res) => res.send("hi"));
export const onFile = onObjectFinalized(() => {});
`,
    );

    let rDoc: RunningRunner | undefined;
    let rSched: RunningRunner | undefined;
    let rCall: RunningRunner | undefined;
    try {
      // 1. onRequest still exits non-zero at startup.
      const httpRes = await runUntilExit([modPath, "onHttp"]);
      assert.notEqual(httpRes.code, 0, "onRequest should still be refused at startup");

      // 2. onDocumentCreated still runs.
      rDoc = await startRunner(modPath, "onDoc");
      const docId = `i-${randHex()}`;
      const dRes = await rDoc.post(
        {
          "ce-specversion": "1.0",
          "ce-id": `e-${randHex()}`,
          "ce-type": "dev.flyerbase.document.v1.created",
          "ce-source": "//data/demo/dev",
          "ce-subject": `documents/items/${docId}`,
          "ce-time": "2026-12-29T20:00:00Z",
        },
        { new: { ok: true } },
      );
      assert.ok(dRes.status >= 200 && dRes.status < 300, `onDoc status=${dRes.status}: ${dRes.text}`);

      // 3. onSchedule still runs.
      rSched = await startRunner(modPath, "onTick");
      const sRes = await rSched.post(
        {
          "ce-specversion": "1.0",
          "ce-id": `e-${randHex()}`,
          "ce-type": "dev.flyerbase.schedule.v1.fired",
          "ce-source": "//scheduler/demo/dev",
          "ce-subject": "schedules/onTick",
          "ce-time": "2026-12-29T20:00:01Z",
        },
        {},
      );
      assert.ok(sRes.status >= 200 && sRes.status < 300, `onTick status=${sRes.status}: ${sRes.text}`);

      // 4. onCall still runs (unauthenticated call).
      rCall = await startRunner(modPath, "onEcho", {
        FLYERBASE_ISSUER: "https://auth.example.test",
        FLYERBASE_AUDIENCE: "fb-test",
      });
      const val = `v-${randHex()}`;
      const cRes = await rCall.post({}, { data: { val } });
      assert.equal(cRes.status, 200, `onEcho status=${cRes.status}: ${cRes.text}`);
      assert.deepEqual(JSON.parse(cRes.text), { result: { echoed: { val } } });

      const recs = readRecords(outFile) as Array<{ kind: string; id?: string }>;
      assert.deepEqual(recs, [{ kind: "doc", id: docId }, { kind: "schedule" }]);
    } finally {
      await rDoc?.stop();
      await rSched?.stop();
      await rCall?.stop();
      app.cleanup();
    }
  });

  test("documents storage triggers, folder trigger example, bucket option, and reading the file", () => {
    const readme = readFileSync(path.join(bridgeDir, "README.md"), "utf8");
    assert.ok(readme.includes("onObjectFinalized"), "README must mention onObjectFinalized");
    assert.ok(readme.includes("onObjectDeleted"), "README must mention onObjectDeleted");
    assert.match(readme, /storage:\s*\n\s*bucket:/, "README must show a Function storage trigger for a folder");
    assert.match(readme, /prefix:/, "README storage trigger example must show a folder prefix");
    assert.match(readme, /bucket.*option|options.*bucket/i, "README must note that a bucket in the function's options is not compared");
    assert.match(readme, /reads? the file|read.*file.*itself|wherever.*code looks/i, "README must say the function still reads the file itself");
  });

  test("delivers delete fields including timeCreated, size 0, omitted md5Hash, numeric generation string, and Flyerbase bucket without bucket option", async () => {
    const app = makeAppDir("del-fields");
    const delOut = path.join(app.dir, "del.jsonl");
    const finOut = path.join(app.dir, "fin.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectFinalized, onObjectDeleted } from "firebase-functions/v2/storage";

function record(file, event) {
  appendFileSync(file, JSON.stringify({
    id: event.id,
    type: event.type,
    bucket: event.bucket,
    time: event.time,
    data: event.data,
    sizeType: typeof event.data.size,
    genType: typeof event.data.generation,
    hasMd5Hash: "md5Hash" in event.data,
    hasMetadata: "metadata" in event.data,
  }) + "\\n");
}

export const onDelNoBucket = onObjectDeleted((event) => record(${JSON.stringify(delOut)}, event));
export const onFinNoBucket = onObjectFinalized((event) => record(${JSON.stringify(finOut)}, event));
`,
    );

    let rDel: RunningRunner | undefined;
    let rFin: RunningRunner | undefined;
    try {
      // Neither handler sets a bucket option, and FIREBASE_CONFIG is unset.
      rDel = await startRunner(modPath, "onDelNoBucket");
      rFin = await startRunner(modPath, "onFinNoBucket");

      const delBucket = `delbkt-${randHex()}`;
      const delName = `copied/${randHex()}-empty.bin`;
      const delId = `id-${randHex()}`;
      const delTime = "2026-12-29T21:15:00Z";
      const origCreated = "2025-07-04T08:30:00.500000Z";
      const delGen = `${1735490000000000 + parseInt(randHex(2), 16)}`;

      // Delete of a 0-byte copied file with explicit timeCreated, no md5Hash, and all-digit generation.
      const resDel = await rDel.post(storageHeaders("deleted", delBucket, delName, delId, delTime), {
        bucket: delBucket,
        name: delName,
        size: 0,
        contentType: "application/octet-stream",
        generation: delGen,
        timeCreated: origCreated,
      });
      assert.ok(resDel.status >= 200 && resDel.status < 300, `del status=${resDel.status}: ${resDel.text}`);

      // Upload with an all-digit generation string must also keep generation as a string and deliver Flyerbase's bucket.
      const finBucket = `finbkt-${randHex()}`;
      const finName = `numeric/${randHex()}.txt`;
      const finId = `id-${randHex()}`;
      const finTime = "2026-12-29T21:16:00Z";
      const finGen = `${1735499000000000 + parseInt(randHex(2), 16)}`;
      const resFin = await rFin.post(storageHeaders("finalized", finBucket, finName, finId, finTime), {
        bucket: finBucket,
        name: finName,
        size: 0,
        contentType: "text/plain",
        generation: finGen,
      });
      assert.ok(resFin.status >= 200 && resFin.status < 300, `fin status=${resFin.status}: ${resFin.text}`);

      type Rec = {
        id: string;
        type: string;
        bucket: string;
        time: string;
        data: Record<string, unknown>;
        sizeType: string;
        genType: string;
        hasMd5Hash: boolean;
        hasMetadata: boolean;
      };
      const [recDel] = readRecords(delOut) as Rec[];
      const [recFin] = readRecords(finOut) as Rec[];

      assert.ok(recDel);
      assert.equal(recDel.id, delId);
      assert.equal(recDel.type, "google.cloud.storage.object.v1.deleted");
      assert.equal(recDel.bucket, delBucket, "delete without bucket option must receive Flyerbase bucket");
      assert.equal(recDel.data.bucket, delBucket, "delete data.bucket must be Flyerbase bucket");
      assert.equal(recDel.data.name, delName);
      assert.equal(recDel.data.size, 0, "delete of 0-byte file must deliver numeric 0");
      assert.equal(recDel.sizeType, "number", "delete size 0 must have typeof number");
      assert.equal(recDel.data.timeCreated, origCreated, "delete must preserve explicit timeCreated from event data");
      assert.equal(recDel.data.md5Hash, undefined, "delete without md5Hash must omit md5Hash");
      assert.equal(recDel.hasMd5Hash, false, "delete without md5Hash must not set md5Hash to empty string");
      assert.equal(recDel.data.generation, delGen);
      assert.equal(recDel.genType, "string", "all-digit generation on delete must stay a string");
      assert.equal(recDel.hasMetadata, false);

      assert.ok(recFin);
      assert.equal(recFin.bucket, finBucket);
      assert.equal(recFin.data.bucket, finBucket);
      assert.equal(recFin.data.generation, finGen);
      assert.equal(recFin.genType, "string", "all-digit generation on finalize must stay a string");
      assert.equal(recFin.data.size, 0);
      assert.equal(recFin.sizeType, "number");
    } finally {
      await rDel?.stop();
      await rFin?.stop();
      app.cleanup();
    }
  });

  test("waits for async onObjectDeleted before 2xx and returns 500 on sync throw or rejected promise", async () => {
    const app = makeAppDir("del-async");
    const doneFile = path.join(app.dir, "done.txt");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { writeFileSync } from "node:fs";
import { onObjectDeleted } from "firebase-functions/v2/storage";

export const onDel = onObjectDeleted((event) => {
  if (event.data.name === "sync-throw.txt") {
    throw new Error("sync delete boom");
  }
  if (event.data.name === "async-reject.txt") {
    return new Promise((_, reject) => setTimeout(() => reject(new Error("async delete boom")), 20));
  }
  return new Promise((resolve) => {
    setTimeout(() => {
      writeFileSync(${JSON.stringify(doneFile)}, event.id);
      resolve();
    }, 120);
  });
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(modPath, "onDel");

      const rSync = await runner.post(storageHeaders("deleted", "uploads", "sync-throw.txt", `e-${randHex()}`, "2026-12-29T21:20:00Z"), {
        bucket: "uploads",
        name: "sync-throw.txt",
        size: 1,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      assert.equal(rSync.status, 500, `delete sync throw: got ${rSync.status} (${rSync.text})`);

      const rAsync = await runner.post(storageHeaders("deleted", "uploads", "async-reject.txt", `e-${randHex()}`, "2026-12-29T21:20:01Z"), {
        bucket: "uploads",
        name: "async-reject.txt",
        size: 1,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      assert.equal(rAsync.status, 500, `delete async reject: got ${rAsync.status} (${rAsync.text})`);

      const okId = `del-ok-${randHex()}`;
      const t0 = Date.now();
      const rOk = await runner.post(storageHeaders("deleted", "uploads", "good.txt", okId, "2026-12-29T21:20:02Z"), {
        bucket: "uploads",
        name: "good.txt",
        size: 5,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      });
      const elapsed = Date.now() - t0;
      assert.ok(rOk.status >= 200 && rOk.status < 300, `delete async ok: got ${rOk.status} (${rOk.text})`);
      assert.ok(elapsed >= 100, `delete response returned in ${elapsed}ms before async handler finished`);
      assert.equal(readFileSync(doneFile, "utf8"), okId, "delete handler must finish before 2xx");
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

  test("returns 400 without calling onObjectDeleted for dry-run, missing bucket, missing name, and malformed events", async () => {
    const app = makeAppDir("del-bad");
    const callsFile = path.join(app.dir, "calls.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onObjectDeleted } from "firebase-functions/v2/storage";

export const onDel = onObjectDeleted((event) => {
  appendFileSync(${JSON.stringify(callsFile)}, JSON.stringify({ id: event.id }) + "\\n");
});
`,
    );

    let rDel: RunningRunner | undefined;
    try {
      rDel = await startRunner(modPath, "onDel");
      const validData = {
        bucket: "uploads",
        name: "a/b.txt",
        size: 10,
        contentType: "text/plain",
        generation: `g-${randHex()}`,
      };
      const badForDel: Array<[string, Record<string, string>, unknown]> = [
        [
          "dry run to onObjectDeleted",
          { ...storageHeaders("deleted", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T21:25:00Z"), "ce-flyerbasedryrun": "true" },
          validData,
        ],
        ["missing bucket in delete data", storageHeaders("deleted", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T21:25:00Z"), { name: "a/b.txt", size: 10 }],
        ["missing name in delete data", storageHeaders("deleted", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T21:25:00Z"), { bucket: "uploads", size: 10 }],
        [
          "document deleted event to onObjectDeleted",
          {
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.document.v1.deleted",
            "ce-source": "//data/demo/dev",
            "ce-subject": "documents/orders/o1",
            "ce-time": "2026-12-29T21:25:00Z",
          },
          { old: { ok: true } },
        ],
        ["non-JSON body to onObjectDeleted", storageHeaders("deleted", "uploads", "a/b.txt", `e-${randHex()}`, "2026-12-29T21:25:00Z"), "{not-json"],
      ];

      for (const [label, hdrs, body] of badForDel) {
        const res: { status: number; text: string } = await rDel.post(hdrs, body);
        assert.equal(res.status, 400, `${label}: expected 400, got ${res.status} (${res.text})`);
        assert.ok(res.text.trim().length > 0, `${label}: expected 400 body explaining why`);
      }

      assert.deepEqual(readRecords(callsFile), [], "onObjectDeleted must not be called on 400 events");
    } finally {
      await rDel?.stop();
      app.cleanup();
    }
  });
});

