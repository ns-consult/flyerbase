// What only several replicas in a cluster can show. cluster.sh runs it, with
// kubectl for the env in $NS.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { adminFirestore } from "./admin-app.mjs";

const run = Date.now().toString(36);
const db = adminFirestore(`cluster-${run}`);
after(() => db.terminate());
const kubectl = async (...args) => (await promisify(execFile)("kubectl", ["-n", process.env.NS, ...args])).stdout.trim();
const label = "app.kubernetes.io/name=flyerbase-firestore";
const pods = async () => (await kubectl("get", "pods", "-l", label, "-o", "name")).split("\n").sort();

test("a transaction commits though every replica it could have read on is gone", async () => {
  const [ref, other] = ["moved", "other"].map((id) => db.collection("counters").doc(`${id}-${run}`));
  await Promise.all([ref.set({ n: 1 }), other.set({ n: 1 })]);
  const before = await pods();
  assert.ok(before.length > 1, `${before}`);
  let tries = 0;
  await db.runTransaction(async (tx) => {
    tries++;
    const n = (await tx.get(ref)).get("n");
    await kubectl("rollout", "restart", "deploy/flyerbase-firestore");
    await kubectl("rollout", "status", "deploy/flyerbase-firestore", "--timeout=2m");
    await kubectl("wait", "--for=delete", ...before, "--timeout=1m");
    tx.update(ref, { n: n + 1 });
  }, { maxAttempts: 1 });
  assert.equal(tries, 1);
  assert.equal((await ref.get()).get("n"), 2);
  // And its read still counts there: a change to what it read refuses it.
  await assert.rejects(db.runTransaction(async (tx) => {
    const n = (await tx.get(other)).get("n");
    await kubectl("delete", ...(await pods()).slice(0, 1));
    await other.set({ n: 10 });
    tx.update(other, { n: n + 1 });
  }, { maxAttempts: 1 }), { code: 10 }); // ABORTED
  assert.equal((await other.get()).get("n"), 10);
  await kubectl("rollout", "status", "deploy/flyerbase-firestore", "--timeout=2m");
});

test("acknowledged writes stay, and apply once, while a replica is deleted", async () => {
  const col = db.collection("rooms").doc(run).collection("messages");
  const acked = new Map();
  let deleted = false, after = 0, failed = 0;
  const until = Date.now() + 30_000;
  const writer = async (w) => {
    for (let i = 0; Date.now() < until && after < 400; i++) {
      const ref = col.doc(`${w}-${i}`);
      try {
        acked.set(ref.id, [i, (await ref.set({ i })).writeTime]);
        if (deleted) after++;
      } catch { failed++; } // not acknowledged, so it may be there or not
    }
  };
  const writers = Array.from({ length: 8 }, (_, w) => writer(w));
  await new Promise((r) => setTimeout(r, 2000));
  await kubectl("delete", (await pods())[0], "--wait=false");
  deleted = true;
  await Promise.all(writers);
  console.log(`${acked.size} acknowledged, ${after} of them after the delete, ${failed} failed`);
  assert.ok(after > 50, `only ${after} writes after the delete`);
  const there = new Map((await col.get()).docs.map((d) => [d.id, d]));
  for (const [id, [i, writeTime]] of acked) {
    assert.equal(there.get(id)?.get("i"), i, `${id} is lost`);
    // Applied again later, it would have a later update time.
    assert.ok(there.get(id).updateTime.isEqual(writeTime), `${id} was written again`);
  }
});
