// The Admin SDK as an app's server, without emulator mode: the endpoint
// verifies each token, and the tokens live only a few seconds. server.sh
// starts what this needs; admin.test.mjs runs there first.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { Firestore } from "@google-cloud/firestore";
import { OAuth2Client } from "google-auth-library";
import { adminFirestore } from "./admin-app.mjs";

const lifetime = Number(process.env.TOKEN_SECONDS) * 1000;
const db = adminFirestore("server-" + Date.now());
const run = Date.now().toString(36);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
after(() => db.terminate());

// The Data API takes a token for 30 seconds after it expired, so what shows
// that the SDK gets new ones goes on for longer than that. All at once, to
// wait only once.
const pastExpiry = lifetime + 32_000;
test("the server outlives its tokens", { concurrency: true }, (t) => Promise.all([
  t.test("in its calls", async () => {
    const ref = db.collection("notes").doc(`life-${run}`);
    let n = 0;
    await ref.set({ n });
    for (const until = Date.now() + pastExpiry; Date.now() < until; await sleep(500)) {
      await ref.update({ n: ++n });
      assert.equal((await ref.get()).get("n"), n);
    }
  }),
  t.test("in a transaction that runs again", async () => {
    const ref = db.collection("counters").doc(`long-${run}`);
    await ref.set({ n: 0 });
    let tries = 0;
    await db.runTransaction(async (tx) => {
      const n = (await tx.get(ref)).get("n");
      if (++tries === 1) await ref.set({ n: 10 }); // another writer: this try can't commit
      else if (tries === 2) await sleep(pastExpiry);
      tx.update(ref, { n: n + 1 });
    });
    assert.equal((await ref.get()).get("n"), 11);
    assert.ok(tries > 1, "the transaction never ran again");
  }),
  t.test("in a listener", async () => {
    const ref = db.collection("rooms").doc(`listen-${run}`);
    await ref.set({ v: 1 });
    const seen = [];
    let unsub, late;
    await new Promise((resolve, reject) => {
      unsub = ref.onSnapshot((s) => {
        seen.push(s.get("v"));
        if (seen.length === 1) setTimeout(() => ref.set({ v: 2 }).catch(reject), pastExpiry);
        if (s.get("v") === 2) resolve();
      }, reject);
      late = setTimeout(() => reject(new Error(`the listener saw only ${seen}`)), pastExpiry + 30_000);
    }).finally(() => { clearTimeout(late); unsub(); });
    assert.deepEqual(seen, [1, 2]);
  }),
]));

test("a server lists collections", async () => {
  const doc = db.collection("rooms").doc(`parent-${run}`);
  await doc.collection("messages").doc("m").set({ a: 1 });
  assert.deepEqual((await doc.listCollections()).map((c) => c.id), ["messages"]);
  assert.ok((await db.listCollections()).some((c) => c.id === "rooms"));
});

test("the credentials file named in the settings, beside another default", async () => {
  const file = process.env.GOOGLE_APPLICATION_CREDENTIALS;
  process.env.GOOGLE_APPLICATION_CREDENTIALS = "/nowhere/the-app-still-uses-firebase.json";
  const named = adminFirestore("named-" + Date.now(), file);
  try {
    const ref = named.collection("notes").doc(`named-${run}`);
    await ref.set({ a: 1 });
    assert.equal((await ref.get()).get("a"), 1);
  } finally {
    process.env.GOOGLE_APPLICATION_CREDENTIALS = file;
    await named.terminate();
  }
});

// Other credentials, sent as the SDK sends any: in the Authorization header.
async function withToken(token) {
  const authClient = new OAuth2Client();
  authClient.setCredentials({ access_token: token, expiry_date: Date.now() + 3600e3 });
  const other = new Firestore({ projectId: "demo", host: process.env.FLYERBASE_HOST, ssl: true, authClient });
  try {
    await other.collection("notes").doc(`refused-${run}`).set({ a: 1 });
    return "accepted";
  } catch (e) {
    return e.code;
  } finally {
    await other.terminate();
  }
}
const UNAUTHENTICATED = 16;
const b64 = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");

test("no other credential is the server", async () => {
  const claims = { iss: process.env.TOKEN_ISSUER, aud: "fb-demo-dev", sub: "app-server", kind: "workload", exp: Math.floor(Date.now() / 1000) + 600 };
  for (const [what, token] of Object.entries({
    "the emulators' owner": "owner",
    "an unsigned token": `${b64({ alg: "none", typ: "JWT" })}.${b64(claims)}.`,
    "a token with a made-up signature": `${b64({ alg: "ES256", typ: "JWT" })}.${b64(claims)}.${Buffer.alloc(64, 7).toString("base64url")}`,
    "a Google OAuth access token": "ya29.a0ARGoogleAccessTokenOfAServiceAccount-0123456789",
    "the file's own token": (await readFile(process.env.SUBJECT_TOKEN, "utf8")).trim(),
  })) {
    assert.equal(await withToken(token), UNAUTHENTICATED, what);
  }
  assert.equal((await db.collection("notes").doc(`refused-${run}`).get()).exists, false);
});
