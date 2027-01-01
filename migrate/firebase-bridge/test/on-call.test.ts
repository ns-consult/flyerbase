import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { generateKeyPairSync, randomBytes, sign, type KeyObject } from "node:crypto";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer as createHttpServer, type Server as HttpServer } from "node:http";
import { createServer as createNetServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, test } from "node:test";
import { fileURLToPath } from "node:url";

const bridgeRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const mainScript = path.join(bridgeRoot, "dist/src/run-function-main.js");
const bridgeNodeModules = path.join(bridgeRoot, "node_modules");

function randHex(bytes = 4): string {
  return randomBytes(bytes).toString("hex");
}

function b64url(input: string | Buffer): string {
  return Buffer.from(input).toString("base64url");
}

interface Es256Key {
  kid: string;
  privateKey: KeyObject;
  publicJwk: Record<string, unknown>;
}

function makeEs256Key(kid = `k-${randHex(3)}`): Es256Key {
  const { publicKey, privateKey } = generateKeyPairSync("ec", { namedCurve: "P-256" });
  const jwk = publicKey.export({ format: "jwk" }) as Record<string, unknown>;
  return {
    kid,
    privateKey,
    publicJwk: { ...jwk, kid, alg: "ES256", use: "sig" },
  };
}

function signEs256Jwt(key: Es256Key, claims: Record<string, unknown>, headerOverrides: Record<string, unknown> = {}): string {
  const header = { alg: "ES256", typ: "JWT", kid: key.kid, ...headerOverrides };
  const body = `${b64url(JSON.stringify(header))}.${b64url(JSON.stringify(claims))}`;
  const sig = sign("sha256", Buffer.from(body), { key: key.privateKey, dsaEncoding: "ieee-p1363" });
  return `${body}.${b64url(sig)}`;
}

function unsignedJwt(claims: Record<string, unknown>, alg = "none"): string {
  const header = { alg, typ: "JWT" };
  return `${b64url(JSON.stringify(header))}.${b64url(JSON.stringify(claims))}.`;
}

async function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = createNetServer();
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

async function startJwksServer(keys: Record<string, unknown>[], status = 200): Promise<{ url: string; close(): Promise<void> }> {
  const srv: HttpServer = createHttpServer((req, res) => {
    if (req.url === "/.well-known/jwks.json" || req.url === "/custom-jwks") {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(status === 200 ? JSON.stringify({ keys }) : JSON.stringify({ error: "boom" }));
      return;
    }
    res.writeHead(404).end();
  });
  await new Promise<void>((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(0, "127.0.0.1", () => resolve());
  });
  const addr = srv.address();
  assert.ok(addr && typeof addr !== "string");
  return {
    url: `http://127.0.0.1:${addr.port}`,
    close: () => new Promise<void>((resolve) => srv.close(() => resolve())),
  };
}

function makeAppDir(code: string): { dir: string; entry: string; cleanup(): void } {
  const dir = realpathSync(mkdtempSync(path.join(tmpdir(), "fb-oncall-")));
  writeFileSync(path.join(dir, "package.json"), JSON.stringify({ name: "oncall-test-app", type: "module" }));
  const nm = path.join(dir, "node_modules");
  mkdirSync(nm, { recursive: true });
  for (const entry of readdirSync(bridgeNodeModules)) {
    if (entry === ".bin") continue;
    symlinkSync(realpathSync(path.join(bridgeNodeModules, entry)), path.join(nm, entry));
  }
  const entry = path.join(dir, "index.js");
  writeFileSync(entry, code);
  return {
    dir,
    entry,
    cleanup() {
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

interface Runner {
  url: string;
  logs(): string;
  stop(): Promise<void>;
}

async function startRunner(entry: string, exportName: string, envExtra: Record<string, string>): Promise<Runner> {
  const port = await freePort();
  let out = "";
  const env: NodeJS.ProcessEnv = { ...process.env, PORT: String(port) };
  delete env.FLYERBASE_ISSUER;
  delete env.FLYERBASE_AUDIENCE;
  delete env.FLYERBASE_JWKS_URL;
  Object.assign(env, envExtra);

  const child: ChildProcess = spawn(process.execPath, [mainScript, entry, exportName], {
    env,
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout?.on("data", (d: Buffer) => {
    out += d.toString();
  });
  child.stderr?.on("data", (d: Buffer) => {
    out += d.toString();
  });

  const url = `http://127.0.0.1:${port}`;
  await new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`runner did not listen in time; logs:\n${out}`)), 10_000);
    const onExit = (code: number | null) => {
      clearTimeout(timer);
      reject(new Error(`runner exited early (${code}); logs:\n${out}`));
    };
    child.once("exit", onExit);
    const check = () => {
      if (out.includes("listens on port")) {
        clearTimeout(timer);
        child.off("exit", onExit);
        resolve();
        return;
      }
      setTimeout(check, 25);
    };
    check();
  });

  return {
    url,
    logs: () => out,
    async stop() {
      if (child.exitCode !== null) return;
      child.kill("SIGTERM");
      await new Promise<void>((resolve) => {
        const t = setTimeout(() => {
          child.kill("SIGKILL");
          resolve();
        }, 5_000);
        child.once("exit", () => {
          clearTimeout(t);
          resolve();
        });
      });
    },
  };
}

async function runUntilExit(entry: string, exportName: string, envExtra: Record<string, string>): Promise<{ code: number | null; out: string }> {
  const port = await freePort();
  let out = "";
  const env: NodeJS.ProcessEnv = { ...process.env, PORT: String(port) };
  delete env.FLYERBASE_ISSUER;
  delete env.FLYERBASE_AUDIENCE;
  delete env.FLYERBASE_JWKS_URL;
  Object.assign(env, envExtra);

  const child = spawn(process.execPath, [mainScript, entry, exportName], {
    env,
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout?.on("data", (d: Buffer) => {
    out += d.toString();
  });
  child.stderr?.on("data", (d: Buffer) => {
    out += d.toString();
  });
  const code = await new Promise<number | null>((resolve, reject) => {
    const t = setTimeout(() => {
      child.kill("SIGKILL");
      reject(new Error(`expected startup failure, still running; logs:\n${out}`));
    }, 10_000);
    child.once("exit", (c) => {
      clearTimeout(t);
      resolve(c);
    });
  });
  return { code, out };
}

describe("onCall callable functions", () => {
  test("demo: calls an onCall function with and without a Flyerbase token", async () => {
    const key = makeEs256Key("demo-k1");
    const jwks = await startJwksServer([key.publicJwk]);
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      export const placeOrder = onCall((request) => ({
        item: request.data?.item ?? null,
        uid: request.auth?.uid ?? null,
        role: request.auth?.token?.role ?? null,
      }));
    `);
    let runner: Runner | undefined;
    try {
      const aud = "fb-demo-dev";
      runner = await startRunner(app.entry, "placeOrder", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: aud,
      });

      const rAnon = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ data: { item: "coffee" } }),
      });
      const bAnon = await rAnon.text();
      console.log(`without token -> ${rAnon.status} ${bAnon}`);

      const now = Math.floor(Date.now() / 1000);
      const token = signEs256Jwt(key, { iss: jwks.url, aud, sub: "alice", role: "buyer", iat: now, exp: now + 300 });
      const rAuth = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${token}` },
        body: JSON.stringify({ data: { item: "coffee" } }),
      });
      const bAuth = await rAuth.text();
      console.log(`with good token -> ${rAuth.status} ${bAuth}`);

      const rBad = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${unsignedJwt({ iss: jwks.url, aud, sub: "alice", exp: now + 300 })}` },
        body: JSON.stringify({ data: { item: "coffee" } }),
      });
      const bBad = await rBad.text();
      console.log(`with unsigned token -> ${rBad.status} ${bBad}`);

      assert.equal(rAnon.status, 200);
      assert.deepEqual(JSON.parse(bAnon), { result: { item: "coffee", uid: null, role: null } });
      assert.equal(rAuth.status, 200);
      assert.deepEqual(JSON.parse(bAuth), { result: { item: "coffee", uid: "alice", role: "buyer" } });
      assert.equal(rBad.status, 401);
      assert.equal((JSON.parse(bBad) as { error: { status: string } }).error.status, "UNAUTHENTICATED");
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("calls one of the 1st generation, whose caller is nobody but the token's", async () => {
    const key = makeEs256Key("first-k1");
    const jwks = await startJwksServer([key.publicJwk]);
    const app = makeAppDir(`
      import { https } from "firebase-functions/v1";
      export const placeOrder = https.onCall((data, context) => ({ item: data.item, uid: context.auth?.uid ?? null }));
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "placeOrder", { FLYERBASE_ISSUER: jwks.url, FLYERBASE_AUDIENCE: "fb-demo-dev" });
      const call = async (headers: Record<string, string>) => {
        const r = await fetch(runner!.url, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify({ data: { item: "tea" } }) });
        return [r.status, ((await r.json()) as { result?: unknown }).result];
      };
      const claims = { iss: jwks.url, aud: "fb-demo-dev", sub: "alice", exp: Math.floor(Date.now() / 1000) + 300 };
      assert.deepEqual(await call({ authorization: `Bearer ${signEs256Jwt(key, claims)}` }), [200, { item: "tea", uid: "alice" }]);
      assert.deepEqual(await call({ authorization: `Bearer ${unsignedJwt(claims)}` }), [401, undefined]);
      // The Firebase emulator's ways to say who calls, which only the 1st generation reads.
      assert.deepEqual(await call({ "x-callable-context-auth": encodeURIComponent(JSON.stringify({ uid: "mallory", token: {} })) }), [200, { item: "tea", uid: null }]);
      assert.deepEqual(await call({ "x-original-auth": `Bearer ${unsignedJwt(claims)}` }), [200, { item: "tea", uid: null }]);
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("verifies token signature, exp, iss, aud, JWKS URL, and hides tokens from logs and responses", async () => {
    const goodKey = makeEs256Key(`good-${randHex(3)}`);
    const otherKey = makeEs256Key(`other-${randHex(3)}`);
    const jwks = await startJwksServer([goodKey.publicJwk]);
    const issuer = `https://auth.${randHex(3)}.test`;
    const audience = `fb-${randHex(3)}-dev`;
    const uid = `u_${randHex(4)}`;
    const org = `org_${randHex(4)}`;
    const customHdr = `hdr_${randHex(4)}`;

    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      let calls = 0;
      export const inspectCall = onCall((request) => {
        calls++;
        const hdr = (k) => typeof request.rawRequest?.header === "function"
          ? request.rawRequest.header(k)
          : request.rawRequest?.headers?.[k.toLowerCase()];
        return {
          calls,
          hasAuth: request.auth !== undefined,
          uid: request.auth?.uid ?? null,
          org: request.auth?.token?.org ?? null,
          origin: hdr("origin") ?? null,
          custom: hdr("x-custom-test") ?? null,
          echo: request.data,
        };
      });
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "inspectCall", {
        FLYERBASE_ISSUER: issuer,
        FLYERBASE_AUDIENCE: audience,
        FLYERBASE_JWKS_URL: `${jwks.url}/custom-jwks`,
      });

      const now = Math.floor(Date.now() / 1000);
      const baseClaims = { iss: issuer, aud: audience, sub: uid, org, iat: now - 5, exp: now + 300 };

      // Bad tokens must all return 401 UNAUTHENTICATED without invoking the handler.
      const badCases: [string, string][] = [
        ["alg=none", `Bearer ${unsignedJwt({ ...baseClaims, sentinel: `tok-none-${randHex(4)}` }, "none")}`],
        ["empty sig", `Bearer ${unsignedJwt({ ...baseClaims, sentinel: `tok-empty-${randHex(4)}` }, "ES256")}`],
        ["wrong key", `Bearer ${signEs256Jwt(otherKey, { ...baseClaims, sentinel: `tok-wrongkey-${randHex(4)}` }, { kid: goodKey.kid })}`],
        ["unknown kid", `Bearer ${signEs256Jwt(goodKey, { ...baseClaims, sentinel: `tok-unkkid-${randHex(4)}` }, { kid: "no-such-kid" })}`],
        ["expired", `Bearer ${signEs256Jwt(goodKey, { ...baseClaims, exp: now - 60, sentinel: `tok-exp-${randHex(4)}` })}`],
        ["wrong issuer", `Bearer ${signEs256Jwt(goodKey, { ...baseClaims, iss: "https://other.issuer.test", sentinel: `tok-iss-${randHex(4)}` })}`],
        ["wrong audience", `Bearer ${signEs256Jwt(goodKey, { ...baseClaims, aud: "wrong-aud", sentinel: `tok-aud-${randHex(4)}` })}`],
        ["malformed", `Bearer not.a.jwt.${randHex(4)}`],
        ["non-bearer", `Basic secret-${randHex(4)}`],
      ];

      const sentinels: string[] = [];
      for (const [label, authHeader] of badCases) {
        const rawTok = authHeader.split(" ")[1] ?? authHeader;
        sentinels.push(rawTok);
        const res: Response = await fetch(runner.url, {
          method: "POST",
          headers: { "content-type": "application/json", authorization: authHeader },
          body: JSON.stringify({ data: { case: label } }),
        });
        const text = await res.text();
        assert.equal(res.status, 401, `${label}: want 401, got ${res.status} ${text}`);
        assert.equal((JSON.parse(text) as { error: { status: string } }).error.status, "UNAUTHENTICATED", `${label}: want UNAUTHENTICATED`);
        assert.ok(!text.includes(rawTok), `${label}: response leaked token`);
      }

      // Good token reaches handler with calls === 1 (confirming none of the bad calls ran it).
      const goodToken = signEs256Jwt(goodKey, baseClaims);
      sentinels.push(goodToken);
      const resGood = await fetch(runner.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          authorization: `Bearer ${goodToken}`,
          origin: "https://client.example",
          "x-custom-test": customHdr,
        },
        body: JSON.stringify({ data: { n: 7 } }),
      });
      const bodyGood = await resGood.text();
      assert.equal(resGood.status, 200, `good token failed: ${resGood.status} ${bodyGood}`);
      assert.deepEqual(JSON.parse(bodyGood), {
        result: {
          calls: 1,
          hasAuth: true,
          uid,
          org,
          origin: "https://client.example",
          custom: customHdr,
          echo: { n: 7 },
        },
      });
      assert.ok(!bodyGood.includes(goodToken), "good response leaked token");

      // Unauthenticated call reaches handler without request.auth.
      const resAnon = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ data: { n: 8 } }),
      });
      assert.equal(resAnon.status, 200);
      const anonResult = (await resAnon.json()) as { result: { calls: number; hasAuth: boolean; uid: string | null } };
      assert.equal(anonResult.result.calls, 2);
      assert.equal(anonResult.result.hasAuth, false);
      assert.equal(anonResult.result.uid, null);

      const logs = runner.logs();
      for (const s of sentinels) {
        assert.ok(!logs.includes(s), `runner logs leaked token ${s.slice(0, 12)}...`);
      }
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("returns 503 UNAVAILABLE when JWKS cannot be fetched", async () => {
    const key = makeEs256Key("unavail-k1");
    const brokenJwks = await startJwksServer([], 500);
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      let calls = 0;
      export const ping = onCall(() => ({ calls: ++calls }));
    `);
    let runner: Runner | undefined;
    try {
      const issuer = "https://auth.down.test";
      const audience = "fb-down-dev";
      runner = await startRunner(app.entry, "ping", {
        FLYERBASE_ISSUER: issuer,
        FLYERBASE_AUDIENCE: audience,
        FLYERBASE_JWKS_URL: `${brokenJwks.url}/custom-jwks`,
      });
      const now = Math.floor(Date.now() / 1000);
      const tok = signEs256Jwt(key, { iss: issuer, aud: audience, sub: "bob", exp: now + 300 });
      const res = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tok}` },
        body: JSON.stringify({ data: {} }),
      });
      const text = await res.text();
      assert.equal(res.status, 503, `want 503, got ${res.status} ${text}`);
      assert.equal((JSON.parse(text) as { error: { status: string } }).error.status, "UNAVAILABLE");
      assert.ok(!text.includes(tok), "503 response leaked token");

      // Unauthenticated call still works and confirms the failed call did not run the handler.
      const rAnon = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(rAnon.status, 200);
      assert.deepEqual(await rAnon.json(), { result: { calls: 1 } });
      assert.ok(!runner.logs().includes(tok), "runner logs leaked token");
    } finally {
      await runner?.stop();
      await brokenJwks.close();
      app.cleanup();
    }
  });

  test("preserves HttpsError details and hides unexpected errors as INTERNAL in response while logging them", async () => {
    const key = makeEs256Key("err-k1");
    const jwks = await startJwksServer([key.publicJwk]);
    const secret = `internal-secret-${randHex(6)}`;
    const app = makeAppDir(`
      import { onCall, HttpsError } from "firebase-functions/v2/https";
      export const fail = onCall((request) => {
        if (request.data?.kind === "https") {
          throw new HttpsError("permission-denied", "tier too low", { required: "pro", code: 42 });
        }
        throw new Error(${JSON.stringify(secret)});
      });
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "fail", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: "fb-err-dev",
      });

      const rHttps = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ data: { kind: "https" } }),
      });
      const bHttps = (await rHttps.json()) as { error: { status: string; message: string; details: unknown } };
      assert.equal(rHttps.status, 403);
      assert.equal(bHttps.error.status, "PERMISSION_DENIED");
      assert.equal(bHttps.error.message, "tier too low");
      assert.deepEqual(bHttps.error.details, { required: "pro", code: 42 });

      const rInt = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ data: { kind: "boom" } }),
      });
      const tInt = await rInt.text();
      assert.equal(rInt.status, 500);
      const bInt = JSON.parse(tInt) as { error: { status: string; details?: unknown } };
      assert.equal(bInt.error.status, "INTERNAL");
      assert.ok(!tInt.includes(secret), `unexpected error leaked secret into response: ${tInt}`);
      assert.equal(bInt.error.details, undefined);

      // Give stdout/stderr pipe a brief moment to flush.
      await new Promise((r) => setTimeout(r, 100));
      assert.ok(runner.logs().includes(secret), `unexpected error was not logged; logs:\n${runner.logs()}`);
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("answers CORS preflight as the function specifies and ignores App Check", async () => {
    const key = makeEs256Key("cors-k1");
    const jwks = await startJwksServer([key.publicJwk]);
    const aud = "fb-cors-dev";
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      let enforcedCalls = 0;
      export const withCors = onCall({ cors: ["https://allowed.example"] }, (request) => ({
        hasApp: request.app !== undefined,
        uid: request.auth?.uid ?? null,
      }));
      export const withAppCheck = onCall({ enforceAppCheck: true }, () => ({
        calls: ++enforcedCalls,
      }));
    `);
    let rCors: Runner | undefined;
    let rAppCheck: Runner | undefined;
    try {
      rCors = await startRunner(app.entry, "withCors", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: aud,
      });

      const preOk = await fetch(rCors.url, {
        method: "OPTIONS",
        headers: { origin: "https://allowed.example", "access-control-request-method": "POST" },
      });
      assert.equal(preOk.status, 204);
      assert.equal(preOk.headers.get("access-control-allow-origin"), "https://allowed.example");

      const preDeny = await fetch(rCors.url, {
        method: "OPTIONS",
        headers: { origin: "https://evil.example", "access-control-request-method": "POST" },
      });
      assert.notEqual(preDeny.headers.get("access-control-allow-origin"), "https://evil.example");
      assert.notEqual(preDeny.headers.get("access-control-allow-origin"), "*");

      const now = Math.floor(Date.now() / 1000);
      const tok = signEs256Jwt(key, { iss: jwks.url, aud, sub: "carol", exp: now + 300 });
      const appCheckHeader = `appcheck-${randHex(6)}`;
      const resPost = await fetch(rCors.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          origin: "https://allowed.example",
          authorization: `Bearer ${tok}`,
          "x-firebase-appcheck": appCheckHeader,
        },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(resPost.status, 200);
      assert.deepEqual(await resPost.json(), { result: { hasApp: false, uid: "carol" } });

      rAppCheck = await startRunner(app.entry, "withAppCheck", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: aud,
      });
      const resEnforced = await fetch(rAppCheck.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          authorization: `Bearer ${tok}`,
          "x-firebase-appcheck": appCheckHeader,
        },
        body: JSON.stringify({ data: {} }),
      });
      const bodyEnforced = await resEnforced.text();
      assert.equal(resEnforced.status, 401, `enforceAppCheck should refuse every call, got ${resEnforced.status} ${bodyEnforced}`);
      assert.equal((JSON.parse(bodyEnforced) as { error: { status: string } }).error.status, "UNAUTHENTICATED");
    } finally {
      await rCors?.stop();
      await rAppCheck?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("requires FLYERBASE_ISSUER and FLYERBASE_AUDIENCE at startup for onCall only, and docs mention App Check", async () => {
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      import { onDocumentCreated } from "firebase-functions/v2/firestore";
      export const myCall = onCall(() => ({ ok: true }));
      export const myDoc = onDocumentCreated("orders/{id}", () => {});
    `);
    let docRunner: Runner | undefined;
    try {
      const noIssuer = await runUntilExit(app.entry, "myCall", { FLYERBASE_AUDIENCE: "fb-demo-dev" });
      assert.notEqual(noIssuer.code, 0, "missing FLYERBASE_ISSUER must exit non-zero");
      assert.match(noIssuer.out, /FLYERBASE_ISSUER/i);

      const noAud = await runUntilExit(app.entry, "myCall", { FLYERBASE_ISSUER: "https://auth.example.test" });
      assert.notEqual(noAud.code, 0, "missing FLYERBASE_AUDIENCE must exit non-zero");
      assert.match(noAud.out, /FLYERBASE_AUDIENCE/i);

      // Existing onDocumentCreated still starts and works without FLYERBASE_ISSUER / FLYERBASE_AUDIENCE.
      docRunner = await startRunner(app.entry, "myDoc", {});
      const rDoc = await fetch(docRunner.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "ce-id": "ev-1",
          "ce-type": "dev.flyerbase.document.v1.created",
          "ce-source": "//flyerbase/projects/demo/envs/dev",
          "ce-subject": "documents/orders/o1",
          "ce-time": "2026-01-01T00:00:00Z",
        },
        body: JSON.stringify({ new: { total: 10 } }),
      });
      assert.equal(rDoc.status, 204);

      const readme = readFileSync(path.join(bridgeRoot, "README.md"), "utf8");
      assert.ok(readme.includes("onCall"), "migrate/firebase-bridge/README.md must document onCall");
      assert.match(readme, /App Check/i, "migrate/firebase-bridge/README.md must note that App Check is not verified");
    } finally {
      await docRunner?.stop();
      app.cleanup();
    }
  });

  test("accepts aud as an array and rejects missing exp or sub", async () => {
    const key = makeEs256Key(`aud-${randHex(3)}`);
    const jwks = await startJwksServer([key.publicJwk]);
    const aud = `fb-${randHex(3)}-prod`;
    const uid = `u_${randHex(4)}`;
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      let calls = 0;
      export const checkClaims = onCall((request) => ({
        calls: ++calls,
        uid: request.auth?.uid ?? null,
      }));
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "checkClaims", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: aud,
      });
      const now = Math.floor(Date.now() / 1000);

      // 1. aud as single-element array (what Flyerbase Auth API issues).
      const tokArr1 = signEs256Jwt(key, { iss: jwks.url, aud: [aud], sub: uid, iat: now, exp: now + 300 });
      const r1 = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tokArr1}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(r1.status, 200, `aud: [aud] must be accepted, got ${r1.status} ${await r1.clone().text()}`);
      assert.deepEqual(await r1.json(), { result: { calls: 1, uid } });

      // 2. aud as multi-element array containing audience.
      const tokArr2 = signEs256Jwt(key, { iss: jwks.url, aud: ["other-aud", aud], sub: uid, iat: now, exp: now + 300 });
      const r2 = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tokArr2}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(r2.status, 200, `aud: ["other", aud] must be accepted, got ${r2.status}`);
      assert.deepEqual(await r2.json(), { result: { calls: 2, uid } });

      // 3. aud array lacking audience, missing exp, missing sub -> all 401 UNAUTHENTICATED.
      const badTokens: [string, string][] = [
        ["aud array without target", signEs256Jwt(key, { iss: jwks.url, aud: ["other-1", "other-2"], sub: uid, iat: now, exp: now + 300 })],
        ["missing exp", signEs256Jwt(key, { iss: jwks.url, aud: [aud], sub: uid, iat: now })],
        ["missing sub", signEs256Jwt(key, { iss: jwks.url, aud: [aud], iat: now, exp: now + 300 })],
      ];
      for (const [label, tok] of badTokens) {
        const res: Response = await fetch(runner.url, {
          method: "POST",
          headers: { "content-type": "application/json", authorization: `Bearer ${tok}` },
          body: JSON.stringify({ data: {} }),
        });
        const text = await res.text();
        assert.equal(res.status, 401, `${label}: want 401, got ${res.status} ${text}`);
        assert.equal((JSON.parse(text) as { error: { status: string } }).error.status, "UNAUTHENTICATED");
      }

      // Confirm none of the 4 bad calls ran the handler.
      const rAfter = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tokArr1}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(rAfter.status, 200);
      assert.deepEqual(await rAfter.json(), { result: { calls: 3, uid } });
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });

  test("includes CORS headers on 401 and 503 refusals and rejects JWT-shaped App Check headers", async () => {
    const key = makeEs256Key(`cors-ref-${randHex(3)}`);
    let jwksStatus = 200;
    const jwksSrv: HttpServer = createHttpServer((req, res) => {
      if (req.url === "/.well-known/jwks.json") {
        res.writeHead(jwksStatus, { "content-type": "application/json" });
        res.end(jwksStatus === 200 ? JSON.stringify({ keys: [key.publicJwk] }) : JSON.stringify({ error: "down" }));
        return;
      }
      res.writeHead(404).end();
    });
    await new Promise<void>((resolve, reject) => {
      jwksSrv.once("error", reject);
      jwksSrv.listen(0, "127.0.0.1", () => resolve());
    });
    const jwksAddr = jwksSrv.address();
    assert.ok(jwksAddr && typeof jwksAddr !== "string");
    const jwksUrl = `http://127.0.0.1:${jwksAddr.port}`;

    const aud = `fb-${randHex(3)}-cors`;
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      export const corsFn = onCall({ cors: ["https://allowed.example"] }, (request) => ({
        hasApp: request.app !== undefined,
        uid: request.auth?.uid ?? null,
      }));
      export const strictAppCheck = onCall({ cors: ["https://allowed.example"], enforceAppCheck: true }, () => ({
        ok: true,
      }));
    `);
    let rCors: Runner | undefined;
    let rStrict: Runner | undefined;
    try {
      rCors = await startRunner(app.entry, "corsFn", {
        FLYERBASE_ISSUER: jwksUrl,
        FLYERBASE_AUDIENCE: aud,
      });
      const now = Math.floor(Date.now() / 1000);
      const badTok = unsignedJwt({ iss: jwksUrl, aud: [aud], sub: "eve", exp: now + 300 });

      // 401 with allowed origin must include Access-Control-Allow-Origin.
      const r401Ok = await fetch(rCors.url, {
        method: "POST",
        headers: { "content-type": "application/json", origin: "https://allowed.example", authorization: `Bearer ${badTok}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(r401Ok.status, 401);
      assert.equal(r401Ok.headers.get("access-control-allow-origin"), "https://allowed.example");

      // 401 with disallowed origin must NOT include Access-Control-Allow-Origin.
      const r401Bad = await fetch(rCors.url, {
        method: "POST",
        headers: { "content-type": "application/json", origin: "https://evil.example", authorization: `Bearer ${badTok}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(r401Bad.status, 401);
      assert.notEqual(r401Bad.headers.get("access-control-allow-origin"), "https://evil.example");
      assert.notEqual(r401Bad.headers.get("access-control-allow-origin"), "*");

      // 503 when JWKS is down: use a fresh runner with a broken JWKS endpoint so cached keys don't mask 503.
      const downJwks = await startJwksServer([], 500);
      let rCorsDown: Runner | undefined;
      try {
        rCorsDown = await startRunner(app.entry, "corsFn", {
          FLYERBASE_ISSUER: downJwks.url,
          FLYERBASE_AUDIENCE: aud,
        });
        const downTok = signEs256Jwt(key, { iss: downJwks.url, aud: [aud], sub: "alice", iat: now, exp: now + 300 });
        const r503Ok = await fetch(rCorsDown.url, {
          method: "POST",
          headers: { "content-type": "application/json", origin: "https://allowed.example", authorization: `Bearer ${downTok}` },
          body: JSON.stringify({ data: {} }),
        });
        assert.equal(r503Ok.status, 503);
        assert.equal(r503Ok.headers.get("access-control-allow-origin"), "https://allowed.example");

        const r503Bad = await fetch(rCorsDown.url, {
          method: "POST",
          headers: { "content-type": "application/json", origin: "https://evil.example", authorization: `Bearer ${downTok}` },
          body: JSON.stringify({ data: {} }),
        });
        assert.equal(r503Bad.status, 503);
        assert.notEqual(r503Bad.headers.get("access-control-allow-origin"), "https://evil.example");
        assert.notEqual(r503Bad.headers.get("access-control-allow-origin"), "*");
      } finally {
        await rCorsDown?.stop();
        await downJwks.close();
      }

      // JWT-shaped X-Firebase-AppCheck must still be ignored (request.app empty, enforceAppCheck refuses).
      const goodTok = signEs256Jwt(key, { iss: jwksUrl, aud: [aud], sub: "alice", iat: now, exp: now + 300 });
      const forgedAppCheckJwt = unsignedJwt({ sub: "1:123456:web:abcdef", aud: ["projects/demo"], exp: now + 300 }, "RS256");
      const rNormal = await fetch(rCors.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          origin: "https://allowed.example",
          authorization: `Bearer ${goodTok}`,
          "x-firebase-appcheck": forgedAppCheckJwt,
        },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(rNormal.status, 200);
      assert.deepEqual(await rNormal.json(), { result: { hasApp: false, uid: "alice" } });

      rStrict = await startRunner(app.entry, "strictAppCheck", {
        FLYERBASE_ISSUER: jwksUrl,
        FLYERBASE_AUDIENCE: aud,
      });
      const rStrictRes = await fetch(rStrict.url, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          origin: "https://allowed.example",
          authorization: `Bearer ${goodTok}`,
          "x-firebase-appcheck": forgedAppCheckJwt,
        },
        body: JSON.stringify({ data: {} }),
      });
      const strictBody = await rStrictRes.text();
      assert.equal(rStrictRes.status, 401, `enforceAppCheck must refuse JWT-shaped App Check header, got ${rStrictRes.status} ${strictBody}`);
      assert.equal((JSON.parse(strictBody) as { error: { status: string } }).error.status, "UNAUTHENTICATED");
    } finally {
      await rCors?.stop();
      await rStrict?.stop();
      await new Promise<void>((resolve) => jwksSrv.close(() => resolve()));
      app.cleanup();
    }
  });

  test("refreshes JWKS on key rotation and recovers after an outage", async () => {
    const key1 = makeEs256Key(`rot1-${randHex(3)}`);
    const key2 = makeEs256Key(`rot2-${randHex(3)}`);
    let currentKeys: Record<string, unknown>[] = [];
    let currentStatus = 500;

    const jwksSrv: HttpServer = createHttpServer((req, res) => {
      if (req.url === "/.well-known/jwks.json") {
        res.writeHead(currentStatus, { "content-type": "application/json" });
        res.end(currentStatus === 200 ? JSON.stringify({ keys: currentKeys }) : JSON.stringify({ error: "outage" }));
        return;
      }
      res.writeHead(404).end();
    });
    await new Promise<void>((resolve, reject) => {
      jwksSrv.once("error", reject);
      jwksSrv.listen(0, "127.0.0.1", () => resolve());
    });
    const addr = jwksSrv.address();
    assert.ok(addr && typeof addr !== "string");
    const jwksUrl = `http://127.0.0.1:${addr.port}`;

    const aud = `fb-${randHex(3)}-rot`;
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      export const who = onCall((request) => ({ uid: request.auth?.uid ?? null }));
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "who", {
        FLYERBASE_ISSUER: jwksUrl,
        FLYERBASE_AUDIENCE: aud,
      });
      const now = Math.floor(Date.now() / 1000);
      const tok1 = signEs256Jwt(key1, { iss: jwksUrl, aud: [aud], sub: "u1", iat: now, exp: now + 300 });
      const tok2 = signEs256Jwt(key2, { iss: jwksUrl, aud: [aud], sub: "u2", iat: now, exp: now + 300 });

      // 1. Outage initially -> 503 UNAVAILABLE.
      const rDown = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tok1}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(rDown.status, 503);

      // 2. Outage ends with key1 -> 200.
      currentStatus = 200;
      currentKeys = [key1.publicJwk];
      const r1 = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${tok1}` },
        body: JSON.stringify({ data: {} }),
      });
      assert.equal(r1.status, 200, `after outage ends, key1 must succeed, got ${r1.status}`);
      assert.deepEqual(await r1.json(), { result: { uid: "u1" } });

      // 3. Key rotation adds key2 -> tok2 must succeed after refetching JWKS (allowing a short cooldown).
      currentKeys = [key1.publicJwk, key2.publicJwk];
      let r2Status = 0;
      let r2Body = "";
      const deadline = Date.now() + 5_000;
      while (Date.now() < deadline) {
        const r2 = await fetch(runner.url, {
          method: "POST",
          headers: { "content-type": "application/json", authorization: `Bearer ${tok2}` },
          body: JSON.stringify({ data: {} }),
        });
        r2Status = r2.status;
        r2Body = await r2.text();
        if (r2Status === 200) break;
        await new Promise((r) => setTimeout(r, 250));
      }
      assert.equal(r2Status, 200, `rotated key2 must be accepted within 5s, got ${r2Status} ${r2Body}`);
      assert.deepEqual(JSON.parse(r2Body), { result: { uid: "u2" } });
    } finally {
      await runner?.stop();
      await new Promise<void>((resolve) => jwksSrv.close(() => resolve()));
      app.cleanup();
    }
  });

  test("isolates concurrent callers and accepts 1 MB payloads", async () => {
    const key = makeEs256Key(`conc-${randHex(3)}`);
    const jwks = await startJwksServer([key.publicJwk]);
    const aud = `fb-${randHex(3)}-conc`;
    const app = makeAppDir(`
      import { onCall } from "firebase-functions/v2/https";
      export const slowEcho = onCall(async (request) => {
        await new Promise((r) => setTimeout(r, 25));
        const payload = typeof request.data?.blob === "string" ? request.data.blob : "";
        return {
          uid: request.auth?.uid ?? null,
          item: request.data?.item ?? null,
          blobLen: payload.length,
          blobHead: payload.slice(0, 8),
          blobTail: payload.slice(-8),
        };
      });
    `);
    let runner: Runner | undefined;
    try {
      runner = await startRunner(app.entry, "slowEcho", {
        FLYERBASE_ISSUER: jwks.url,
        FLYERBASE_AUDIENCE: aud,
      });
      const now = Math.floor(Date.now() / 1000);

      // 20 concurrent calls with distinct uids and items.
      const results = await Promise.all(
        Array.from({ length: 20 }, async (_, i) => {
          const uid = `user-${i}-${randHex(3)}`;
          const item = `item-${i}-${randHex(3)}`;
          const tok = signEs256Jwt(key, { iss: jwks.url, aud: [aud], sub: uid, iat: now, exp: now + 300 });
          const res = await fetch(runner!.url, {
            method: "POST",
            headers: { "content-type": "application/json", authorization: `Bearer ${tok}` },
            body: JSON.stringify({ data: { item } }),
          });
          assert.equal(res.status, 200, `concurrent call ${i} got ${res.status}`);
          const body = (await res.json()) as { result: { uid: string | null; item: string | null } };
          return { wantUid: uid, wantItem: item, gotUid: body.result.uid, gotItem: body.result.item };
        }),
      );
      for (const r of results) {
        assert.equal(r.gotUid, r.wantUid, `caller mix-up: got ${r.gotUid}, want ${r.wantUid}`);
        assert.equal(r.gotItem, r.wantItem, `payload mix-up: got ${r.gotItem}, want ${r.wantItem}`);
      }

      // 1 MB payload must succeed (Firebase allows up to 10 MB, not express's 100 kB default).
      const head = randHex(4);
      const tail = randHex(4);
      const bigBlob = head + "a".repeat(1024 * 1024 - 16) + tail;
      const bigTok = signEs256Jwt(key, { iss: jwks.url, aud: [aud], sub: "big-user", iat: now, exp: now + 300 });
      const rBig = await fetch(runner.url, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${bigTok}` },
        body: JSON.stringify({ data: { item: "big", blob: bigBlob } }),
      });
      assert.equal(rBig.status, 200, `1 MB payload must succeed, got ${rBig.status}`);
      assert.deepEqual(await rBig.json(), {
        result: { uid: "big-user", item: "big", blobLen: 1024 * 1024, blobHead: head, blobTail: tail },
      });
    } finally {
      await runner?.stop();
      await jwks.close();
      app.cleanup();
    }
  });
});
