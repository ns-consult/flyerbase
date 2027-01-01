// getAuth: the calls of firebase-admin/auth against the emulator's Auth API.

import assert from "node:assert/strict";
import { mkdtemp, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { Auth, AuthError, getAuth } from "../src/auth.js";
import { pg, startEmulator, type Emulator } from "./emulator.js";

const code = (c: string) => (err: unknown) => err instanceof AuthError && err.code === c;

async function post(url: string, body: object, token = ""): Promise<Record<string, never>> {
  const res = await fetch(url, { method: "POST", headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` }, body: JSON.stringify(body) });
  assert.equal(res.status, 200, await res.clone().text());
  return (await res.json()) as Record<string, never>;
}

describe("getAuth", { skip: pg ? false : "FLYERBASE_TEST_PG not set" }, () => {
  let emulator: Emulator;
  let url: string;
  let admin: string;
  let auth: Auth;
  const uid = `ana-${Date.now()}`;
  const email = `${uid}@example.com`;
  before(async () => {
    emulator = await startEmulator(["-auth", "127.0.0.1:0"]);
    url = await emulator.says(/^export FLYERBASE_AUTH_URL=(\S+)/);
    admin = (await post(`${url}/_emulator/signIn`, { workload: "emulator-admin" })).access_token;
    auth = new Auth({ url: `${url}/`, token: async () => admin });
  });
  after(() => emulator?.stop());

  test("makes, finds, changes and deletes a user", async () => {
    const made = await auth.createUser({ uid, email, displayName: "Ana" });
    assert.deepEqual([made.uid, made.email, made.emailVerified, made.displayName, made.disabled, made.customClaims, made.providerData, made.roles], [uid, email, false, "Ana", false, undefined, [], []]);
    assert.ok(Math.abs(Date.parse(made.metadata.creationTime) - Date.now()) < 60_000);
    assert.deepEqual(await auth.getUser(uid), made);
    assert.deepEqual(await auth.getUserByEmail(email), made);

    const bob = await auth.createUser({});
    const asked = [{ uid }, { email }, { uid: "nobody" }, { email: "nobody@example.com" }, { uid: bob.uid }];
    const { users, notFound } = await auth.getUsers(asked);
    assert.deepEqual(users.map((u) => u.uid).sort(), [uid, bob.uid].sort());
    assert.deepEqual(notFound, [asked[2], asked[3]]);

    const seen: string[] = [];
    for (let page = await auth.listUsers(1); ; page = await auth.listUsers(1, page.pageToken)) {
      seen.push(...page.users.map((u) => u.uid));
      if (!page.pageToken) break;
    }
    assert.ok(seen.includes(uid) && seen.includes(bob.uid));

    const changed = await auth.updateUser(uid, { displayName: null, emailVerified: true, disabled: true });
    assert.deepEqual([changed.displayName, changed.emailVerified, changed.disabled], [undefined, true, true]);
    assert.equal((await auth.updateUser(uid, { disabled: false })).disabled, false);
    assert.equal((await auth.updateUser(uid, {})).emailVerified, true);

    await auth.deleteUser(bob.uid);
    await assert.rejects(auth.getUser(bob.uid), code("auth/user-not-found"));
    assert.deepEqual(await auth.deleteUsers([bob.uid, "nobody"]), { successCount: 2, failureCount: 0, errors: [] });
  });

  test("sets all claims, and leaves the roles", async () => {
    await post(`${url}/v1/accounts:setClaims`, { uid, roles: ["editor"], claims: { old: 1, plan: "free" } }, admin);
    await auth.setCustomUserClaims(uid, { plan: "pro", admin: true, none: null, gone: undefined });
    let u = await auth.getUser(uid);
    assert.deepEqual([u.customClaims, u.roles], [{ plan: "pro", admin: true, none: null }, ["editor"]]);
    for (const none of [null, {}]) {
      await auth.setCustomUserClaims(uid, none);
      u = await auth.getUser(uid);
      assert.deepEqual([u.customClaims, u.roles], [undefined, ["editor"]]);
    }
    await assert.rejects(auth.setCustomUserClaims("nobody", { a: 1 }), code("auth/user-not-found"));
    await assert.rejects(auth.setCustomUserClaims(uid, undefined as unknown as null), code("auth/argument-error"));
  });

  test("signs out everywhere, and mints a token", async () => {
    const { access_token } = await auth.mintToken(uid, { claims: { reason: "export" } });
    const introspect = async () => {
      const res = await fetch(`${url}/v1/introspect`, { method: "POST", headers: { Authorization: `Bearer ${admin}` }, body: new URLSearchParams({ token: access_token }) });
      return ((await res.json()) as { active?: boolean }).active;
    };
    assert.equal(await introspect(), true);
    await auth.revokeRefreshTokens(uid);
    assert.equal(await introspect(), false);
    await assert.rejects(auth.createCustomToken(uid), code("auth/operation-not-allowed"));
  });

  test("fails as Firebase does", async () => {
    await assert.rejects(auth.getUser("nobody"), code("auth/user-not-found"));
    await assert.rejects(auth.getUserByEmail("nobody@example.com"), code("auth/user-not-found"));
    await assert.rejects(auth.updateUser("nobody", { disabled: true }), code("auth/user-not-found"));
    await assert.rejects(auth.deleteUser("nobody"), code("auth/user-not-found"));
    await assert.rejects(auth.revokeRefreshTokens("nobody"), code("auth/user-not-found"));
    await assert.rejects(auth.createUser({ uid }), code("auth/uid-already-exists"));
    await assert.rejects(auth.createUser({ email: email.toUpperCase() }), code("auth/email-already-exists"));
    await assert.rejects(auth.getUser(""), code("auth/invalid-uid"));
    const theirs = (await auth.mintToken(uid)).access_token;
    await assert.rejects(new Auth({ url, token: async () => theirs }).getUser(uid), code("auth/insufficient-permission"));
  });

  test("refuses what would get lost, before it changes anything", async () => {
    for (const lost of [{ phoneNumber: "+15555550100" }, { photoURL: null }, { multiFactor: {} }, { providersToUnlink: ["google.com"] }]) {
      await assert.rejects(auth.updateUser(uid, { displayName: "X", ...lost }), /can't set/);
      await assert.rejects(auth.createUser({ uid: "lost", ...lost }), /can't set/);
    }
    assert.equal((await auth.getUser(uid)).displayName, undefined);
    await assert.rejects(auth.getUser("lost"), code("auth/user-not-found"));
    await assert.rejects(auth.getUsers([{ phoneNumber: "+15555550100" } as never]), code("auth/argument-error"));
  });
});

test("getAuth exchanges the pod's own token once, and needs nothing before the first call", async () => {
  delete process.env.FLYERBASE_AUTH_URL;
  const auth = getAuth();
  await assert.rejects(auth.getUser("ana"), /needs FLYERBASE_AUTH_URL/);
  const asked: string[] = [];
  const server = createServer((req, res) => {
    let body = "";
    req.on("data", (d) => (body += d)).on("end", () => {
      asked.push(`${req.url} ${req.headers.authorization ?? new URLSearchParams(body).get("subject_token")}`);
      res.end(JSON.stringify(req.url === "/v1/token" ? { access_token: "w", expires_in: 900 } : { users: [] }));
    });
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const file = path.join(await mkdtemp(path.join(tmpdir(), "sa-")), "token");
  await writeFile(file, "mine\n");
  Object.assign(process.env, { FLYERBASE_AUTH_URL: `http://127.0.0.1:${(server.address() as AddressInfo).port}`, FLYERBASE_SA_TOKEN_FILE: file });
  for (let i = 0; i < 2; i++) await assert.rejects(getAuth({ name: "app" }).getUser("ana"), code("auth/user-not-found"));
  server.close();
  assert.deepEqual(asked, ["/v1/token mine", "/v1/accounts:lookup Bearer w", "/v1/accounts:lookup Bearer w"]);
});
