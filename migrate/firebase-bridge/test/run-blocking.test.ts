// Blocking functions, run as hooks of Flyerbase's Auth API, and the 2nd generation's functions of users.
// FIRST_GEN_FROM=/a/folder/with/its/node_modules runs it against another version of firebase-functions.

import assert from "node:assert/strict";
import type { Server } from "node:http";
import { createRequire } from "node:module";
import type { AddressInfo } from "node:net";
import { after, describe, test } from "node:test";
import { codebase } from "../src/codebase.js";
import { blocking, blockingServer } from "../src/run-blocking.js";
import { functionServer, runnable } from "../src/run-function.js";

process.env.GCLOUD_PROJECT = "demo";
const require = createRequire(process.env.FIRST_GEN_FROM ? `${process.env.FIRST_GEN_FROM}/x.js` : import.meta.url);
// eslint-disable-next-line @typescript-eslint/no-explicit-any
type Any = any;
const identity = require("firebase-functions/v2/identity") as typeof import("firebase-functions/v2/identity");
const { onInit } = require("firebase-functions/v2") as typeof import("firebase-functions/v2");
const { auth } = ((): Any => {
  try {
    return require("firebase-functions/v1");
  } catch {
    return require("firebase-functions");
  }
})() as typeof import("firebase-functions/v1");

let inits = 0;
onInit?.(() => void inits++); // not in version 3
let heard: Any[] = [];
let answer: (...args: Any[]) => unknown = () => undefined;
const handler = (...args: Any[]) => {
  heard = args;
  return answer(...args) as Any;
};
const app = {
  created: identity.beforeUserCreated(handler),
  signedIn: identity.beforeUserSignedIn({ minInstances: 1 }, handler),
  oldCreated: auth.user().beforeCreate(handler),
  oldSignedIn: auth.user().beforeSignIn(handler),
};
const servers: Server[] = [];
after(() => servers.forEach((s) => s.close()));
async function post(server: Server, body: unknown, headers: Record<string, string> = {}): Promise<{ status: number; body: Any }> {
  servers.push(server);
  await new Promise<void>((done) => void server.listen(0, done));
  const res = await fetch(`http://127.0.0.1:${(server.address() as AddressInfo).port}/`, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: JSON.stringify(body) });
  const text = await res.text();
  return { status: res.status, body: text && res.headers.get("content-type") === "application/json" ? JSON.parse(text) : text };
}
const request = (hook: string) => ({
  hook, project: "demo", env: "dev",
  user: { uid: "ana", anonymous: false, email: "ana@acme.example", emailVerified: true, createdAt: "2026-01-02T03:04:05Z", roles: ["editor"], claims: { plan: "free" }, providers: [{ issuer: "https://accounts.google.com", sub: "g-1" }] },
  provider: { issuer: "https://accounts.google.com", sub: "g-1" },
  signIn: { provider: "saml.acme", sub: "ana@acme.example", attributes: { department: "Fireworks" } },
});
const hookOf = (name: keyof typeof app) => (name.toLowerCase().endsWith("created") ? "beforeUserCreated" : "beforeUserSignedIn");
const call = (name: keyof typeof app, as: (...args: Any[]) => unknown, caller: object = {}) => {
  answer = as;
  return post(blockingServer(name, blocking(name, app[name])!), { ...request(hookOf(name)), ...caller });
};

describe("a blocking function", () => {
  test("hears of the user and the sign-in, in both generations", async () => {
    for (const name of Object.keys(app) as (keyof typeof app)[]) {
      const { status, body } = await call(name, () => undefined);
      assert.deepEqual([status, body], [200, {}]);
      const [user, context] = name.startsWith("old") ? heard : [heard[0].data, heard[0]];
      assert.deepEqual([user.uid, user.email, user.emailVerified, user.disabled, user.customClaims], ["ana", "ana@acme.example", true, false, { plan: "free", roles: ["editor"] }]);
      assert.equal(user.metadata.creationTime, "Fri, 02 Jan 2026 03:04:05 GMT");
      assert.deepEqual(user.providerData, [{ providerId: "google.com", uid: "g-1" }]);
      assert.equal(context.eventType, `providers/cloud.auth/eventTypes/user.${hookOf(name) === "beforeUserCreated" ? "beforeCreate" : "beforeSignIn"}:saml.acme`);
      assert.deepEqual(context.credential.claims, { department: "Fireworks" });
      assert.deepEqual([context.additionalUserInfo.providerId, context.additionalUserInfo.isNewUser], ["saml.acme", hookOf(name) === "beforeUserCreated"]);
      JSON.stringify(heard); // as for a log
    }
    if (onInit as unknown) assert.ok(inits > 0);
  });

  test("gives claims and the rest of its answer", async () => {
    const full = () => ({ customClaims: { plan: "gold", roles: ["editor", "author"] }, sessionClaims: { via: "acme" }, displayName: "Ana", emailVerified: true, disabled: false, photoURL: "https://example.com/a.png" });
    const all = { claims: { plan: "gold" }, roles: ["editor", "author"], displayName: "Ana", emailVerified: true, disabled: false };
    assert.deepEqual((await call("signedIn", full)).body, { ...all, sessionClaims: { via: "acme" } });
    assert.deepEqual((await call("oldCreated", full)).body, all);
    assert.deepEqual((await call("created", () => ({ customClaims: { roles: "all" } }))).body, { claims: { roles: "all" }, roles: [] });
  });

  test("hears who is calling", async () => {
    const caller = { ipAddress: "203.0.113.7", userAgent: "" };
    assert.deepEqual((await call("signedIn", ({ ipAddress, userAgent }) => ({ sessionClaims: { ipAddress, userAgent } }), caller)).body, { sessionClaims: caller });
    assert.deepEqual((await call("oldCreated", (_user, { ipAddress }) => ({ displayName: ipAddress }), caller)).body, { displayName: "203.0.113.7" });
    assert.equal((await call("signedIn", ({ locale }) => void locale, caller)).status, 500);
  });

  test("keeps somebody out with an error, and with a fault", async () => {
    for (const [name, { HttpsError }] of [["created", identity], ["oldSignedIn", auth]] as [keyof typeof app, typeof identity][]) {
      const refused = await call(name, () => {
        throw new HttpsError("permission-denied", "only acme.example");
      });
      assert.deepEqual([refused.status, refused.body], [200, { deny: "only acme.example" }]);
    }
    assert.equal((await call("signedIn", () => Promise.reject(new Error("no database")))).status, 500);
    // There is no address to check, which must not pass for a good one.
    assert.equal((await call("created", (e) => void e.ipAddress)).status, 500);
    assert.equal((await call("oldCreated", (_user, { ipAddress }) => void ipAddress)).status, 500);
    heard = [];
    assert.equal((await post(blockingServer("created", blocking("created", app.created)!), request("beforeUserSignedIn"))).status, 400);
    assert.deepEqual(heard, []);
  });

  test("becomes a Function that only the Auth API calls", () => {
    const o = { image: "i", app: "/app", codebase: "shop" };
    const out = codebase(app, o);
    assert.deepEqual(out.refused, []);
    assert.deepEqual(out.functions.find((f) => f.metadata.name === "signed-in")!.spec, { image: "i", args: ["dist/src/run-function-main.js", "/app", "signedIn"], scaling: { minScale: 1 } });
    assert.match(out.notes.join("\n"), /signedIn: the Auth API has to call it: set hooks\.beforeUserSignedIn in its configuration to http:\/\/signed-in\.\{namespace\}\.svc/);
    assert.match(out.notes.join("\n"), /^created, oldCreated, oldSignedIn: a sign-in waits for it/m);
    assert.match(codebase({ f: identity.beforeUserCreated({ idToken: true }, handler) }, o).refused.join(), /^f: f asks for the provider's tokens \(idToken\)/);
    const mail = Object.assign(() => {}, { __endpoint: { platform: "gcfv2", blockingTrigger: { eventType: "providers/cloud.auth/eventTypes/user.beforeSendEmail" } } });
    assert.match(codebase({ f: mail }, o).refused.join(), /^f: f blocks at beforeSendEmail, which is not supported/);
  });
});

// Since version 7.
test("functions of users in the 2nd generation get the user's record", { skip: !(identity as Any).onUserCreated }, async () => {
  const { onUserCreated, onUserDeleted } = identity;
  const users = { joined: onUserCreated(handler), left: onUserDeleted({ retry: true }, handler) };
  const deliver = (name: keyof typeof users, type: string, data: object) =>
    post(functionServer(name, runnable(name, users[name])), data, {
      "ce-specversion": "1.0", "ce-id": "ev-1", "ce-type": `dev.flyerbase.auth.v1.${type}`, "ce-source": "//auth/demo/dev", "ce-subject": "users/ana", "ce-time": "2026-12-30T00:44:25.118Z",
    });
  answer = () => undefined;
  assert.equal((await deliver("joined", "userCreated", request("").user)).status, 204);
  const [e] = heard;
  assert.deepEqual([e.id, e.type, e.project, e.data.uid, e.data.email], ["ev-1", "google.firebase.auth.user.v2.created", "demo", "ana", "ana@acme.example"]);
  assert.equal(Date.parse(e.data.metadata.creationTime), Date.parse("2026-01-02T03:04:05Z"));
  assert.equal((await deliver("left", "userDeleted", { uid: "ana", deletedAt: "2026-12-30T00:44:25Z" })).status, 204);
  assert.equal(heard[0].data.uid, "ana");
  assert.equal((await deliver("left", "userCreated", { uid: "ana" })).status, 400);
  const out = codebase(users, { image: "i", app: "/app", codebase: "shop" });
  assert.deepEqual(out.functions.map((f) => f.spec.trigger), [{ user: { events: ["created"] } }, { user: { events: ["deleted"] } }]);
  assert.deepEqual(out.functions.map((f) => f.spec.delivery), [{ maxDeliver: 1 }, undefined]);
  assert.match(codebase({ f: onUserCreated({ tenantId: "t-1" }, handler) }, { image: "i", app: "/app", codebase: "shop" }).refused.join(), /one tenant/);
});
