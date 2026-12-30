// Server transactions that change one document at the same time, with the
// Admin SDK's default options (5 attempts). Firestore makes them wait for each
// other. Here the later commit loses and its function runs again
// (docs/firestore-api.md). Prints the numbers that docs/scaling.md has.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { adminFirestore } from "./admin-app.mjs";

const db = adminFirestore("contention-" + Date.now());
const run = Date.now().toString(36);
after(() => db.terminate());

// Runs n transactions at once that each read what `also` reads and then add
// one to the same document. Every one has to commit, and count once.
async function contend(name, n, also) {
  const ref = db.collection("counters").doc(`${name}-${run}`);
  await ref.set({ n: 0, by: [] });
  const start = Date.now();
  const results = await Promise.allSettled(
    Array.from({ length: n }, async (_, i) => {
      let attempts = 0;
      await db.runTransaction(async (tx) => {
        attempts++;
        await also?.(tx);
        const { n, by } = (await tx.get(ref)).data();
        tx.update(ref, { n: n + 1, by: [...by, i] });
      });
      return { attempts, ms: Date.now() - start };
    }),
  );
  const failed = results.filter((r) => r.status === "rejected").map((r) => r.reason.message);
  assert.deepEqual(failed, []);
  const saved = (await ref.get()).data();
  assert.deepEqual([saved.n, new Set(saved.by).size], [n, n]);

  const sorted = (key) => results.map((r) => r.value[key]).sort((a, b) => a - b);
  const [attempts, ms] = [sorted("attempts"), sorted("ms")];
  const pct = (list, p) => list[Math.ceil((p / 100) * n) - 1];
  console.log(`${name}: ${n} transactions, attempts p50 ${pct(attempts, 50)} max ${attempts.at(-1)}, ms p50 ${pct(ms, 50)} p99 ${pct(ms, 99)}`);
}

test("50 transactions at once on one document", () => contend("one", 50));

test("20 transactions at once that each read 100 documents", async () => {
  const lines = db.collection("notes").doc(run).collection("notes");
  const batch = db.batch();
  for (let i = 0; i < 100; i++) batch.set(lines.doc(`d${i}`), { i });
  await batch.commit();
  await contend("query", 20, async (tx) => assert.equal((await tx.get(lines.where("i", "<", 100))).size, 100));
});
