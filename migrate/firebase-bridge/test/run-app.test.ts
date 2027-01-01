// All functions of an app in one process, as an app on a shared cluster runs them.

import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { generateKeyPairSync, sign } from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { gzipSync } from "node:zlib";

const main = fileURLToPath(new URL("../src/run-app-main.js", import.meta.url));

const code = `
const { onCall, onRequest, HttpsError } = require("firebase-functions/v2/https");
const { onSchedule } = require("firebase-functions/v2/scheduler");
exports.whoami = onCall((r) => ({ uid: r.auth?.uid ?? null, data: r.data }));
exports.ask = onCall({ secrets: ["ASK_KEY"] }, () => ({ length: process.env.ASK_KEY.length }));
exports.unset = onCall({ secrets: ["NOT_THERE"] }, () => "called");
exports.refuse = onCall(() => { throw new HttpsError("permission-denied", "no"); });
exports.hook = onRequest((req, res) => void res.json({ url: req.url, prefix: req.get("x-forwarded-prefix"), raw: req.rawBody?.toString() }));
exports.admin = { cleanUp: onRequest((_req, res) => void res.send("clean")) };
exports.slow = onRequest(() => {});
exports.vars = onCall(() => [process.env.PRICE, process.env.PLAN]);
exports.leaks = onRequest((_req, res) => { Promise.reject(new Error("nobody waits")); res.send("sent"); });
exports.nightly = onSchedule("every day 00:00", () => {});
`;

interface Running {
  url: string;
  log(): string;
  child: ChildProcess;
}

/** A folder with these files, as the controller packs it. */
const pack = (files: Record<string, string>): Buffer => gzipSync(JSON.stringify(files));

async function start(source: Buffer, env: Record<string, string>): Promise<Running> {
  const dir = mkdtempSync(join(tmpdir(), "run-app-"));
  const file = join(dir, "files.json.gz");
  writeFileSync(file, source);
  const port = await new Promise<number>((done) => {
    const s = createServer().listen(0, "127.0.0.1", () => {
      const { port } = s.address() as AddressInfo;
      s.close(() => done(port));
    });
  });
  // Where memory is limited, as in the checker's image, WebAssembly needs the options that this process has: fetch and ES modules use it.
  const { PATH = "", NODE_OPTIONS = "" } = process.env;
  const child = spawn(process.execPath, [main, file], { env: { PATH, NODE_OPTIONS, PORT: String(port), ...env } });
  let log = "";
  for (const s of [child.stdout, child.stderr]) s.on("data", (b: Buffer) => void (log += b.toString()));
  child.once("exit", () => rmSync(dir, { recursive: true, force: true }));
  const url = `http://127.0.0.1:${port}`;
  for (let i = 0; i < 1000; i++) {
    if (child.exitCode !== null) throw new Error(`it stopped: ${log}`);
    if (await fetch(`${url}/.healthz`).then((r) => r.ok, () => false)) return { url, log: () => log, child };
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`no answer: ${log}`);
}

describe("an app's functions in one process", () => {
  const { publicKey, privateKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
  const keys = createServer((_req, res) => void res.end(JSON.stringify({ keys: [{ ...publicKey.export({ format: "jwk" }), kid: "k", alg: "ES256", use: "sig" }] })));
  const issuer = "https://app.example.com/auth";
  const token = (claims: Record<string, unknown> = {}) => {
    const part = (o: unknown) => Buffer.from(JSON.stringify(o)).toString("base64url");
    const body = `${part({ alg: "ES256", kid: "k", typ: "JWT" })}.${part({ iss: issuer, aud: "fb-shop-prod", sub: "ada", user_id: "ada", exp: Math.floor(Date.now() / 1000) + 600, ...claims })}`;
    return `${body}.${sign("sha256", Buffer.from(body), { key: privateKey, dsaEncoding: "ieee-p1363" }).toString("base64url")}`;
  };
  let app: Running;
  before(async () => {
    await new Promise<void>((done) => void keys.listen(0, "127.0.0.1", done));
    app = await start(pack({ "index.js": code, ".env": "PRICE=5\nPLAN=free\nASK_KEY=of the file", ".env.beta": "PLAN=beta", ".env.prod": "PLAN=no" }), {
      FLYERBASE_ENV: "beta",
      FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: "fb-shop-prod", FLYERBASE_JWKS_URL: `http://127.0.0.1:${(keys.address() as AddressInfo).port}/`,
      FLYERBASE_PROJECT: "shop", ASK_KEY: "sk-hush",
    });
  });
  after(() => {
    app.child.kill();
    keys.close();
  });
  const call = async (name: string, headers: Record<string, string> = {}) => {
    const res = await fetch(`${app.url}/${name}`, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify({ data: 1 }) });
    return { status: res.status, body: (await res.json()) as { result?: unknown; error?: { status: string; message: string } } };
  };

  test("an onCall function knows a caller by a checked token, and only by that", async () => {
    assert.deepEqual(await call("whoami"), { status: 200, body: { result: { uid: null, data: 1 } } });
    assert.deepEqual(await call("whoami", { authorization: `Bearer ${token()}` }), { status: 200, body: { result: { uid: "ada", data: 1 } } });
    for (const bad of [token({ aud: "fb-rival-prod" }), token({ iss: "https://rival.example.com/auth" }), token({ exp: 1 }), `${token().slice(0, -4)}AAAA`]) {
      assert.equal((await call("whoami", { authorization: `Bearer ${bad}` })).status, 401);
    }
    assert.equal((await call("refuse")).status, 403);
  });

  test("secrets come from the environment, and a function without its own isn't called", async () => {
    assert.deepEqual((await call("ask")).body, { result: { length: 7 } });
    assert.deepEqual((await call("vars")).body, { result: ["5", "beta"] });
    const { status, body } = await call("unset");
    assert.equal(status, 500);
    assert.doesNotMatch(JSON.stringify(body), /NOT_THERE|called/);
    assert.match(app.log(), /unset isn't called: not set: NOT_THERE/);
  });

  test("an onRequest function sees the path after its name", async () => {
    const res = await fetch(`${app.url}/hook/paid?id=1`, { method: "POST", headers: { "content-type": "application/json" }, body: `{"a": 1}` });
    assert.deepEqual(await res.json(), { url: "/paid?id=1", prefix: "/functions/hook", raw: `{"a": 1}` });
    assert.equal(((await (await fetch(`${app.url}/hook?id=2`)).json()) as { url: string }).url, "/?id=2");
    assert.equal(await (await fetch(`${app.url}/admin-cleanUp`)).text(), "clean");
  });

  test("the rest isn't there, and the log says why", async () => {
    for (const name of ["", "nightly", "nope", "constructor", "hook%2Fpaid"]) assert.equal((await fetch(`${app.url}/${name}`)).status, 404, name);
    assert.match(app.log(), /nightly isn't made with onCall or onRequest/);
  });

  test("one that takes too long gets a 504", async () => {
    const short = await start(pack({ "index.js": code }), { FLYERBASE_FUNCTION_TIMEOUT_SECONDS: "1" });
    try {
      assert.equal((await fetch(`${short.url}/slow`)).status, 504);
    } finally {
      short.child.kill();
    }
  });

  test("a failed promise stops nobody", async () => {
    assert.equal(await (await fetch(`${app.url}/leaks`)).text(), "sent");
    assert.equal((await call("whoami")).status, 200);
    assert.match(app.log(), /nobody waits/);
  });

  test("code that doesn't load is a 500 at every address", async () => {
    for (const source of [pack({ "index.js": "throw new Error('broken at line 1')" }), pack({ "lib.js": "" }), pack({ "../index.js": "" }), Buffer.from("no gzip"), gzipSync(Buffer.alloc(9 << 20))]) {
      const bad = await start(source, {});
      try {
        assert.equal((await fetch(`${bad.url}/any`)).status, 500);
        assert.match(bad.log(), /can't be loaded/);
      } finally {
        bad.child.kill();
      }
    }
  });

  test("an ES module and TypeScript run as they are, in files of their own", async () => {
    const answer = 'import { onRequest } from "firebase-functions/v2/https";\n';
    for (const files of <Record<string, string>[]>[
      { "index.js": `${answer}import { text } from "./lib/text.js";\nexport const hi = onRequest((_q, r) => void r.send(text));`, "lib/text.js": 'export const text = "hi";' },
      { "package.json": '{"main": "src/main.ts", "type": "module"}', "src/main.ts": `${answer}const text: string = "hi";\nexport const hi = onRequest((_q, r) => void r.send(text));` },
    ]) {
      const other = await start(pack(files), {});
      try {
        assert.equal(await (await fetch(`${other.url}/hi`)).text(), "hi", other.log());
      } finally {
        other.child.kill();
      }
    }
  });
});
