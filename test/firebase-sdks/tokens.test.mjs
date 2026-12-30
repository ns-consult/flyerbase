// What the other suites' tokens are worth: without one, or with one that
// nobody signed, the endpoint without -emulator lets nobody in. For
// server.sh and cluster.sh, whose rules (server-rules) want a signed-in user.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import * as sdk from "firebase/firestore";
import * as lite from "firebase/firestore/lite";
import { clientFirestore, signIn } from "./client-app.mjs";

const run = Date.now().toString(36);
const dbs = { gRPC: [sdk, clientFirestore(sdk, `none-${run}`, undefined, {}, false)], REST: [lite, clientFirestore(lite, `none-lite-${run}`, undefined, {}, false)] };
after(() => Promise.all(Object.values(dbs).map(([s, db]) => s.terminate(db))));

for (const [protocol, [s, db]] of Object.entries(dbs)) {
  test(`no token over ${protocol}`, async () => {
    const ref = s.doc(db, "notes", `none-${run}`);
    await assert.rejects(s.setDoc(ref, { n: 1 }), { code: "permission-denied" });
    await assert.rejects(s.getDocs(s.collection(db, "notes")), { code: "permission-denied" });
  });
}

const path = "/v1/projects/demo/databases/(default)/documents/notes/nobody";
const status = async (Authorization) => (await fetch(`https://${process.env.FLYERBASE_HOST}${path}`, { headers: { Authorization } })).status;

test("a token that isn't ours", async () => {
  const good = await signIn();
  assert.equal(await status(`Bearer ${good}`), 404); // let in, and there is no such document
  const [head, body, sig] = good.split(".");
  const claims = JSON.parse(Buffer.from(body, "base64url"));
  const forged = Buffer.from(JSON.stringify({ ...claims, sub: "someone" })).toString("base64url");
  assert.equal(await status(`Bearer ${head}.${forged}.${sig}`), 401);
  const none = Buffer.from(JSON.stringify({ alg: "none", typ: "JWT" })).toString("base64url");
  assert.equal(await status(`Bearer ${none}.${body}.`), 401);
  assert.equal(await status("Bearer owner"), 401);
});
