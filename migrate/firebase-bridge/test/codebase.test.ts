// What a Firebase codebase becomes: test/codebase and its functions.yaml, which
// TestDeployOfAFirebaseCodebase in cmd/flyerbase deploys.

import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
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
    assert.equal(notes.length, 6, r.stderr);
    assert.match(notes.join("\n"), /admin\.audit\.onAny, admin\.cleanUp, .*, webhook: region: \["europe-west1"\] has no counterpart/);
    assert.match(notes.join("\n"), /insideOnly: invoker/);
    assert.match(notes.join("\n"), /onGone: vpcConnector/);
    assert.match(notes.join("\n"), /onOrder: labels/);
    assert.match(notes.join("\n"), /onOrder: runs as the Kubernetes ServiceAccount orders/);
  });

  test("another environment has its own values, and can do without a function", () => {
    const r = generate("--leave-out", "admin.cleanUp", "--bucket", "acme.appspot.com=uploads");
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
    const { beforeEmailSent } = await import("firebase-functions/v2/identity");
    const { onObjectFinalized } = await import("firebase-functions/v2/storage");
    process.env.FIREBASE_CONFIG ??= "{}";
    const out = codebase({ vets: beforeEmailSent(() => {}), helper: () => 1, text: "x" }, { image, app: "/app", codebase: "shop" });
    assert.equal(out.functions.length, 0);
    assert.equal(out.refused.length, 1);
    assert.match(out.refused[0], /^vets: vets blocks at beforeSendEmail, which is not supported/);
    const badTopic = codebase({ hears: onMessagePublished("projects/p/topics/news", () => {}) }, { image, app: "/app", codebase: "shop" });
    assert.match(badTopic.refused[0], /^hears: the topic "projects\/p\/topics\/news": a topic's name has/);
    const noBucket = codebase({ f: onObjectFinalized({ bucket: "no-default-bucket" }, () => {}) }, { image, app: "/app", codebase: "shop" });
    assert.match(noBucket.refused[0], /names no bucket/);
    for (const bucket of ["acme.firebasestorage.app", "my_bucket"]) {
      const wrong = codebase({ f: onObjectFinalized({ bucket }, () => {}) }, { image, app: "/app", codebase: "shop" });
      assert.match(wrong.refused[0], new RegExp(`^f: the bucket ${bucket}: .* --bucket ${bucket}=NAME$`));
    }
  });

  test("names", async () => {
    for (const [from, to] of Object.entries({
      placeOrder: "place-order", HTMLToPdf: "html-to-pdf", "admin.cleanUp": "admin-clean-up", old_name: "old-name", v2Sync: "v2-sync", $x: "x", sendSMS: "send-sms",
    })) assert.equal(functionName(from), to);
    // A site's rewrites turn the same names into the same resources.
    const shared = JSON.parse(readFileSync(path.join(kit, "../../internal/hosting/testdata/function-names.json"), "utf8")) as Record<string, string>;
    assert.ok(Object.keys(shared).length > 0);
    for (const [from, to] of Object.entries(shared)) assert.equal(functionName(from), to);
    const { onCall } = await import("firebase-functions/v2/https");
    const f = onCall(() => 1);
    const out = codebase({ placeOrder: f, place_order: f, ["x".repeat(64)]: f, _1: f, pay$now: f }, { image, app: "/app", codebase: "shop" });
    assert.deepEqual(out.functions.map((x) => x.metadata.name), ["place-order"]);
    assert.equal(out.refused.length, 4);
    assert.match(out.refused.join("\n"), /pay\$now: callers can't reach it as "pay\$now"/);
    assert.match(out.refused.join("\n"), /place_order and placeOrder would both be the Function place-order|placeOrder and place_order would both be the Function place-order/);
  });

  test("timetables", () => {
    for (const [from, to] of Object.entries({
      "*/5 * * * *": { cron: "0 */5 * * * *" }, "0 9 * * 7": { cron: "0 0 9 * * 0" }, "0 9 * * 5-7": { cron: "0 0 9 * * 5-6,0" }, "0 9 * * 0-7": { cron: "0 0 9 * * *" },
      "every 5 minutes": { every: "5m" }, "every 1 hours": { every: "1h" }, "every minute": { every: "1m" },
      "every day 09:05": { cron: "0 5 9 * * *" }, "every monday 00:00": { cron: "0 0 0 * * 1" }, "every mon,wed 18:30": { cron: "0 30 18 * * 1,3" },
      "1 of month 00:00": { cron: "0 0 0 1 * *" }, "1,8,15 of month 09:30": { cron: "0 30 9 1,8,15 * *" }, "1 of jan,april 00:00": { cron: "0 0 0 1 1,4 *" },
      "every monday of sep, oct 09:00": { cron: "0 0 9 * 9,10 1" }, "every day of month 09:00": { cron: "0 0 9 * * *" },
      "every 24 hours": { every: "24h" }, "every 2 hours synchronized": { cron: "0 0 */2 * * *" }, "every 24 hours synchronized": { cron: "0 0 0 * * *" },
      "every 15 minutes synchronized": { cron: "0 */15 * * * *" }, "every 1 minutes synchronized": { cron: "0 * * * * *" },
      "every 1 hours from 08:00 to 16:00": { cron: "0 0 8,9,10,11,12,13,14,15,16 * * *" }, "every 2 hours from 22:30 to 03:00": { cron: "0 30 0,2,22 * * *" },
      "every 5 minutes from 10:00 to 13:59": { cron: "0 */5 10,11,12,13 * * *" },
    })) assert.deepEqual(timetable(from), to, from);
    for (const no of [
      "1st monday of month 09:00", "every 0 minutes", "every day 25:00", "every 5 minutes from 10:00 to 14:00", "every 2 days", "@daily", "1 09:00", "32 of month 09:00", "0 of month 09:00",
      "1 of moon 09:00", "every 5 hours synchronized", "every 90 minutes from 10:00 to 11:30", "every 5 minutes from 10:00 to 24:00", "every 0 hours synchronized",
    ]) assert.throws(() => timetable(no), /can't be read/, no);
  });

  test("a task queue has its own tries and rate", async () => {
    const { onTaskDispatched } = await import("firebase-functions/v2/tasks");
    const o = { image, app: "/app", codebase: "shop" };
    const out = codebase({ plain: onTaskDispatched(() => {}), endless: onTaskDispatched({ retryConfig: { maxAttempts: -1 } }, () => {}) }, o);
    assert.deepEqual(out.functions[0].spec.trigger, { task: {} });
    assert.deepEqual(out.functions[0].spec.delivery, { maxDeliver: 3 });
    assert.match(out.refused.join("\n"), /^endless: retryConfig.maxAttempts: -1/);
  });
});

describe("a codebase that the cluster builds", () => {
  let repo: string;
  before(() => {
    repo = mkdtempSync(path.join(tmpdir(), "fb-repo-"));
    const put = (file: string, content: string) => {
      mkdirSync(path.dirname(path.join(repo, file)), { recursive: true });
      writeFileSync(path.join(repo, file), content);
    };
    const app = `const { onRequest } = require("firebase-functions/v2/https");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");
const { price } = require("../../shared/price.js");
exports.placeOrder = onRequest((_q, r) => void r.send(String(price(2))));
exports.onOrder = onDocumentCreated("orders/{id}", () => {});`;
    // One app with its own node_modules, and one of npm workspaces.
    for (const [root, scripts] of [["alone/apps/functions", { build: "tsc" }], ["spaces", {}]] as const) {
      put(`${root}/package.json`, JSON.stringify({ private: true, scripts }));
      put(`${root}/node_modules/@flyerbase/firebase-bridge/dist/src/run-function-main.js`, "");
      symlinkSync(path.join(kit, "node_modules/firebase-functions"), path.join(repo, root, "node_modules/firebase-functions"), "dir");
    }
    put("spaces/apps/functions/package.json", "{}");
    for (const r of ["alone", "spaces"]) {
      put(`${r}/apps/functions/index.js`, app);
      put(`${r}/shared/price.js`, "exports.price = (n) => n * 3;");
    }
  });
  after(() => rmSync(repo, { recursive: true, force: true }));

  const run = (app: string, ...args: string[]) =>
    spawnSync(process.execPath, [path.join(kit, "dist/src/codebase-main.js"), path.join(repo, app), "--codebase", "shop", ...args], { encoding: "utf8", env: env() });
  const git = ["--git", "https://github.com/acme/app", "--revision", "3f2c1e0"];

  test("one source for all, from the app's folder", () => {
    const r = run("alone/apps/functions", ...git, "--git-secret", "github", "--path", "apps/functions/", "--build-env", "BP_NODE_VERSION=22");
    assert.equal(r.status, 0, r.stderr);
    const source = `  source:
    git: "https://github.com/acme/app"
    revision: "3f2c1e0"
    gitSecretName: "github"
    path: "apps/functions"
    codebase: "shop"
    env:
      - name: "BP_NODE_RUN_SCRIPTS"
        value: "build"
      - name: "BP_NODE_VERSION"
        value: "22"
  command: ["/cnb/lifecycle/launcher"]
  args: ["node","node_modules/@flyerbase/firebase-bridge/dist/src/`;
    assert.equal(r.stdout.split(source).length, 3, r.stdout);
    assert.match(r.stdout, /run-request-main\.js","\.","placeOrder"\]/);
    assert.match(r.stdout, /run-function-main\.js","\.","onOrder"\]/);
    assert.doesNotMatch(r.stdout, /image:/);
  });

  test("from the root of the source, for what is outside the app's folder", () => {
    const alone = run("alone/apps/functions", "--archive", "https://acme.example/app.tar.gz", "--path", "apps/functions", "--whole-source");
    assert.equal(alone.status, 0, alone.stderr);
    assert.match(alone.stdout, /archive: "https:\/\/acme\.example\/app\.tar\.gz"\n +codebase: "shop"\n +env:\n +- name: "BP_NODE_PROJECT_PATH"\n +value: "apps\/functions"/);
    assert.match(alone.stdout, /args: \["node","apps\/functions\/node_modules\/@flyerbase\/firebase-bridge\/dist\/src\/run-request-main\.js","apps\/functions","placeOrder"\]/);
    const spaces = run("spaces/apps/functions", ...git, "--path", "apps/functions", "--whole-source");
    assert.equal(spaces.status, 0, spaces.stderr);
    assert.doesNotMatch(spaces.stdout, /BP_NODE/);
    assert.match(spaces.stdout, /args: \["node","node_modules\/@flyerbase\/firebase-bridge\/dist\/src\/run-request-main\.js","apps\/functions","placeOrder"\]/);
  });

  test("what can't be built is said before anything is written", () => {
    for (const [args, want] of [
      [["--git", "https://github.com/acme/app"], /needs --revision/],
      [["--archive", "https://x.example/a.tar.gz", "--revision", "a"], /are for --git/],
      [[...git, "--path", "../x"], /want a folder of the source/],
      [[...git, "--whole-source"], /--whole-source needs --path/],
      [[...git, "--build-env", "X"], /want NAME=VALUE/],
      [[...git, "--app", "/app"], /--app is for --image/],
      [[...git, "--image", image], /usage:/],
      [["--image", image, "--path", "x"], /are for --git and --archive/],
    ] as const) {
      const r = run("alone/apps/functions", ...args);
      assert.equal(r.status, 1, r.stdout);
      assert.equal(r.stdout, "");
      assert.match(r.stderr, want);
    }
    // The build of the app's folder alone doesn't have the workspace's node_modules.
    assert.match(run("spaces/apps/functions", ...git, "--path", "apps/functions").stderr, /install the kit in the app/);
  });
});

async function serve(name: string, at = dir): Promise<{ url: string; stop: () => Promise<number | null>; log: () => string }> {
  const child = spawn(process.execPath, [path.join(kit, "dist/src/run-request-main.js"), at, name], { env: env() });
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

describe("the parameters of a codebase", () => {
  let app: string;
  const code = `
const { defineBoolean, defineInt, defineList, defineSecret, defineString } = require("firebase-functions/params");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");
const { onRequest } = require("firebase-functions/v2/https");
const database = defineString("DB", { default: "orders-db" });
const least = defineInt("LEAST", { default: 2 });
const list = defineList("LIST", { default: ["a", "b"] });
const on = defineBoolean("ON", { default: true });
const label = defineString("LABEL", { default: database });
const empty = defineString("EMPTY", { default: "" });
const key = defineSecret("KEY");
exports.onOrder = onDocumentCreated({ document: "orders/{id}", database, minInstances: least, maxInstances: on.equals(true).thenElse(5, 9), secrets: [key] }, () => {});
exports.tell = onRequest((_req, res) => void res.json([database.value(), least.value(), list.value(), on.value(), label.value(), empty.value()]));
`;
  before(() => {
    app = mkdtempSync(path.join(tmpdir(), "fb-params-"));
    writeFileSync(path.join(app, "package.json"), '{ "name": "params", "main": "index.js" }');
    writeFileSync(path.join(app, "index.js"), code);
    symlinkSync(path.join(kit, "node_modules"), path.join(app, "node_modules"), "dir");
  });
  after(() => rmSync(app, { recursive: true, force: true }));
  const deploy = (more: NodeJS.ProcessEnv = {}) =>
    spawnSync(process.execPath, [path.join(kit, "dist/src/codebase-main.js"), app, "--image", image], { encoding: "utf8", env: { ...env(), ...more } });

  test("have their defaults, in the options and in the function's environment", () => {
    const r = deploy();
    assert.equal(r.status, 0, r.stderr);
    for (const want of [/database: "orders-db"/, /minScale: 2/, /maxScale: 5/, /"DB"\n +value: "orders-db"/, /"LIST"\n +value: "\[\\"a\\",\\"b\\"\]"/, /"ON"\n +value: "true"/, /"LABEL"\n +value: "orders-db"/, /"EMPTY"\n +value: ""/]) assert.match(r.stdout, want);
    assert.match(r.stderr, /note: parameters that aren't in the \.env files: DB=orders-db \(the code's default\), LEAST=2/);
    assert.doesNotMatch(r.stderr, /KEY/);
  });

  test("have the values of the .env file before their defaults", () => {
    writeFileSync(path.join(app, ".env"), "DB=shop\nON=false\n");
    const r = deploy({ LEAST: "3" });
    rmSync(path.join(app, ".env"));
    assert.equal(r.status, 0, r.stderr);
    for (const want of [/database: "shop"/, /minScale: 3/, /maxScale: 9/, /"LABEL"\n +value: "shop"/]) assert.match(r.stdout, want);
    assert.match(r.stderr, /\.env files: LEAST=3 \(from this shell\)/);
  });

  test("have their defaults in a function that is run without them", async () => {
    const f = await serve("tell", app);
    try {
      assert.deepEqual(await (await fetch(f.url)).json(), ["orders-db", 2, ["a", "b"], true, "orders-db", ""]);
    } finally {
      await f.stop();
    }
  });

  test("stop the deploy if one has neither", () => {
    writeFileSync(path.join(app, "index.js"), code.replace(', { default: "orders-db" }', ""));
    const r = deploy();
    writeFileSync(path.join(app, "index.js"), code);
    assert.equal(r.status, 1);
    assert.equal(r.stdout, "");
    assert.match(r.stderr, /neither a value nor a default: DB/);
  });
});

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
