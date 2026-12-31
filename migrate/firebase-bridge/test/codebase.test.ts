// What a Firebase codebase becomes: test/codebase and its functions.yaml, which
// TestDeployOfAFirebaseCodebase in cmd/flyerbase deploys.

import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { cpSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { codebase, functionName, timetable } from "../src/codebase.js";

const kit = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const golden = path.join(kit, "test/codebase/functions.yaml");
const image = `ghcr.io/acme/functions@sha256:${"0".repeat(64)}`;

let dir: string;
before(() => {
  dir = mkdtempSync(path.join(tmpdir(), "fb-codebase-"));
  cpSync(path.join(kit, "test/codebase"), dir, { recursive: true });
  renameSync(path.join(dir, "env"), path.join(dir, ".env"));
  writeFileSync(path.join(dir, ".env.prod"), "MIN_INSTANCES=2\n");
  symlinkSync(path.join(kit, "node_modules"), path.join(dir, "node_modules"), "dir");
});
after(() => rmSync(dir, { recursive: true, force: true }));

function env(): NodeJS.ProcessEnv {
  const e = { ...process.env, PORT: "0" };
  for (const k of ["FIREBASE_CONFIG", "GCLOUD_PROJECT", "GOOGLE_CLOUD_PROJECT", "FLYERBASE_PROJECT", "MIN_INSTANCES"]) delete (e as NodeJS.ProcessEnv)[k];
  return e;
}

function generate(...args: string[]) {
  return spawnSync(process.execPath, [path.join(kit, "dist/src/codebase-main.js"), dir, "--image", image, "--codebase", "shop", ...args], { encoding: "utf8", env: env() });
}

describe("a codebase as Functions", () => {
  test("every function with its trigger and options, and what has no counterpart is said", () => {
    const r = generate("--environment", "prod", "--bucket", "acme.appspot.com=uploads");
    assert.equal(r.status, 0, r.stderr);
    if (process.env.UPDATE_GOLDEN) writeFileSync(golden, r.stdout);
    assert.equal(r.stdout, readFileSync(golden, "utf8"));
    const notes = r.stderr.split("\n").filter((l) => l.startsWith("note: "));
    assert.equal(notes.length, 5, r.stderr);
    assert.match(notes.join("\n"), /admin\.audit\.onAny, admin\.cleanUp, .*, webhook: region: \["europe-west1"\] has no counterpart/);
    assert.match(notes.join("\n"), /insideOnly: invoker/);
    assert.match(notes.join("\n"), /onGone: vpcConnector/);
    assert.match(notes.join("\n"), /onOrder: labels/);
    assert.match(notes.join("\n"), /onOrder: runs as the Kubernetes ServiceAccount orders/);
  });

  test("another environment has its own values, and can do without a function", () => {
    const r = generate("--leave-out", "admin.cleanUp");
    assert.equal(r.status, 0, r.stderr);
    assert.doesNotMatch(r.stdout, /admin-clean-up/);
    assert.match(r.stdout, /name: "MIN_INSTANCES"\n +value: "0"/);
    assert.match(r.stdout, /minScale: 0/);
    const wrong = generate("--leave-out", "cleanUp");
    assert.equal(wrong.status, 1);
    assert.match(wrong.stderr, /refused: cleanUp is to be left out, but the code exports no such function/);
  });

  test("nothing is written if one export can't run", async () => {
    const { onMessagePublished } = await import("firebase-functions/v2/pubsub");
    const { onObjectFinalized } = await import("firebase-functions/v2/storage");
    process.env.FIREBASE_CONFIG ??= "{}";
    const out = codebase({ hears: onMessagePublished("news", () => {}), helper: () => 1, text: "x" }, { image, app: "/app", codebase: "shop" });
    assert.equal(out.functions.length, 0);
    assert.equal(out.refused.length, 1);
    assert.match(out.refused[0], /^hears: .*messagePublished/);
    const noBucket = codebase({ f: onObjectFinalized({ bucket: "no-default-bucket" }, () => {}) }, { image, app: "/app", codebase: "shop" });
    assert.match(noBucket.refused[0], /names no bucket/);
  });

  test("names", async () => {
    for (const [from, to] of Object.entries({
      placeOrder: "place-order", HTMLToPdf: "html-to-pdf", "admin.cleanUp": "admin-clean-up", old_name: "old-name", v2Sync: "v2-sync", $x: "x", sendSMS: "send-sms",
    })) assert.equal(functionName(from), to);
    const { onCall } = await import("firebase-functions/v2/https");
    const f = onCall(() => 1);
    const out = codebase({ placeOrder: f, place_order: f, ["x".repeat(64)]: f, _1: f }, { image, app: "/app", codebase: "shop" });
    assert.deepEqual(out.functions.map((x) => x.metadata.name), ["place-order"]);
    assert.equal(out.refused.length, 3);
    assert.match(out.refused.join("\n"), /place_order and placeOrder would both be the Function place-order|placeOrder and place_order would both be the Function place-order/);
  });

  test("timetables", () => {
    for (const [from, to] of Object.entries({
      "*/5 * * * *": { cron: "0 */5 * * * *" }, "0 9 * * 7": { cron: "0 0 9 * * 0" }, "0 9 * * 5-7": { cron: "0 0 9 * * 5-6,0" }, "0 9 * * 0-7": { cron: "0 0 9 * * *" },
      "every 5 minutes": { every: "5m" }, "every 1 hours": { every: "1h" }, "every minute": { every: "1m" },
      "every day 09:05": { cron: "0 5 9 * * *" }, "every monday 00:00": { cron: "0 0 0 * * 1" }, "every mon,wed 18:30": { cron: "0 30 18 * * 1,3" },
    })) assert.deepEqual(timetable(from), to, from);
    for (const no of ["1st monday of month 09:00", "every 0 minutes", "every day 25:00", "every 5 minutes from 10:00 to 14:00", "every 2 days", "@daily"]) assert.throws(() => timetable(no), /can't be read/, no);
  });
});

async function serve(name: string): Promise<{ url: string; stop: () => Promise<number | null>; log: () => string }> {
  const child = spawn(process.execPath, [path.join(kit, "dist/src/run-request-main.js"), dir, name], { env: env() });
  let log = "";
  const port = await new Promise<string>((resolve, reject) => {
    const read = (b: Buffer) => {
      log += b.toString();
      const m = /listens on port (\d+)/.exec(log);
      if (m) resolve(m[1]);
    };
    child.stdout.on("data", read);
    child.stderr.on("data", read);
    child.once("exit", () => reject(new Error(log)));
  });
  return {
    url: `http://127.0.0.1:${port}`, log: () => log,
    stop: () => new Promise((resolve) => { child.once("exit", resolve); child.kill("SIGTERM"); }),
  };
}

describe("an onRequest function", () => {
  test("gets requests as on Cloud Functions", async () => {
    const f = await serve("webhook");
    try {
      const post = async (type: string, body: string | Uint8Array<ArrayBuffer>, at = "/a/b?x=1") => {
        const r = await fetch(f.url + at, { method: "POST", headers: { "content-type": type, "x-forwarded-for": "203.0.113.9" }, body });
        return { status: r.status, text: await r.text() };
      };
      const json = '{ "n": 1 }'; // a signature is over these bytes, blanks and all
      const got = await post("application/json", json);
      assert.equal(got.status, 201);
      assert.deepEqual(JSON.parse(got.text), { path: "/a/b", query: { x: "1" }, body: { n: 1 }, raw: Buffer.from(json).toString("hex"), ip: "203.0.113.9" });
      assert.deepEqual(JSON.parse((await post("application/x-www-form-urlencoded", "a=1&b=2")).text).body, { a: "1", b: "2" });
      assert.equal(JSON.parse((await post("text/plain", "hello")).text).body, "hello");
      assert.equal(JSON.parse((await post("image/png", new Uint8Array([1, 2, 255]))).text).body, "0102ff");
      assert.deepEqual(await post("application/json", "{"), { status: 400, text: "Bad Request" });
      // The caller learns nothing of the fault; the log has it. The next request is served.
      assert.deepEqual(await post("text/plain", "x", "/fails"), { status: 500, text: "Internal Server Error" });
      assert.match(f.log(), /a fault of the function/);
      assert.equal((await fetch(f.url)).status, 201);
    } finally {
      assert.equal(await f.stop(), 0);
    }
  });

  test("another kind of function is refused", async () => {
    await assert.rejects(serve("placeOrder"), /placeOrder isn't made with onRequest/);
    await assert.rejects(serve("nothing"), /exports no Firebase function nothing/);
  });

  test("a function in a group runs under its dotted name", async () => {
    const child = spawn(process.execPath, [path.join(kit, "dist/src/run-function-main.js"), dir, "admin.cleanUp"], { env: env() });
    let log = "";
    await new Promise<void>((resolve) => {
      child.once("exit", () => resolve());
      for (const s of [child.stdout, child.stderr]) s.on("data", (b: Buffer) => { log += b.toString(); if (/listen/.test(log)) resolve(); });
    });
    child.kill("SIGKILL");
    assert.match(log, /listen/);
  });
});
