import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
// Compiled, this file lives in dist/test/; source lives in test/.
const bridgeDir = path.basename(path.dirname(here)) === "dist" ? path.resolve(here, "../..") : path.resolve(here, "..");
const runnerMain = path.join(bridgeDir, "dist/src/run-function-main.js");

function randHex(n = 4): string {
  return randomBytes(n).toString("hex");
}

function randomIsoTime(seed: number): string {
  const base = Date.UTC(2026, 0, 1, 0, 0, 0);
  const offsetSec = (parseInt(randHex(3), 16) + seed * 3661) % (300 * 86400);
  return new Date(base + offsetSec * 1000).toISOString().replace(".000Z", "Z");
}

function makeAppDir(prefix: string): { dir: string; cleanup: () => void } {
  const dir = mkdtempSync(path.join(tmpdir(), `fb-task-${prefix}-`));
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

interface HttpResult {
  status: number;
  text: string;
}

interface RunningRunner {
  url: string;
  postJson: (headers: Record<string, string>, value: unknown) => Promise<HttpResult>;
  postRaw: (headers: Record<string, string>, rawBody?: string) => Promise<HttpResult>;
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
    async postJson(headers: Record<string, string>, value: unknown): Promise<HttpResult> {
      const res: Response = await fetch(url, {
        method: "POST",
        headers: { "content-type": "application/json", ...headers },
        body: JSON.stringify(value),
        signal: AbortSignal.timeout(10_000),
      });
      return { status: res.status, text: await res.text() };
    },
    async postRaw(headers: Record<string, string>, rawBody = ""): Promise<HttpResult> {
      const res: Response = await fetch(url, {
        method: "POST",
        headers,
        body: rawBody,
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
    child.stdout?.on("data", (c: Buffer) => {
      output += c.toString("utf8");
    });
    child.stderr?.on("data", (c: Buffer) => {
      output += c.toString("utf8");
    });
    child.once("exit", (code) => {
      clearTimeout(timer);
      resolve({ code, output });
    });
  });
}

function taskHeaders(
  queue: string,
  id: string,
  time: string,
  extra: Record<string, string> = {},
): Record<string, string> {
  return {
    "ce-specversion": "1.0",
    "ce-id": id,
    "ce-type": "dev.flyerbase.task.v1.dispatched",
    "ce-source": "//tasks/demo/dev",
    "ce-subject": `tasks/${queue}`,
    "ce-time": time,
    ...extra,
  };
}

function readRecords(file: string): unknown[] {
  try {
    const text = readFileSync(file, "utf8").trim();
    if (!text) return [];
    return text.split("\n").map((line) => JSON.parse(line) as unknown);
  } catch {
    return [];
  }
}

function assertScheduledTime(scheduledTime: unknown, evTime: string, label: string): void {
  if (typeof scheduledTime !== "string") {
    assert.fail(`${label}: req.scheduledTime must be a string, got ${JSON.stringify(scheduledTime)}`);
  }
  assert.match(scheduledTime, /^\d{4}-\d\d-\d\dT/, `${label}: req.scheduledTime must be an RFC 3339 timestamp, got ${JSON.stringify(scheduledTime)}`);
  assert.equal(
    Date.parse(scheduledTime),
    Date.parse(evTime),
    `${label}: req.scheduledTime=${JSON.stringify(scheduledTime)} does not match ${evTime}`,
  );
}

function assertTaskEta(headers: Record<string, string | undefined>, evTime: string, label: string): void {
  const eta = headers["x-cloudtasks-tasketa"];
  if (typeof eta !== "string" || eta.trim().length === 0) {
    assert.fail(`${label}: x-cloudtasks-tasketa must be a non-empty string, got ${JSON.stringify(eta)}`);
  }
  const wantMs = Date.parse(evTime);
  const asNum = Number(eta);
  const gotMs = Number.isFinite(asNum) ? asNum * 1000 : Date.parse(eta);
  assert.equal(gotMs, wantMs, `${label}: x-cloudtasks-tasketa=${JSON.stringify(eta)} does not match ${evTime}`);
}

test("task queue functions: demo runs onTaskDispatched on a Flyerbase task event", async () => {
    const app = makeAppDir("demo");
    const outFile = path.join(app.dir, "tasks.jsonl");
    const modPath = path.join(app.dir, "index.mjs");
    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const resizePhoto = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    data: req.data,
    queueName: req.queueName,
    id: req.id,
    scheduledTime: req.scheduledTime,
    retryCount: req.retryCount,
    hasAuth: req.auth !== undefined,
    headers: {
      "x-cloudtasks-queuename": req.headers?.["x-cloudtasks-queuename"],
      "x-cloudtasks-taskname": req.headers?.["x-cloudtasks-taskname"],
      "x-cloudtasks-taskretrycount": req.headers?.["x-cloudtasks-taskretrycount"],
      "x-cloudtasks-tasketa": req.headers?.["x-cloudtasks-tasketa"],
    },
  }) + "\\n");
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      console.log("$ node dist/src/run-function-main.js ./app/index.js resizePhoto");
      try {
        runner = await startRunner(modPath, "resizePhoto");
      } catch (err) {
        const line = (err as Error).message
          .split("\n")
          .find((l) => l.includes("run-function:")) ?? (err as Error).message.split("\n")[0];
        console.log(line);
        throw err;
      }

      const evTime = "2026-12-30T15:00:00.000Z";
      const res = await runner.postJson(
        taskHeaders("thumbnails", "photo-42", evTime, { "Flyerbase-Delivery-Attempt": "1" }),
        { photo: "photos/42.jpg", width: 800 },
      );

      type DemoRec = {
        data: unknown;
        queueName: string;
        id: string;
        scheduledTime: string;
        retryCount: number;
        hasAuth: boolean;
        headers: Record<string, string | undefined>;
      };
      const recs = readRecords(outFile) as DemoRec[];

      console.log(`POST dev.flyerbase.task.v1.dispatched tasks/thumbnails id=photo-42 -> HTTP ${res.status}`);
      if (recs.length > 0) {
        const r = recs[0]!;
        console.log(`  req.queueName=${r.queueName} req.id=${r.id} req.retryCount=${r.retryCount}`);
        console.log(`  req.scheduledTime=${r.scheduledTime}`);
        console.log(`  req.data=${JSON.stringify(r.data)}`);
        console.log(
          `  x-cloudtasks-queuename=${r.headers["x-cloudtasks-queuename"]} x-cloudtasks-taskname=${r.headers["x-cloudtasks-taskname"]} x-cloudtasks-taskretrycount=${r.headers["x-cloudtasks-taskretrycount"]}`,
        );
      }

      assert.ok(res.status >= 200 && res.status < 300, `expected 2xx, got ${res.status}: ${res.text}`);
      assert.equal(recs.length, 1);
      const got = recs[0]!;
      assert.deepEqual(got.data, { photo: "photos/42.jpg", width: 800 });
      assert.equal(got.queueName, "thumbnails");
      assert.equal(got.id, "photo-42");
      assertScheduledTime(got.scheduledTime, evTime, "demo");
      assert.equal(got.retryCount, 0);
      assert.equal(got.hasAuth, false);
      assert.equal(got.headers["x-cloudtasks-queuename"], "thumbnails");
      assert.equal(got.headers["x-cloudtasks-taskname"], "photo-42");
      assert.equal(got.headers["x-cloudtasks-taskretrycount"], "0");
      assertTaskEta(got.headers, evTime, "demo");
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

test("task queue functions: delivers any JSON payload including null, lists, primitives, multi-script text, and empty body", async () => {
    const app = makeAppDir("payloads");
    const esmOut = path.join(app.dir, "esm.jsonl");
    const cjsOut = path.join(app.dir, "cjs.jsonl");
    const esmPath = path.join(app.dir, "index.mjs");
    const cjsPath = path.join(app.dir, "index.cjs");

    writeFileSync(
      esmPath,
      `
import { appendFileSync } from "node:fs";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const handle = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(esmOut)}, JSON.stringify({
    id: req.id,
    data: req.data,
    dataIsNull: req.data === null,
    dataType: typeof req.data,
  }) + "\\n");
});
`,
    );

    writeFileSync(
      cjsPath,
      `
const { appendFileSync } = require("node:fs");
const { onTaskDispatched } = require("firebase-functions/v2/tasks");

exports.handleCjs = onTaskDispatched({ retryConfig: { maxAttempts: 3 } }, (req) => {
  appendFileSync(${JSON.stringify(cjsOut)}, JSON.stringify({
    id: req.id,
    data: req.data,
    queueName: req.queueName,
  }) + "\\n");
});
`,
    );

    let rEsm: RunningRunner | undefined;
    let rCjs: RunningRunner | undefined;
    try {
      rEsm = await startRunner(esmPath, "handle");
      rCjs = await startRunner(cjsPath, "handleCjs");

      const queue = `payloads-${randHex()}`;
      const evTime = randomIsoTime(1);

      const objPayload = {
        photo: `photos/${randHex()}.jpg`,
        size: 1024,
        ok: true,
        nothing: null,
        tags: ["münchen", `tag-${randHex()}`],
      };
      const listPayload = [1, `two-${randHex()}`, null, false, { nested: randHex() }, ["inner"]];
      const scriptText = `Café 東京 مرحبا Привет 한국어 🚀 ${randHex()}`;

      const jsonCases: Array<{ label: string; value: unknown }> = [
        { label: "nested object", value: objPayload },
        { label: "object with a data key", value: { data: { inner: randHex() }, count: 2 } },
        { label: "explicit JSON null", value: null },
        { label: "JSON list", value: listPayload },
        { label: "multi-script text", value: scriptText },
        { label: "empty JSON string", value: "" },
        { label: "zero number", value: 0 },
        { label: "negative float", value: -42.5 },
        { label: "boolean false", value: false },
        { label: "boolean true", value: true },
      ];

      for (const c of jsonCases) {
        const id = `t-${randHex()}`;
        const res = await rEsm.postJson(taskHeaders(queue, id, evTime), c.value);
        assert.ok(res.status >= 200 && res.status < 300, `${c.label}: expected 2xx, got ${res.status}: ${res.text}`);
      }

      // Task without data: empty HTTP body with application/json content-type.
      const emptyWithCtId = `empty-ct-${randHex()}`;
      const rEmptyCt = await rEsm.postRaw(
        { "content-type": "application/json", ...taskHeaders(queue, emptyWithCtId, evTime) },
        "",
      );
      assert.ok(rEmptyCt.status >= 200 && rEmptyCt.status < 300, `empty body with content-type: got ${rEmptyCt.status}: ${rEmptyCt.text}`);

      // Task without data: empty HTTP body with no content-type header.
      const emptyNoCtId = `empty-noct-${randHex()}`;
      const rEmptyNoCt = await rEsm.postRaw(taskHeaders(queue, emptyNoCtId, evTime), "");
      assert.ok(rEmptyNoCt.status >= 200 && rEmptyNoCt.status < 300, `empty body without content-type: got ${rEmptyNoCt.status}: ${rEmptyNoCt.text}`);

      type PayloadRec = { id: string; data: unknown; dataIsNull: boolean; dataType: string };
      const recs = readRecords(esmOut) as PayloadRec[];
      assert.equal(recs.length, jsonCases.length + 2);

      for (let i = 0; i < jsonCases.length; i++) {
        const c = jsonCases[i]!;
        const rec = recs[i]!;
        assert.deepEqual(rec.data, c.value, `${c.label}: unexpected req.data`);
        assert.equal(rec.dataIsNull, c.value === null, `${c.label}: dataIsNull mismatch`);
        assert.equal(rec.dataType, typeof c.value, `${c.label}: typeof req.data mismatch`);
      }

      const emptyCtRec = recs[jsonCases.length]!;
      assert.equal(emptyCtRec.id, emptyWithCtId);
      assert.equal(emptyCtRec.data, null, "empty body with content-type must produce req.data === null");
      assert.equal(emptyCtRec.dataIsNull, true);

      const emptyNoCtRec = recs[jsonCases.length + 1]!;
      assert.equal(emptyNoCtRec.id, emptyNoCtId);
      assert.equal(emptyNoCtRec.data, null, "empty body without content-type must produce req.data === null");
      assert.equal(emptyNoCtRec.dataIsNull, true);

      // CommonJS module with multi-script text.
      const cjsQueue = `cjs_q_${randHex()}`;
      const cjsId = `cjs-${randHex()}`;
      const cjsData = { greeting: `こんにちは ${randHex()}`, items: [1, 2, 3] };
      const rCjsRes = await rCjs.postJson(taskHeaders(cjsQueue, cjsId, evTime), cjsData);
      assert.ok(rCjsRes.status >= 200 && rCjsRes.status < 300, `cjs: got ${rCjsRes.status}: ${rCjsRes.text}`);
      const cjsRecs = readRecords(cjsOut) as Array<{ id: string; data: unknown; queueName: string }>;
      assert.deepEqual(cjsRecs, [{ id: cjsId, data: cjsData, queueName: cjsQueue }]);
    } finally {
      await rEsm?.stop();
      await rCjs?.stop();
      app.cleanup();
    }
  });

test("task queue functions: maps queueName, id, scheduledTime, retryCount, and Cloud Tasks headers with and without delivery attempt", async () => {
    const app = makeAppDir("meta");
    const outFile = path.join(app.dir, "meta.jsonl");
    const modPath = path.join(app.dir, "index.mjs");

    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const inspect = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({
    queueName: req.queueName,
    id: req.id,
    scheduledTime: req.scheduledTime,
    retryCount: req.retryCount,
    retryCountType: typeof req.retryCount,
    hasAuth: req.auth !== undefined,
    headers: {
      "x-cloudtasks-queuename": req.headers?.["x-cloudtasks-queuename"],
      "x-cloudtasks-taskname": req.headers?.["x-cloudtasks-taskname"],
      "x-cloudtasks-taskretrycount": req.headers?.["x-cloudtasks-taskretrycount"],
      "x-cloudtasks-tasketa": req.headers?.["x-cloudtasks-tasketa"],
    },
  }) + "\\n");
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(modPath, "inspect");

      const cases: Array<{
        label: string;
        queue: string;
        id: string;
        time: string;
        extraHeaders: Record<string, string>;
        wantRetry: number;
      }> = [
        {
          label: "without Flyerbase-Delivery-Attempt",
          queue: `q-${randHex()}`,
          id: `task-${randHex(6)}`,
          time: randomIsoTime(2),
          extraHeaders: {},
          wantRetry: 0,
        },
        {
          label: "first attempt (1)",
          queue: `resize-${randHex()}`,
          id: `task-${randHex(6)}`,
          time: randomIsoTime(3),
          extraHeaders: { "Flyerbase-Delivery-Attempt": "1" },
          wantRetry: 0,
        },
        {
          label: "second attempt (2)",
          queue: `batch_jobs_${randHex()}`,
          id: `task-${randHex(6)}`,
          time: randomIsoTime(4),
          extraHeaders: { "Flyerbase-Delivery-Attempt": "2" },
          wantRetry: 1,
        },
        {
          label: "fifth attempt (5)",
          queue: `emails-${randHex()}`,
          id: `task-${randHex(6)}`,
          time: randomIsoTime(5),
          extraHeaders: { "Flyerbase-Delivery-Attempt": "5" },
          wantRetry: 4,
        },
        {
          label: "third attempt lowercase header with ce-authtype/ce-authid and Authorization",
          queue: `hooks-${randHex()}`,
          id: `task-${randHex(6)}`,
          time: randomIsoTime(6),
          extraHeaders: {
            "flyerbase-delivery-attempt": "3",
            "ce-authtype": "user",
            "ce-authid": `user-${randHex()}`,
            authorization: "Bearer eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLTEifQ.",
          },
          wantRetry: 2,
        },
      ];

      for (const c of cases) {
        const res = await runner.postJson(taskHeaders(c.queue, c.id, c.time, c.extraHeaders), { step: c.label });
        assert.ok(res.status >= 200 && res.status < 300, `${c.label}: expected 2xx, got ${res.status}: ${res.text}`);
      }

      type MetaRec = {
        queueName: string;
        id: string;
        scheduledTime: string;
        retryCount: number;
        retryCountType: string;
        hasAuth: boolean;
        headers: Record<string, string | undefined>;
      };
      const recs = readRecords(outFile) as MetaRec[];
      assert.equal(recs.length, cases.length);

      for (let i = 0; i < cases.length; i++) {
        const c = cases[i]!;
        const rec = recs[i]!;
        assert.equal(rec.queueName, c.queue, `${c.label}: req.queueName`);
        assert.equal(rec.id, c.id, `${c.label}: req.id`);
        assertScheduledTime(rec.scheduledTime, c.time, c.label);
        assert.equal(rec.retryCount, c.wantRetry, `${c.label}: req.retryCount`);
        assert.equal(rec.retryCountType, "number", `${c.label}: typeof req.retryCount`);
        assert.equal(rec.hasAuth, false, `${c.label}: nobody is signed in for a task, req.auth must be undefined`);
        assert.equal(rec.headers["x-cloudtasks-queuename"], c.queue, `${c.label}: x-cloudtasks-queuename`);
        assert.equal(rec.headers["x-cloudtasks-taskname"], c.id, `${c.label}: x-cloudtasks-taskname`);
        assert.equal(rec.headers["x-cloudtasks-taskretrycount"], String(c.wantRetry), `${c.label}: x-cloudtasks-taskretrycount`);
        assertTaskEta(rec.headers, c.time, c.label);
      }
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

test("task queue functions: runs onInit once before the first task including async initialization", async () => {
    const app = makeAppDir("oninit");
    const asyncOut = path.join(app.dir, "async-init.jsonl");
    const syncOut = path.join(app.dir, "sync-init.jsonl");
    const asyncMod = path.join(app.dir, "async-app.mjs");
    const syncMod = path.join(app.dir, "sync-app.mjs");
    const asyncToken = `tok-${randHex(6)}`;
    const syncToken = `sync-${randHex(6)}`;

    writeFileSync(
      asyncMod,
      `
import { appendFileSync } from "node:fs";
import { onInit } from "firebase-functions/v2/core";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

let initCount = 0;
let ready = false;
let secret = "";

onInit(async () => {
  initCount += 1;
  await new Promise((r) => setTimeout(r, 50));
  secret = ${JSON.stringify(asyncToken)};
  ready = true;
});

export const work = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(asyncOut)}, JSON.stringify({
    id: req.id,
    initCount,
    ready,
    secret,
  }) + "\\n");
  if (req.data && typeof req.data === "object" && req.data.fail === true) {
    throw new Error("intentional failure");
  }
});
`,
    );

    writeFileSync(
      syncMod,
      `
import { appendFileSync } from "node:fs";
import { onInit } from "firebase-functions/v2/core";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

let initCount = 0;
let tag = "";

onInit(() => {
  initCount += 1;
  tag = ${JSON.stringify(syncToken)};
});

export const workWithOpts = onTaskDispatched({ retryConfig: { maxAttempts: 2 } }, (req) => {
  appendFileSync(${JSON.stringify(syncOut)}, JSON.stringify({
    id: req.id,
    initCount,
    tag,
  }) + "\\n");
});
`,
    );

    let rAsync: RunningRunner | undefined;
    let rSync: RunningRunner | undefined;
    try {
      rAsync = await startRunner(asyncMod, "work");
      const queue = `initq-${randHex()}`;
      const evTime = randomIsoTime(7);

      // A wrong event first returns 400.
      const badRes = await rAsync.postJson(
        {
          "ce-specversion": "1.0",
          "ce-id": `doc-${randHex()}`,
          "ce-type": "dev.flyerbase.document.v1.created",
          "ce-source": "//data/demo/dev",
          "ce-subject": "documents/items/i1",
          "ce-time": evTime,
        },
        { new: { a: 1 } },
      );
      assert.equal(badRes.status, 400);

      // First valid task: async onInit must have completed before handler ran.
      const id1 = `t1-${randHex()}`;
      const r1 = await rAsync.postJson(taskHeaders(queue, id1, evTime), { n: 1 });
      assert.ok(r1.status >= 200 && r1.status < 300, `task 1: got ${r1.status}: ${r1.text}`);

      // Second task fails: onInit must still not re-run.
      const id2 = `t2-${randHex()}`;
      const r2 = await rAsync.postJson(taskHeaders(queue, id2, evTime), { fail: true });
      assert.equal(r2.status, 500, `task 2: expected 500, got ${r2.status}: ${r2.text}`);

      // Third task succeeds: onInit must still have run only once.
      const id3 = `t3-${randHex()}`;
      const r3 = await rAsync.postJson(taskHeaders(queue, id3, evTime), { n: 3 });
      assert.ok(r3.status >= 200 && r3.status < 300, `task 3: got ${r3.status}: ${r3.text}`);

      type AsyncInitRec = { id: string; initCount: number; ready: boolean; secret: string };
      const asyncRecs = readRecords(asyncOut) as AsyncInitRec[];
      assert.deepEqual(asyncRecs, [
        { id: id1, initCount: 1, ready: true, secret: asyncToken },
        { id: id2, initCount: 1, ready: true, secret: asyncToken },
        { id: id3, initCount: 1, ready: true, secret: asyncToken },
      ]);

      // Sync onInit with options-form onTaskDispatched.
      rSync = await startRunner(syncMod, "workWithOpts");
      const sid1 = `s1-${randHex()}`;
      const sid2 = `s2-${randHex()}`;
      const sr1 = await rSync.postJson(taskHeaders(queue, sid1, evTime), { n: 1 });
      const sr2 = await rSync.postJson(taskHeaders(queue, sid2, evTime), { n: 2 });
      assert.ok(sr1.status >= 200 && sr1.status < 300, `sync task 1: got ${sr1.status}: ${sr1.text}`);
      assert.ok(sr2.status >= 200 && sr2.status < 300, `sync task 2: got ${sr2.status}: ${sr2.text}`);

      const syncRecs = readRecords(syncOut) as Array<{ id: string; initCount: number; tag: string }>;
      assert.deepEqual(syncRecs, [
        { id: sid1, initCount: 1, tag: syncToken },
        { id: sid2, initCount: 1, tag: syncToken },
      ]);
    } finally {
      await rAsync?.stop();
      await rSync?.stop();
      app.cleanup();
    }
  });

test("task queue functions: waits for async handler before 2xx and returns 500 on throw, rejection, or HttpsError", async () => {
    const app = makeAppDir("errors");
    const doneFile = path.join(app.dir, "done.txt");
    const modPath = path.join(app.dir, "index.mjs");

    writeFileSync(
      modPath,
      `
import { writeFileSync } from "node:fs";
import { HttpsError } from "firebase-functions/v2/https";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const worker = onTaskDispatched((req) => {
  const action = req.data?.action;
  if (action === "sync-throw") {
    throw new Error("sync boom");
  }
  if (action === "https-invalid-argument") {
    throw new HttpsError("invalid-argument", "bad task payload");
  }
  if (action === "https-not-found") {
    throw new HttpsError("not-found", "missing record");
  }
  if (action === "https-failed-precondition") {
    throw new HttpsError("failed-precondition", "not ready yet");
  }
  if (action === "async-reject") {
    return new Promise((_, reject) => setTimeout(() => reject(new Error("async boom")), 20));
  }
  if (action === "async-https-permission-denied") {
    return new Promise((_, reject) => setTimeout(() => reject(new HttpsError("permission-denied", "no access")), 20));
  }
  if (action === "slow-ok") {
    return new Promise((resolve) => {
      setTimeout(() => {
        writeFileSync(${JSON.stringify(doneFile)}, req.id);
        resolve();
      }, 120);
    });
  }
  return undefined;
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(modPath, "worker");
      const queue = `errq-${randHex()}`;
      const evTime = randomIsoTime(8);

      const errorActions = [
        "sync-throw",
        "async-reject",
        "https-invalid-argument",
        "https-not-found",
        "https-failed-precondition",
        "async-https-permission-denied",
      ];
      for (const action of errorActions) {
        const res = await runner.postJson(taskHeaders(queue, `e-${randHex()}`, evTime), { action });
        assert.equal(res.status, 500, `${action}: expected 500 so task is retried, got ${res.status} (${res.text})`);
      }

      // Async handler: 2xx must only arrive after the promise settles.
      const okId = `ok-${randHex()}`;
      const t0 = Date.now();
      const rSlow = await runner.postJson(taskHeaders(queue, okId, evTime), { action: "slow-ok" });
      const elapsed = Date.now() - t0;
      assert.ok(rSlow.status >= 200 && rSlow.status < 300, `slow-ok: expected 2xx, got ${rSlow.status}: ${rSlow.text}`);
      assert.ok(elapsed >= 100, `slow-ok: returned in ${elapsed}ms before async handler finished`);
      assert.equal(readFileSync(doneFile, "utf8"), okId, "handler must finish before 2xx response");

      // Server stays healthy after errors.
      const rAfter = await runner.postJson(taskHeaders(queue, `after-${randHex()}`, evTime), { action: "noop" });
      assert.ok(rAfter.status >= 200 && rAfter.status < 300, `follow-up task: got ${rAfter.status}: ${rAfter.text}`);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

test("task queue functions: ignores retryConfig and rateLimits options and runs with or without options", async () => {
    const app = makeAppDir("options");
    const noOptOut = path.join(app.dir, "no-opt.jsonl");
    const withOptOut = path.join(app.dir, "with-opt.jsonl");
    const modPath = path.join(app.dir, "index.mjs");

    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const plainTask = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(noOptOut)}, JSON.stringify({ id: req.id, data: req.data }) + "\\n");
});

const barrierCount = 4;
let inFlight = 0;
let maxInFlight = 0;
let arrived = 0;
let barrierTimedOut = false;
const waiters = [];

export const limitedTask = onTaskDispatched(
  {
    retryConfig: {
      maxAttempts: 1,
      minBackoffSeconds: 60,
      maxBackoffSeconds: 120,
      maxDoublings: 1,
    },
    rateLimits: {
      maxConcurrentDispatches: 1,
      maxDispatchesPerSecond: 1,
    },
  },
  async (req) => {
    if (req.data && typeof req.data === "object" && req.data.mode === "barrier") {
      inFlight += 1;
      if (inFlight > maxInFlight) maxInFlight = inFlight;
      arrived += 1;
      if (arrived >= barrierCount) {
        while (waiters.length > 0) {
          const wake = waiters.pop();
          wake();
        }
      } else if (!barrierTimedOut) {
        await new Promise((resolve) => {
          const timer = setTimeout(() => {
            barrierTimedOut = true;
            while (waiters.length > 0) {
              const wake = waiters.pop();
              wake();
            }
            resolve();
          }, 1800);
          waiters.push(() => {
            clearTimeout(timer);
            resolve();
          });
        });
      }
      const peak = maxInFlight;
      const overlapped = !barrierTimedOut && peak >= barrierCount;
      inFlight -= 1;
      appendFileSync(
        ${JSON.stringify(withOptOut)},
        JSON.stringify({
          id: req.id,
          retryCount: req.retryCount,
          data: req.data,
          maxInFlight: peak,
          overlapped,
        }) + "\\n",
      );
      return;
    }
    appendFileSync(
      ${JSON.stringify(withOptOut)},
      JSON.stringify({ id: req.id, retryCount: req.retryCount, data: req.data }) + "\\n",
    );
  },
);
`,
    );

    let rPlain: RunningRunner | undefined;
    let rLimited: RunningRunner | undefined;
    try {
      rPlain = await startRunner(modPath, "plainTask");
      rLimited = await startRunner(modPath, "limitedTask");

      const queue = `optq-${randHex()}`;
      const evTime = randomIsoTime(9);

      // Without options.
      const plainId = `p-${randHex()}`;
      const plainPayload = { k: randHex() };
      const r1 = await rPlain.postJson(taskHeaders(queue, plainId, evTime), plainPayload);
      assert.ok(r1.status >= 200 && r1.status < 300, `plainTask: got ${r1.status}: ${r1.text}`);
      assert.deepEqual(readRecords(noOptOut), [{ id: plainId, data: plainPayload }]);

      // With retryConfig.maxAttempts: 1, delivery attempt 4 (retryCount 3) must still run and return 2xx.
      const highRetryId = `r-${randHex()}`;
      const rRetry = await rLimited.postJson(
        taskHeaders(queue, highRetryId, evTime, { "Flyerbase-Delivery-Attempt": "4" }),
        { mode: "retry", n: 99 },
      );
      assert.ok(rRetry.status >= 200 && rRetry.status < 300, `retry beyond maxAttempts: got ${rRetry.status}: ${rRetry.text}`);

      // With rateLimits (1 concurrent / 1 per second), 4 concurrent tasks must all overlap in flight without throttling or 429.
      const burstIds = Array.from({ length: 4 }, (_, i) => `b-${i}-${randHex()}`);
      const rLim = rLimited;
      const burstResults = await Promise.all(
        burstIds.map((id, i) =>
          rLim.postJson(taskHeaders(queue, id, evTime, { "Flyerbase-Delivery-Attempt": "1" }), { mode: "barrier", i }),
        ),
      );
      for (const r of burstResults) {
        assert.ok(r.status >= 200 && r.status < 300, `burst task: expected 2xx, got ${r.status}: ${r.text}`);
      }

      type LimitedRec = {
        id: string;
        retryCount: number;
        data: unknown;
        maxInFlight?: number;
        overlapped?: boolean;
      };
      const limitedRecs = readRecords(withOptOut) as LimitedRec[];
      const retryRec = limitedRecs.find((r) => r.id === highRetryId);
      assert.ok(retryRec, "expected high-retry task to run");
      assert.equal(retryRec.retryCount, 3);
      for (const id of burstIds) {
        const rec = limitedRecs.find((r) => r.id === id);
        assert.ok(rec, `expected burst task ${id} to run`);
        assert.equal(
          rec.overlapped,
          true,
          `rateLimits in function options must be ignored so concurrent tasks overlap (task=${id}, maxInFlight=${rec.maxInFlight})`,
        );
        assert.ok(
          (rec.maxInFlight ?? 0) >= 4,
          `expected all 4 burst tasks in flight together, got maxInFlight=${rec.maxInFlight}`,
        );
      }
    } finally {
      await rPlain?.stop();
      await rLimited?.stop();
      app.cleanup();
    }
  });

test("task queue functions: returns 400 with explanation without calling the function for wrong or malformed events", async () => {
    const app = makeAppDir("bad");
    const callsFile = path.join(app.dir, "calls.jsonl");
    const modPath = path.join(app.dir, "index.mjs");

    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const handle = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(callsFile)}, JSON.stringify({ id: req.id }) + "\\n");
});
`,
    );

    let runner: RunningRunner | undefined;
    try {
      runner = await startRunner(modPath, "handle");
      const evTime = randomIsoTime(10);

      const badCases: Array<[string, Record<string, string>, string]> = [
        [
          "document event",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.document.v1.created",
            "ce-source": "//data/demo/dev",
            "ce-subject": "documents/orders/o1",
            "ce-time": evTime,
          },
          JSON.stringify({ new: { ok: true } }),
        ],
        [
          "storage event",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.object.v1.finalized",
            "ce-source": "//storage/demo/dev",
            "ce-subject": "buckets/uploads/objects/a.png",
            "ce-time": evTime,
          },
          JSON.stringify({ bucket: "uploads", name: "a.png", size: 1 }),
        ],
        [
          "schedule event",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.schedule.v1.fired",
            "ce-source": "//scheduler/demo/dev",
            "ce-subject": "schedules/nightly",
            "ce-time": evTime,
          },
          "{}",
        ],
        [
          "unknown task event type",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.task.v1.other",
            "ce-source": "//tasks/demo/dev",
            "ce-subject": "tasks/thumbnails",
            "ce-time": evTime,
          },
          "{}",
        ],
        [
          "dry run task event",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-flyerbasedryrun": "true" }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "non-task subject",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-subject": "documents/orders/o1" }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "empty queue name in subject",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-subject": "tasks/" }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "task subject with extra path segment",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-subject": `tasks/thumbnails/extra-${randHex()}` }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "task subject with trailing slash",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-subject": "tasks/thumbnails/" }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-source",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.task.v1.dispatched",
            "ce-subject": "tasks/thumbnails",
            "ce-time": evTime,
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-specversion",
          {
            "content-type": "application/json",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.task.v1.dispatched",
            "ce-source": "//tasks/demo/dev",
            "ce-subject": "tasks/thumbnails",
            "ce-time": evTime,
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "wrong ce-specversion",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime, { "ce-specversion": "2.0" }),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-type",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-source": "//tasks/demo/dev",
            "ce-subject": "tasks/thumbnails",
            "ce-time": evTime,
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-subject",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.task.v1.dispatched",
            "ce-source": "//tasks/demo/dev",
            "ce-time": evTime,
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-id",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-type": "dev.flyerbase.task.v1.dispatched",
            "ce-source": "//tasks/demo/dev",
            "ce-subject": "tasks/thumbnails",
            "ce-time": evTime,
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "missing ce-time",
          {
            "content-type": "application/json",
            "ce-specversion": "1.0",
            "ce-id": `e-${randHex()}`,
            "ce-type": "dev.flyerbase.task.v1.dispatched",
            "ce-source": "//tasks/demo/dev",
            "ce-subject": "tasks/thumbnails",
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "invalid ce-time",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, "not-a-timestamp"),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "ce-time on a day that is not there",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, "2026-02-30T12:00:00Z"),
          },
          JSON.stringify({ ok: true }),
        ],
        [
          "malformed JSON body",
          {
            "content-type": "application/json",
            ...taskHeaders("thumbnails", `e-${randHex()}`, evTime),
          },
          "{not-json",
        ],
      ];

      for (const [label, hdrs, rawBody] of badCases) {
        const res = await runner.postRaw(hdrs, rawBody);
        assert.equal(res.status, 400, `${label}: expected 400, got ${res.status} (${res.text})`);
        assert.ok(res.text.trim().length > 0, `${label}: expected 400 body explaining why`);
      }

      assert.deepEqual(readRecords(callsFile), [], "function must not be called on 400 events");

      // A valid task afterwards still runs normally.
      const goodId = `good-${randHex()}`;
      const rGood = await runner.postJson(taskHeaders("thumbnails", goodId, evTime), { ok: true });
      assert.ok(rGood.status >= 200 && rGood.status < 300, `valid follow-up task: got ${rGood.status}: ${rGood.text}`);
      assert.deepEqual(readRecords(callsFile), [{ id: goodId }]);
    } finally {
      await runner?.stop();
      app.cleanup();
    }
  });

test("task queue functions: keeps document, storage, schedule, onCall, and onRequest behavior unchanged", async () => {
    const app = makeAppDir("existing");
    const outFile = path.join(app.dir, "out.jsonl");
    const modPath = path.join(app.dir, "index.mjs");

    writeFileSync(
      modPath,
      `
import { appendFileSync } from "node:fs";
import { onDocumentCreated } from "firebase-functions/v2/firestore";
import { onObjectFinalized } from "firebase-functions/v2/storage";
import { onSchedule } from "firebase-functions/v2/scheduler";
import { onCall, onRequest } from "firebase-functions/v2/https";
import { onTaskDispatched } from "firebase-functions/v2/tasks";

export const onDoc = onDocumentCreated("items/{id}", (e) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "doc", id: e.params.id }) + "\\n");
});
export const onFile = onObjectFinalized((e) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "storage", name: e.data.name }) + "\\n");
});
export const onTick = onSchedule("every 5 minutes", () => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "schedule" }) + "\\n");
});
export const onEcho = onCall((req) => ({ echoed: req.data }));
export const onHttp = onRequest((_req, res) => res.send("hi"));
export const onTask = onTaskDispatched((req) => {
  appendFileSync(${JSON.stringify(outFile)}, JSON.stringify({ kind: "task", id: req.id, data: req.data }) + "\\n");
});
`,
    );

    let rDoc: RunningRunner | undefined;
    let rFile: RunningRunner | undefined;
    let rSched: RunningRunner | undefined;
    let rCall: RunningRunner | undefined;
    let rTask: RunningRunner | undefined;
    try {
      const evTime = randomIsoTime(11);

      // 1. onRequest still exits non-zero at startup.
      const httpRes = await runUntilExit([modPath, "onHttp"]);
      assert.notEqual(httpRes.code, 0, "onRequest must still be refused at startup");

      // 2. onDocumentCreated still runs on valid events and rejects non-object JSON bodies with 400.
      rDoc = await startRunner(modPath, "onDoc");
      const docId = `d-${randHex()}`;
      const docHdrs = {
        "ce-specversion": "1.0",
        "ce-id": `e-${randHex()}`,
        "ce-type": "dev.flyerbase.document.v1.created",
        "ce-source": "//data/demo/dev",
        "ce-subject": `documents/items/${docId}`,
        "ce-time": evTime,
      };
      for (const badPayload of [null, [1, 2], "text"]) {
        const badDoc = await rDoc.postJson(docHdrs, badPayload);
        assert.equal(badDoc.status, 400, `onDoc non-object body ${JSON.stringify(badPayload)}: expected 400, got ${badDoc.status}`);
      }
      const dRes = await rDoc.postJson(docHdrs, { new: { ok: true } });
      assert.ok(dRes.status >= 200 && dRes.status < 300, `onDoc: got ${dRes.status}: ${dRes.text}`);

      // 3. onObjectFinalized still runs on valid events and rejects non-object JSON bodies with 400.
      rFile = await startRunner(modPath, "onFile");
      const objName = `pics/${randHex()}.png`;
      const fileHdrs = {
        "ce-specversion": "1.0",
        "ce-id": `e-${randHex()}`,
        "ce-type": "dev.flyerbase.object.v1.finalized",
        "ce-source": "//storage/demo/dev",
        "ce-subject": `buckets/uploads/objects/${objName}`,
        "ce-time": evTime,
      };
      const badFile = await rFile.postJson(fileHdrs, [1, 2]);
      assert.equal(badFile.status, 400, `onFile non-object body: expected 400, got ${badFile.status}`);
      const fRes = await rFile.postJson(fileHdrs, {
        bucket: "uploads",
        name: objName,
        size: 12,
        contentType: "image/png",
        generation: `g-${randHex()}`,
      });
      assert.ok(fRes.status >= 200 && fRes.status < 300, `onFile: got ${fRes.status}: ${fRes.text}`);

      // 4. onSchedule still runs.
      rSched = await startRunner(modPath, "onTick");
      const sRes = await rSched.postJson(
        {
          "ce-specversion": "1.0",
          "ce-id": `e-${randHex()}`,
          "ce-type": "dev.flyerbase.schedule.v1.fired",
          "ce-source": "//scheduler/demo/dev",
          "ce-subject": "schedules/onTick",
          "ce-time": evTime,
        },
        {},
      );
      assert.ok(sRes.status >= 200 && sRes.status < 300, `onTick: got ${sRes.status}: ${sRes.text}`);

      // 5. onCall still runs.
      rCall = await startRunner(modPath, "onEcho", {
        FLYERBASE_ISSUER: "https://auth.example.test",
        FLYERBASE_AUDIENCE: "fb-test",
      });
      const callVal = `v-${randHex()}`;
      const cRes = await rCall.postJson({}, { data: { val: callVal } });
      assert.equal(cRes.status, 200, `onEcho: got ${cRes.status}: ${cRes.text}`);
      assert.deepEqual(JSON.parse(cRes.text), { result: { echoed: { val: callVal } } });

      // 6. onTaskDispatched in the same app runs on task.v1.dispatched.
      rTask = await startRunner(modPath, "onTask");
      const taskId = `tk-${randHex()}`;
      const taskVal = `tv-${randHex()}`;
      const tRes = await rTask.postJson(taskHeaders("work", taskId, evTime), { v: taskVal });
      assert.ok(tRes.status >= 200 && tRes.status < 300, `onTask: got ${tRes.status}: ${tRes.text}`);

      const recs = readRecords(outFile);
      assert.deepEqual(recs, [
        { kind: "doc", id: docId },
        { kind: "storage", name: objName },
        { kind: "schedule" },
        { kind: "task", id: taskId, data: { v: taskVal } },
      ]);
    } finally {
      await rDoc?.stop();
      await rFile?.stop();
      await rSched?.stop();
      await rCall?.stop();
      await rTask?.stop();
      app.cleanup();
    }
  });

test("task queue functions: documents task triggers, Function YAML with rate and retries, db.enqueue, request fields, and req.auth", () => {
    const readme = readFileSync(path.join(bridgeDir, "README.md"), "utf8");
    const sections = readme.split(/^(?=##+ )/m);
    const taskDocs = sections
      .filter((s) => s.includes("onTaskDispatched") && !/^###\s+Call it from your app\b/i.test(s))
      .join("\n\n");

    assert.ok(taskDocs.includes("onTaskDispatched"), "README must document onTaskDispatched");
    assert.ok(taskDocs.includes("task.v1.dispatched"), "README must mention task.v1.dispatched");

    const yamlBlocks = taskDocs.match(/```ya?ml\b[\s\S]*?```/g) ?? [];
    const taskYaml = yamlBlocks.find(
      (block) =>
        /\bkind:\s*Function\b/.test(block) &&
        /trigger:\s*(?:\n\s*|\{\s*)task:/.test(block) &&
        /\bdelivery:/.test(block) &&
        /\brateLimit:/.test(block) &&
        /\bmaxDeliver:/.test(block),
    );
    assert.ok(
      taskYaml,
      "README must show a Function YAML example with trigger.task, a delivery rateLimit, and maxDeliver tries",
    );

    assert.match(taskDocs, /\breq(?:uest)?\.data\b/, "README must document req.data");
    assert.match(taskDocs, /\breq(?:uest)?\.queueName\b/, "README must document req.queueName");
    assert.match(taskDocs, /\breq(?:uest)?\.id\b/, "README must document req.id");
    assert.match(taskDocs, /\breq(?:uest)?\.scheduledTime\b/, "README must document req.scheduledTime");
    assert.match(taskDocs, /\breq(?:uest)?\.retryCount\b/, "README must document req.retryCount");
    assert.match(taskDocs, /\breq(?:uest)?\.headers\b/, "README must document req.headers");
    assert.match(taskDocs, /x-cloudtasks-/i, "README must document Cloud Tasks header names in req.headers");

    assert.ok(taskDocs.includes("retryConfig"), "README must mention that retryConfig in function options does nothing");
    assert.ok(taskDocs.includes("rateLimits"), "README must mention that rateLimits in function options does nothing");
    assert.ok(taskDocs.includes("db.enqueue"), "README must show how an app adds a task with db.enqueue");
    assert.ok(taskDocs.includes("taskQueue"), "README must relate db.enqueue to getFunctions().taskQueue()");
    assert.match(taskDocs, /\breq(?:uest)?\.auth\b/, "README must note that a task function must not go by req.auth");
    assert.match(
      taskDocs,
      /signed in|not signed in|no\s+(?:caller|user|auth)|anonymous|unauthenticated/i,
      "README must explain that nobody is signed in for a task",
    );
  });
