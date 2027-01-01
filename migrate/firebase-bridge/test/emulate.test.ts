// A whole codebase beside the emulator: emulate-main.js with an app of every kind
// of function, each of which writes what it saw with the Admin SDK.

import assert from "node:assert/strict";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { mkdirSync, mkdtempSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { request } from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { callsServer, commandOf, watchCode } from "../src/emulate.js";
import type { FunctionResource } from "../src/codebase.js";
import { pg } from "./emulator.js";

const kit = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const program = path.join(kit, "dist/src/emulate-main.js");

const code = `
const { onRequest, onCall } = require("firebase-functions/v2/https");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");
const { onObjectFinalized } = require("firebase-functions/v2/storage");
const { onTaskDispatched } = require("firebase-functions/v2/tasks");
const { onMessagePublished } = require("firebase-functions/v2/pubsub");
const { onSchedule } = require("firebase-functions/v2/scheduler");
const { defineSecret, defineString } = require("firebase-functions/params");
const { auth } = require("firebase-functions/v1");
const { getFirestore, FieldValue } = require("firebase-admin/firestore");
require("firebase-admin/app").initializeApp();
const db = getFirestore();
const saw = (what, v) => db.doc("seen/" + what).set({ v: String(v), times: FieldValue.increment(1) }, { merge: true });
const key = defineSecret("MAIL_KEY"), shop = defineString("SHOP");
exports.onOrder = onDocumentCreated("orders/{id}", (e) => e.data.ref.update({ seen: true }).then(() => saw("order", e.params.id)));
exports.onFile = onObjectFinalized({ bucket: "acme.appspot.com" }, (e) => saw("file", e.data.bucket + "/" + e.data.name));
exports.resizePhoto = onTaskDispatched((r) => saw("task", r.data.photo));
exports.onNews = onMessagePublished("news", (e) => saw("topic", e.data.message.json.text));
exports.onJoin = auth.user().onCreate((u) => saw("user", u.uid));
exports.nightly = onSchedule("0 3 * * *", () => {});
exports.orders = { place: onCall({ secrets: [key] }, async (r) => {
  const ref = await db.collection("orders").add({ item: r.data.item, by: r.auth?.uid ?? null });
  return { id: ref.id, uid: r.auth?.uid ?? null, key: process.env.MAIL_KEY, shop: shop.value(), local: process.env.FUNCTIONS_EMULATOR };
}) };
exports.web = onRequest((req, res) => void res.status(201).json({ path: req.path, q: req.query.q, body: req.body }));
`;

const actions = (names: string, resource: string) => `action ${names} appliesTo { principal: [User, Agent, Workload, Guest], resource: [${resource}], context: {} };\n`;
const schema = `entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest; entity Agent = { roles: Set<String> }; entity Workload = { roles: Set<String> };
entity Doc; entity Folder in [Folder]; entity TaskQueue; entity EventTopic;
entity StorageObject in [Folder] = { path: String, owner?: User, size: Long, contentType: String };
${actions("get, list, create, update, delete", "Doc")}${actions("readObject, writeObject, deleteObject", "StorageObject")}${actions("enqueue", "TaskQueue")}${actions("publish", "EventTopic")}`;

function makeApp(js: string): string {
  const dir = mkdtempSync(path.join(tmpdir(), "it's an app-"));
  symlinkSync(path.join(kit, "node_modules"), path.join(dir, "node_modules"), "dir");
  writeFileSync(path.join(dir, "package.json"), "{}");
  writeFileSync(path.join(dir, "index.js"), js);
  return dir;
}

describe("a whole codebase beside the emulator", { skip: pg && process.env.FLYERBASE_EMULATOR ? false : "FLYERBASE_TEST_PG and FLYERBASE_EMULATOR not set" }, () => {
  let child: ChildProcess;
  let out = "";
  let app: string;
  const at: Record<string, string> = {};
  const tmp = mkdtempSync(path.join(tmpdir(), "emulate-"));
  before(async () => {
    app = makeApp(code);
    // What a real environment has must not be used here.
    writeFileSync(path.join(app, ".env"), "SHOP=real\nFLYERBASE_FIRESTORE_URL=https://shop.example.com\nFLYERBASE_AUTH_URL=https://shop.example.com/auth\nFLYERBASE_ISSUER=https://shop.example.com/auth\n");
    writeFileSync(path.join(app, ".env.local"), "SHOP=local\n");
    writeFileSync(path.join(app, ".secret.local"), "MAIL_KEY=from-the-file\n");
    const rules = path.join(tmp, "rules");
    mkdirSync(rules);
    writeFileSync(path.join(rules, "schema.cedarschema"), schema);
    writeFileSync(path.join(rules, "all.cedar"), `@id("all") permit (principal, action, resource);\n`);
    const firestore = `127.0.0.1:${20000 + Math.floor(Math.random() * 12000)}`;
    child = spawn(
      process.execPath,
      [program, app, "--bucket", "acme.appspot.com=uploads", "--calls", "127.0.0.1:0", "--auth", "127.0.0.1:0", "--firestore", firestore, "--",
        "-addr", "127.0.0.1:0", "-pg", pg!, "-rules", rules, "-types", "orders=Doc,seen=Doc", "-project", "shop"],
      { env: { ...process.env, TMPDIR: tmp, FIRESTORE_EMULATOR_HOST: "127.0.0.1:1" }, stdio: ["ignore", "pipe", "pipe"] },
    );
    for (const s of [child.stdout!, child.stderr!]) s.on("data", (d) => (out += String(d)));
    const ended = once(child, "exit").then(() => assert.fail(out));
    while (!/^ready:/m.test(out)) await Promise.race([sleep(50), ended]);
    Object.assign(at, { data: /^(http\S+)$/m.exec(out)![1], auth: /FLYERBASE_AUTH_URL=(\S+)/.exec(out)![1], calls: /^calls: (http:\/\/[^/]+)/m.exec(out)![1] });
  });
  after(async () => {
    if (child?.exitCode === null) {
      child.kill("SIGKILL");
      await once(child, "exit");
    }
    rmSync(tmp, { recursive: true, force: true });
  });

  async function send(method: string, url: string, token?: string, body?: unknown): Promise<any> {
    const res = await fetch(url, { method, headers: { ...(token ? { authorization: `Bearer ${token}` } : {}), "content-type": "application/json" }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
    const text = await res.text();
    assert.ok(res.ok, `${method} ${url}: ${res.status} ${text}\n${out}`);
    return text && text.startsWith("{") ? JSON.parse(text) : text;
  }
  const signIn = async (uid: string) => (await send("POST", `${at.auth}/_emulator/signIn`, undefined, { uid, email: `${uid}@example.com` })).access_token as string;
  async function seen(what: string, token: string): Promise<unknown> {
    for (let i = 0; ; i++) {
      const res = await fetch(`${at.data}/v1/documents/seen/${what}`, { headers: { authorization: `Bearer ${token}` } });
      const body = (await res.json()) as any;
      if (res.ok) return (body.data ?? body).v;
      if (i > 200) assert.fail(`${what}: ${res.status} ${JSON.stringify(body)}\n${out}`);
      await sleep(50);
    }
  }

  test("calls come in where Firebase's emulator takes them, and every event reaches its function", { timeout: 50_000 }, async () => {
    const ana = await signIn("ana");
    const { result } = await send("POST", `${at.calls}/shop/us-central1/orders-place`, ana, { data: { item: "tea" } });
    assert.deepEqual({ ...result, id: "" }, { id: "", uid: "ana", key: "from-the-file", shop: "local", local: "true" });
    assert.equal(await seen("order", ana), result.id);
    const { access_token: anonymous } = await send("POST", `${at.auth}/v1/accounts:signInAnonymously`, undefined, {});
    assert.equal(await seen("user", ana), JSON.parse(Buffer.from(anonymous.split(".")[1], "base64url").toString()).sub);
    assert.doesNotMatch(out, /^note:/m);

    assert.deepEqual(await send("POST", `${at.calls}/shop/europe-west1/web/a/b?q=1`, undefined, { x: 1 }), { path: "/a/b", q: "1", body: { x: 1 } });
    const nobody = await fetch(`${at.calls}/shop/us-central1/onOrder`);
    assert.equal(nobody.status, 404);
    assert.match(await nobody.text(), /orders-place, web/);

    await send("PUT", `${at.data}/v1/buckets/uploads/objects/a.txt`, ana, "hello");
    assert.equal(await seen("file", ana), "uploads/a.txt");
    await send("POST", `${at.data}/v1/queues/resize-photo/tasks`, ana, { data: { photo: "p1" } });
    assert.equal(await seen("task", ana), "p1");
    await send("POST", `${at.data}/v1/topics/news/messages`, ana, { json: { text: "hi" } });
    assert.equal(await seen("topic", ana), "hi");
  });

  test("changed code runs, also after some that doesn't load", { timeout: 40_000 }, async () => {
    const web = async (want: unknown) => {
      for (let i = 0; ; i++) {
        const got = await fetch(`${at.calls}/shop/us-central1/web`).then((r) => r.text(), String);
        if (got === want) return;
        if (i > 300) assert.fail(`${got}\n${out}`);
        await sleep(50);
      }
    };
    mkdirSync(path.join(app, "lib"));
    writeFileSync(path.join(app, "lib/answer.js"), `module.exports = "one";`);
    writeFileSync(path.join(app, "index.js"), `${code}\nconst answer = require("./lib/answer.js");\nexports.web = onRequest((_req, res) => void res.send(answer));`);
    await web("one");
    writeFileSync(path.join(app, "lib/answer.js"), `module.exports = ;`);
    for (let i = 0; !/\[web\] ended \(1\)\. It starts again/.test(out); i++) {
      assert.ok(i < 200, out);
      await sleep(50);
    }
    writeFileSync(path.join(app, "lib/answer.js"), `module.exports = "two";`);
    await web("two");
    while (!/\[on-file\][^\n]* listens on port/.test(out.slice(out.lastIndexOf(" has changed: ")))) await sleep(50); // it may take longer than web
    const bo = await signIn("bo");
    await send("PUT", `${at.data}/v1/buckets/uploads/objects/b.txt`, bo, "hello");
    for (let i = 0; (await seen("file", bo)) !== "uploads/b.txt"; i++) {
      assert.ok(i < 100, out);
      await sleep(50);
    }
  });

  test("it ends with everything it started", async () => {
    child.kill("SIGINT");
    assert.deepEqual(await once(child, "exit"), [0, null], out);
    assert.deepEqual(readdirSync(tmp).filter((f) => f.startsWith("flyerbase-")), []);
    await assert.rejects(fetch(`${at.calls}/shop/us-central1/web`));
  });

  test("a function that doesn't start ends it", () => {
    const app = makeApp(`exports.a = require("firebase-functions/v2/https").onRequest(() => {}); if (process.env.PORT) throw new Error("not here");`);
    const r = spawnSync(process.execPath, [program, app, "--calls", "127.0.0.1:0", "--auth", "127.0.0.1:0", "--firestore", "127.0.0.1:0", "--", "-addr", "127.0.0.1:0", "-pg", pg!, "-rules", path.join(tmp, "rules"), "-types", "orders=Doc"], { encoding: "utf8", timeout: 40_000, env: { ...process.env, PORT: "" } });
    assert.equal(r.status, 1, r.stdout + r.stderr);
    assert.match(r.stderr, /not here[\s\S]*function a: its program ended/);
  });
});

test("what can't be run is said", () => {
  const app = makeApp(`exports.a = require("firebase-functions/v2/https").onRequest(() => {});`);
  const run = (...args: string[]) => {
    const r = spawnSync(process.execPath, [program, ...args], { encoding: "utf8", timeout: 20_000 });
    assert.equal(r.status, 1);
    return r.stderr;
  };
  assert.match(run(), /^usage:/);
  assert.match(run(path.join(app, "none")), /^there is no /);
  assert.match(run(app, "--", "-firestore", "x"), /^-firestore can't be among the emulator's flags/);
  assert.match(run(app, "--calls", "5001"), /want HOST:PORT/);
  assert.match(run(app, "--calls", "127.0.0.1:0", "--emulator", "/no/such/program"), /can't start \/no\/such\/program: .*Name it with --emulator/);
  assert.match(run(makeApp("exports.x = 1"), "--calls", "127.0.0.1:0"), /exports no functions/);
});

test("code is watched in folders old and new, and nothing else", async () => {
  const dir = mkdtempSync(path.join(tmpdir(), "watch-"));
  for (const d of ["lib", "node_modules/a", ".git"]) mkdirSync(path.join(dir, d), { recursive: true });
  const seen: string[] = [];
  const w = watchCode(dir, (file) => void seen.push(path.relative(dir, file)));
  const put = async (file: string) => {
    mkdirSync(path.dirname(path.join(dir, file)), { recursive: true });
    writeFileSync(path.join(dir, file), "x");
    await sleep(450);
    return seen.splice(0);
  };
  await sleep(50);
  assert.deepEqual(await put("lib/a.js"), ["lib/a.js"]);
  for (const f of ["node_modules/a/b.js", ".git/x.json", "lib/a.ts", "debug.log"]) assert.deepEqual(await put(f), [], f);
  assert.deepEqual(await put("new/deep/b.mjs"), ["new/deep/b.mjs"]);
  rmSync(path.join(dir, "lib"), { recursive: true });
  await sleep(450);
  seen.splice(0);
  assert.deepEqual(await put("lib/c.cjs"), ["lib/c.cjs"]);
  assert.deepEqual(await put("lib/c.cjs"), ["lib/c.cjs"]);
  w.close();
  assert.deepEqual(await put("lib/c.cjs"), []);
});

test("a function that hasn't started, or has ended, is no silence", async () => {
  const ports = mkdtempSync(path.join(tmpdir(), "ports-"));
  const fn = { metadata: { name: "a", annotations: {} }, spec: { http: { public: true }, args: ["dist/src/run-request-main.js", "/it's", "a"] } } as unknown as FunctionResource;
  assert.match(commandOf(fn, { kit: "/k", folder: "/it's", ports, firestore: "127.0.0.1:1" }), /^cd '\/it'\\''s' \|\| exit 1[^]* METADATA_SERVER_DETECTION="\$\{METADATA_SERVER_DETECTION:-none\}" /);
  const server = callsServer([fn], ports).listen(0, "127.0.0.1");
  await once(server, "listening");
  const ask = () =>
    new Promise<number>((resolve, reject) => void request({ host: "127.0.0.1", port: (server.address() as { port: number }).port, path: "/p/r/a" }, (r) => resolve(r.resume().statusCode!)).on("error", reject).end());
  assert.equal(await ask(), 503);
  writeFileSync(path.join(ports, "a"), "1\n");
  assert.equal(await ask(), 502);
  server.close();
});
