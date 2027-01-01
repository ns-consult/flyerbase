// A function whose Firestore is Flyerbase's: the real program with an app that
// knows nothing of it, over TLS to the emulator's Firestore endpoint.
// FIRST_GEN_FROM=/a/folder/with/its/node_modules runs it with the packages there, and a 1st gen function.

import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { cpSync, mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { connect, createSecureServer, type ClientHttp2Session, type Http2SecureServer } from "node:http2";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { useFlyerbaseFirestore } from "../src/app-firestore.js";
import { pg, startEmulator, type Emulator } from "./emulator.js";

const kit = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const from = process.env.FIRST_GEN_FROM;
const port = (s: { address(): unknown }) => (s.address() as AddressInfo).port;

function makeApp(code: string): string {
  const dir = mkdtempSync(path.join(tmpdir(), "fb-firestore-"));
  symlinkSync(path.join(from || kit, "node_modules"), path.join(dir, "node_modules"), "dir");
  writeFileSync(path.join(dir, "package.json"), "{}");
  writeFileSync(path.join(dir, "index.js"), code);
  return dir;
}

/** Runs one of the kit's programs, and answers what it printed once it listens or has ended. */
async function run(program: string, app: string, name: string, env: Record<string, string>) {
  const child = spawn(process.execPath, [path.join(kit, `dist/src/${program}.js`), app, name], {
    env: { PATH: process.env.PATH, HOME: app, PORT: "0", FLYERBASE_PROJECT: "shop", FLYERBASE_ENV: "prod", ...env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  let output = "";
  const listens = new Promise<void>((resolve) => {
    for (const s of [child.stdout, child.stderr]) {
      s.on("data", (d) => {
        output += String(d);
        if (/listens on port \d+/.test(output)) resolve();
      });
    }
    child.on("close", () => resolve());
  });
  await listens;
  const stop = async () => {
    if (child.exitCode !== null) return;
    child.kill("SIGTERM");
    await once(child, "exit");
  };
  return { url: `http://127.0.0.1:${/listens on port (\d+)/.exec(output)?.[1]}/`, output: () => output, stop };
}

const appCode = `
const { initializeApp, cert } = require("firebase-admin/app");
const { getFirestore } = require("firebase-admin/firestore");
const { privateKey } = require("crypto").generateKeyPairSync("rsa", { modulusLength: 2048, privateKeyEncoding: { type: "pkcs8", format: "pem" }, publicKeyEncoding: { type: "spki", format: "pem" } });
initializeApp({ projectId: "shop", credential: cert({ projectId: "shop", clientEmail: "a@shop.iam.gserviceaccount.com", privateKey }) });
const db = getFirestore();
db.settings({ ignoreUndefinedProperties: true });
async function upper(snap, id) {
  await snap.ref.update({ upper: snap.get("name").toUpperCase() });
  // A query too, and a transaction that another client of the app makes.
  const [now] = (await db.collection("items").where("upper", "==", "ANA").get()).docs;
  const other = getFirestore(initializeApp({ projectId: "shop" }, "other"));
  await other.runTransaction(async (tx) => void tx.update(now.ref, { seen: (await tx.get(now.ref)).get("upper") }));
  await db.collection("others").doc(id).set({ saw: now.get("upper"), nothing: undefined });
}
exports.upper = ${from ? `require("firebase-functions/v1").firestore.document("items/{id}").onCreate((snap, c) => upper(snap, c.params.id))` : `require("firebase-functions/v2/firestore").onDocumentCreated("items/{id}", (e) => upper(e.data, e.params.id))`};
const ask = async (req, res) => res.json((await db.doc("others/" + req.query.id).get()).data() ?? null);
exports.ask = ${from ? `require("firebase-functions/v1").https.onRequest(ask)` : `require("firebase-functions/v2/https").onRequest(ask)`};
`;

describe("the Firestore of a moved function", { skip: pg ? false : "FLYERBASE_TEST_PG not set" }, () => {
  let emulator: Emulator;
  let grpc: string;
  let back: ClientHttp2Session;
  let front: Http2SecureServer;
  let auth: Server;
  let env: Record<string, string>;
  const seen = new Set<string>();
  const traded: string[] = [];
  before(async () => {
    const rules = mkdtempSync(path.join(tmpdir(), "rules-"));
    cpSync(path.join(kit, "test/rules"), rules, { recursive: true });
    writeFileSync(path.join(rules, "02-list.cedar"), `@id("list") permit (principal is User, action == Action::"list", resource is Item);\n`);
    emulator = await startEmulator(["-firestore", "127.0.0.1:0", "-rules", rules]);
    grpc = await emulator.says(/firestore endpoint.* grpc=(\S+)/);

    // The gateway: TLS, and only the function's token. The emulator behind it knows its own alone.
    const dir = mkdtempSync(path.join(tmpdir(), "tls-"));
    const [key, crt, sa] = ["tls.key", "tls.crt", "token"].map((f) => path.join(dir, f));
    execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "1", "-subj", "/CN=localhost", "-addext", "subjectAltName=DNS:localhost", "-keyout", key, "-out", crt], { stdio: "ignore" });
    writeFileSync(sa, "service-account-token");
    back = connect(`http://${grpc}`);
    front = createSecureServer({ key: readFileSync(key), cert: readFileSync(crt) });
    front.on("stream", (stream, headers) => {
      seen.add(String(headers.authorization));
      const up = back.request({ ...headers, ":scheme": "http", ":authority": grpc, authorization: headers.authorization === "Bearer traded" ? "Bearer owner" : "Bearer nobody" });
      let trailers = {};
      up.on("response", (h) => stream.respond(h, { waitForTrailers: true }));
      up.on("trailers", (t) => (trailers = t));
      stream.on("wantTrailers", () => stream.sendTrailers(trailers));
      for (const s of [up, stream]) s.on("error", () => stream.close());
      stream.pipe(up).pipe(stream);
    });
    auth = createServer((req, res) => {
      let body = "";
      req.on("data", (d) => (body += d)).on("end", () => {
        traded.push(`${req.url} ${new URLSearchParams(body).get("subject_token")}`);
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ access_token: "traded", issued_token_type: "urn:ietf:params:oauth:token-type:access_token", token_type: "Bearer", expires_in: 900 }));
      });
    });
    for (const s of [front, auth]) await new Promise<void>((r) => s.listen(0, "127.0.0.1", r));
    env = {
      FLYERBASE_FIRESTORE_URL: `https://localhost:${port(front)}`, FLYERBASE_AUTH_URL: `http://127.0.0.1:${port(auth)}/`, FLYERBASE_SA_TOKEN_FILE: sa,
      NODE_EXTRA_CA_CERTS: crt, GRPC_DEFAULT_SSL_ROOTS_FILE_PATH: crt,
    };
  });
  after(async () => {
    back?.destroy();
    front?.close();
    auth?.close();
    await emulator?.stop();
  });

  /** Writes items/{id} as a person, and sends the event of it. */
  async function created(url: string, id: string): Promise<void> {
    const wrote = await fetch(`http://${grpc}/v1/projects/shop/databases/(default)/documents:commit`, {
      method: "POST", headers: { authorization: "Bearer owner", "content-type": "application/json" }, body: JSON.stringify({ writes: [{ update: { name: `projects/shop/databases/(default)/documents/items/${id}`, fields: { name: { stringValue: "ana" } } } }] }),
    });
    assert.equal(wrote.status, 200, await wrote.text());
    const res = await fetch(url, {
      method: "POST",
      headers: {
        "ce-specversion": "1.0", "ce-id": `e-${id}`, "ce-type": "dev.flyerbase.document.v1.created", "ce-source": "//flyerbase/projects/shop/envs/prod/databases/default",
        "ce-subject": `documents/items/${id}`, "ce-time": new Date().toISOString(), "content-type": "application/json",
      },
      body: JSON.stringify({ new: { name: "ana" } }),
    });
    assert.equal(res.status, 204, await res.text());
  }

  test("getFirestore() and event.data.ref are Flyerbase's, with the function's own token", async () => {
    const app = makeApp(appCode);
    const fn = await run("run-function-main", app, "upper", env);
    try {
      await created(fn.url, "tls1");
    } catch (err) {
      throw new Error(fn.output(), { cause: err });
    } finally {
      await fn.stop();
    }
    assert.deepEqual([...seen], ["Bearer traded"]);
    assert.ok(traded.length > 0 && traded.every((t) => t === "/v1/token service-account-token"), traded.join());
    const ask = await run("run-request-main", app, "ask", env);
    assert.deepEqual(await (await fetch(`${ask.url}?id=tls1`)).json(), { saw: "ANA" }, ask.output());
    await ask.stop();
  });

  test("an emulator is reached without TLS", async () => {
    const fn = await run("run-function-main", makeApp(appCode), "upper", { FLYERBASE_FIRESTORE_URL: `http://${grpc}` });
    await created(fn.url, "plain1").finally(() => fn.stop());
  });

  test("the program doesn't start if it would go on with Firebase", async () => {
    const r = await run("run-function-main", makeApp(appCode), "upper", { FLYERBASE_FIRESTORE_URL: "https://shop.example.com" });
    assert.match(r.output(), /FLYERBASE_FIRESTORE_URL needs FLYERBASE_AUTH_URL too/);
    assert.doesNotMatch(r.output(), /listens/);
  });
});

test("what can't be used is refused, and nothing happens without the setting", () => {
  const app = path.join(makeApp(""), "index.js");
  const refused = (env: NodeJS.ProcessEnv, why: RegExp, file = app) => assert.throws(() => useFlyerbaseFirestore(file, env), why);
  const none: NodeJS.ProcessEnv = {};
  useFlyerbaseFirestore(app, none);
  assert.deepEqual(none, {});
  for (const url of ["shop.example.com", "https://shop.example.com/v1", "ftp://shop.example.com"]) refused({ FLYERBASE_FIRESTORE_URL: url }, /want https:\/\/HOST/);
  refused({ FLYERBASE_FIRESTORE_URL: "https://shop.example.com", FIRESTORE_EMULATOR_HOST: "localhost:8080" }, /unset one of them/);
  refused({ FLYERBASE_FIRESTORE_URL: "https://shop.example.com", FLYERBASE_AUTH_URL: "http://auth" }, /no firebase-admin is found/, path.join(mkdtempSync(path.join(tmpdir(), "bare-")), "index.js"));
});
