// onCall functions of an app that keeps Firebase Authentication and App Check:
// which of their tokens reach the function, next to those of Flyerbase.

import assert from "node:assert/strict";
import { generateKeyPairSync, sign, type KeyObject } from "node:crypto";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { after, before, beforeEach, describe, test } from "node:test";
import { callServer, readCheckedTokens, type Callable } from "../src/run-callable.js";

const takeBack = readCheckedTokens(); // before firebase-functions is loaded
const { onCall } = await import("firebase-functions/v2/https");

interface Key { kid: string; alg: "ES256" | "RS256"; privateKey: KeyObject; jwk: object }
function makeKey(kid: string, alg: Key["alg"]): Key {
  const { publicKey, privateKey } = alg === "ES256" ? generateKeyPairSync("ec", { namedCurve: "P-256" }) : generateKeyPairSync("rsa", { modulusLength: 2048 });
  return { kid, alg, privateKey, jwk: { ...publicKey.export({ format: "jwk" }), kid, alg, use: "sig" } };
}
function token(key: Key, claims: object, header: object = {}): string {
  const body = [{ alg: key.alg, kid: key.kid, ...header }, claims].map((p) => Buffer.from(JSON.stringify(p)).toString("base64url")).join(".");
  return `${body}.${sign("sha256", Buffer.from(body), key.alg === "ES256" ? { key: key.privateKey, dsaEncoding: "ieee-p1363" } : key.privateKey).toString("base64url")}`;
}
const listen = (s: Server) => new Promise<string>((resolve) => s.listen(0, "127.0.0.1", () => resolve(`http://127.0.0.1:${(s.address() as AddressInfo).port}`)));

const ours = makeKey("ours", "ES256");
const google = makeKey("google", "RS256");
const apps = makeKey("apps", "RS256");
const stranger = makeKey("google", "RS256");
const now = () => Math.floor(Date.now() / 1000);
const project = "acme-prod";
const idToken = (claims: object = {}, key = google, header = {}) =>
  token(key, { iss: `https://securetoken.google.com/${project}`, aud: project, sub: "ana", iat: now(), auth_time: now(), exp: now() + 600, firebase: { sign_in_provider: "google.com" }, team: "red", ...claims }, header);
const appToken = (claims: object = {}, key = apps) =>
  token(key, { iss: "https://firebaseappcheck.googleapis.com/123456", aud: ["projects/123456", `projects/${project}`], sub: "1:123456:web:abc", exp: now() + 600, ...claims });

let keys: Server;
let at: string;
let down = false;
const servers: Server[] = [];
let called = 0;
const fn = (options: object) => onCall(options, (r) => {
  called++;
  return { uid: r.auth?.uid ?? null, team: r.auth?.token.team ?? null, app: r.app?.appId ?? null };
}) as unknown as Callable;

async function start(options: object, env: Record<string, string>): Promise<(headers: Record<string, string>) => Promise<{ status: number; body: unknown }>> {
  const s = callServer("f", fn(options), { FLYERBASE_ISSUER: at, FLYERBASE_AUDIENCE: "fb", ...env });
  servers.push(s);
  const url = await listen(s);
  return async (headers) => {
    const r = await fetch(url, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: '{"data":{}}' });
    return { status: r.status, body: await r.json() };
  };
}

before(async () => {
  keys = createServer((req, res) => {
    const of: Record<string, Key[]> = { "/.well-known/jwks.json": [ours], "/google": [google], "/apps": [apps] };
    res.writeHead(down ? 500 : 200).end(JSON.stringify({ keys: (of[req.url!] ?? []).map((k) => k.jwk) }));
  });
  at = await listen(keys);
});
beforeEach(() => { called = 0; down = false; });
after(() => {
  for (const s of [keys, ...servers]) { s.close(); s.closeAllConnections(); }
  takeBack();
});

describe("an onCall function of an app that keeps Firebase Authentication", () => {
  const env = () => ({ FLYERBASE_FIREBASE_PROJECT: project, FLYERBASE_FIREBASE_JWKS_URL: `${at}/google` });

  test("gets Firebase's callers and Flyerbase's", async () => {
    const call = await start({}, env());
    assert.deepEqual(await call({ authorization: `Bearer ${idToken()}` }), { status: 200, body: { result: { uid: "ana", team: "red", app: null } } });
    const own = token(ours, { iss: at, aud: "fb", sub: "bob", exp: now() + 600 });
    assert.deepEqual(await call({ authorization: `Bearer ${own}` }), { status: 200, body: { result: { uid: "bob", team: null, app: null } } });
  });

  test("gets no other", async () => {
    const call = await start({}, env());
    const bad: Record<string, string> = {
      "another project": idToken({ iss: "https://securetoken.google.com/other", aud: "other" }),
      "another audience": idToken({ aud: "other" }),
      "another key": idToken({}, stranger),
      "the key of Flyerbase": idToken({}, { ...ours, kid: "google" }),
      "no signature": idToken({}, google, { alg: "none" }),
      "ended": idToken({ exp: now() - 60 }),
      "iat to come": idToken({ iat: now() + 600 }),
      "no auth_time": idToken({ auth_time: undefined }),
      "nobody": idToken({ sub: "" }),
      "a long uid": idToken({ sub: "a".repeat(129) }),
      "a tenant": idToken({ firebase: { tenant: "shop-a1b2c" } }),
      "Flyerbase's issuer with Google's key": token(google, { iss: at, aud: "fb", sub: "ana", exp: now() + 600 }),
      "an App Check token": appToken(),
    };
    for (const [what, t] of Object.entries(bad)) assert.equal((await call({ authorization: `Bearer ${t}` })).status, 401, what);
    assert.equal(called, 0);
  });

  test("refuses them without the project, and can't tell without the keys", async () => {
    assert.equal((await (await start({}, {}))({ authorization: `Bearer ${idToken()}` })).status, 401);
    const call = await start({}, env());
    down = true;
    assert.equal((await call({ authorization: `Bearer ${idToken()}` })).status, 503);
    assert.equal(called, 0);
  });
});

describe("an onCall function whose caller signed in with Flyerbase", () => {
  const claims = () => ({ iss: at, aud: "fb", sub: "ana", kind: "user", exp: now() + 600, email: "ana@example.com", sign_in_provider: "google.com", claims: { admin: true, email: "x@example.com", sub: "x", uid: "x" } });
  async function seen(body: string, t: string): Promise<{ status: number; auth?: { uid: string; token: Record<string, unknown> }; header?: string }> {
    let got: { auth: { uid: string; token: Record<string, unknown> }; header: string } | undefined;
    const s = callServer("f", onCall((r) => void (got = { auth: r.auth as never, header: r.rawRequest.header("Authorization")! })) as unknown as Callable, { FLYERBASE_ISSUER: at, FLYERBASE_AUDIENCE: "fb" });
    servers.push(s);
    const r = await fetch(await listen(s), { method: "POST", headers: { "content-type": "application/json", authorization: `Bearer ${t}` }, body });
    return { status: r.status, ...got };
  }

  test("finds custom claims and the provider where Firebase has them, and the caller's own token", async () => {
    const t = token(ours, claims());
    const { auth, header } = await seen('{"data":{}}', t);
    assert.deepEqual([auth!.uid, auth!.token.sub, auth!.token.user_id, auth!.token.admin, auth!.token.email], ["ana", "ana", "ana", true, "ana@example.com"]);
    assert.deepEqual(auth!.token.firebase, { sign_in_provider: "google.com" });
    assert.deepEqual(auth!.token.claims, claims().claims); // where they were before
    assert.equal(header, `Bearer ${t}`);
  });

  test("isn't called with a body that can't be read, or by a token that isn't good", async () => {
    assert.deepEqual(await seen("{", token(ours, claims())), { status: 400 });
    assert.deepEqual(await seen('{"data":{}}', token(ours, { ...claims(), exp: now() - 60 })), { status: 401 });
  });

  test("leaves an agent's token as it is", async () => {
    const { auth } = await seen('{"data":{}}', token(ours, { ...claims(), sub: "triage", kind: "agent" }));
    assert.deepEqual([auth!.uid, auth!.token.admin, auth!.token.kind], ["triage", undefined, "agent"]);
  });
});

describe("an onCall function of an app with App Check", () => {
  const env = () => ({ FLYERBASE_FIREBASE_APP_CHECK: "123456", FLYERBASE_FIREBASE_APP_CHECK_JWKS_URL: `${at}/apps` });
  const bad = () => ({
    "another project": appToken({ iss: "https://firebaseappcheck.googleapis.com/9" }), "another audience": appToken({ aud: ["projects/9"] }),
    "another key": appToken({}, { ...stranger, kid: "apps" }), "ended": appToken({ exp: now() - 60 }), "an ID token": idToken(), "no token": "x",
  });

  test("sees the app of a good token, and is called without one otherwise", async () => {
    const call = await start({}, env());
    assert.deepEqual((await call({ "x-firebase-appcheck": appToken() })).body, { result: { uid: null, team: null, app: "1:123456:web:abc" } });
    for (const [what, t] of Object.entries(bad())) assert.deepEqual(await call({ "x-firebase-appcheck": t }), { status: 200, body: { result: { uid: null, team: null, app: null } } }, what);
  });

  test("isn't called without a good token if it insists on one", async () => {
    const call = await start({ enforceAppCheck: true }, env());
    assert.equal((await call({})).status, 401);
    for (const [what, t] of Object.entries(bad())) assert.equal((await call({ "x-firebase-appcheck": t })).status, 401, what);
    assert.equal(called, 0);
    assert.equal((await call({ "x-firebase-appcheck": appToken() })).status, 200);
  });

  test("gets no token that nobody checked", async () => {
    const call = await start({}, {});
    assert.deepEqual((await call({ "x-firebase-appcheck": appToken() })).body, { result: { uid: null, team: null, app: null } });
    assert.throws(() => callServer("f", fn({}), { FLYERBASE_ISSUER: at, FLYERBASE_AUDIENCE: "fb", FLYERBASE_FIREBASE_APP_CHECK: project }), /the Firebase project's number, not its id/);
  });
});
