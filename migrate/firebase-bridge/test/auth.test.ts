// verifyIdToken: which tokens it takes, and where their facts are.

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { generateKeyPairSync, sign } from "node:crypto";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { TokenError, verifyIdToken } from "../src/auth.js";

const ours = { alg: "ES256", ...generateKeyPairSync("ec", { namedCurve: "P-256" }) };
const google = { alg: "RS256", ...generateKeyPairSync("rsa", { modulusLength: 2048 }) };
function token(key: typeof ours | typeof google, claims: object): string {
  const body = [{ alg: key.alg, kid: "k" }, claims].map((p) => Buffer.from(JSON.stringify(p)).toString("base64url")).join(".");
  return `${body}.${sign("sha256", Buffer.from(body), { key: key.privateKey, dsaEncoding: "ieee-p1363" }).toString("base64url")}`;
}
const now = Math.floor(Date.now() / 1000);
let issuer: string;
let down = false;
const server = createServer((req, res) => {
  const key = req.url === "/google" ? google : ours;
  res.writeHead(down ? 500 : 200).end(JSON.stringify({ keys: [{ ...key.publicKey.export({ format: "jwk" }), kid: "k" }] }));
});
before(async () => {
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  issuer = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
});
after(() => void server.close());
const own = (claims: object) => token(ours, { iss: issuer, aud: "fb", sub: "ana", kind: "user", exp: now + 600, ...claims });
const firebases = (claims: object = {}) =>
  token(google, { iss: "https://securetoken.google.com/acme", aud: "acme", sub: "bob", user_id: "bob", iat: now, auth_time: now, exp: now + 600, firebase: { sign_in_provider: "google.com" }, admin: true, ...claims });
const code = (c: string) => (err: unknown) => err instanceof TokenError && err.code === c && !err.message.includes("eyJ");

describe("verifyIdToken", () => {
  test("says what is missing, and can be asked again once it is there", async () => {
    delete process.env.FLYERBASE_ISSUER;
    delete process.env.FLYERBASE_AUDIENCE;
    await assert.rejects(verifyIdToken(own({})), /verifyIdToken needs FLYERBASE_ISSUER and FLYERBASE_AUDIENCE/);
    Object.assign(process.env, { FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: "fb", FLYERBASE_FIREBASE_PROJECT: "acme", FLYERBASE_FIREBASE_JWKS_URL: `${issuer}/google` });
    down = true;
    await assert.rejects(verifyIdToken(own({})), code("auth/keys-unavailable"));
    down = false;
    assert.equal((await verifyIdToken(own({}))).uid, "ana");
  });

  test("has a person's facts where Firebase has them, for both tokens", async () => {
    const a = await verifyIdToken(own({ email: "ana@example.com", email_verified: true, sign_in_provider: "saml.acme", sign_in_sub: "a7", claims: { admin: true, email: "x@example.com", sub: "x", uid: "x" } }));
    assert.deepEqual([a.uid, a.sub, a.user_id, a.admin, a.email, a.claims], ["ana", "ana", "ana", true, "ana@example.com", undefined]);
    assert.deepEqual(a.firebase, { sign_in_provider: "saml.acme", identities: { "saml.acme": ["a7"] } });
    const b = await verifyIdToken(firebases());
    assert.deepEqual([b.uid, b.sub, b.user_id, b.admin, b.firebase], ["bob", "bob", "bob", true, { sign_in_provider: "google.com" }]);
  });

  test("refuses every other token", async () => {
    await assert.rejects(verifyIdToken(own({ exp: now - 60 })), code("auth/id-token-expired"));
    await assert.rejects(verifyIdToken(firebases({ exp: now - 60 })), code("auth/id-token-expired"));
    for (const t of ["", "x", undefined as unknown as string, own({ kind: "agent" }), own({ kind: "workload" }), own({ kind: undefined }), own({ aud: "fb-other" }), firebases({ aud: "other" }),
      token(google, { iss: issuer, aud: "fb", sub: "ana", kind: "user", exp: now + 600 }), token(ours, { iss: "https://securetoken.google.com/acme", aud: "acme", sub: "bob", iat: now, auth_time: now, exp: now + 600 })]) {
      await assert.rejects(verifyIdToken(t), code("auth/argument-error"));
    }
  });

  test("doesn't pretend to know who was signed out since", async () => {
    await assert.rejects((verifyIdToken as (t: string, revoked: boolean) => Promise<unknown>)(own({}), true), /checkRevoked isn't there/);
  });

  test("can be imported and required by its name", () => {
    const kit = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
    for (const args of [["--input-type=module", "-e", 'import { verifyIdToken } from "@flyerbase/firebase-bridge/auth"; console.log(typeof verifyIdToken)'], ["-e", 'console.log(typeof require("@flyerbase/firebase-bridge/auth").verifyIdToken)']]) {
      assert.match(execFileSync(process.execPath, args, { cwd: kit, encoding: "utf8" }), /function/);
    }
  });
});
