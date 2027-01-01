// Runs the backfill, the parity check and the cutover check as programs, from
// Firestore into flyerbase-emulator with the app's own imported rules (README.md,
// "Try the copy on your computer").
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { randomUUID } from "node:crypto";
import path from "node:path";
import { describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { deleteApp, initializeApp } from "firebase-admin/app";
import { FieldValue, GeoPoint, Timestamp, getFirestore } from "firebase-admin/firestore";
import { pg, startEmulator, token } from "./emulator.js";

const programs = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../src");
const firestore = process.env.FIRESTORE_EMULATOR_HOST;

describe("a copy of Firestore on one's own computer", { skip: !pg ? "set FLYERBASE_TEST_PG" : !firestore ? "set FIRESTORE_EMULATOR_HOST" : false }, () => {
  test("is made, compared and checked by the programs themselves", async () => {
    const projectId = `copy-${randomUUID().slice(0, 8)}`;
    const app = initializeApp({ projectId }, projectId);
    const emulator = await startEmulator([], "test/imported-rules");
    try {
      const db = getFirestore(app);
      const batch = db.batch();
      for (let i = 0; i < 30; i++) {
        batch.set(db.doc(`orders/o${i}`), { owner: i % 2 ? "ana" : "bo", at: Timestamp.now(), where: new GeoPoint(1, 2), stats: db.doc("stats/orders"), v: FieldValue.vector([1, 2]), none: null, deep: [{ a: [1] }] });
      }
      batch.set(db.doc("stats/orders"), { count: 30 });
      batch.set(db.doc("only the server/n.1/below ü/x"), { "a.b": 1, "ü/": 2 }); // no rule names it, and its parent isn't there
      await batch.commit();

      const env = {
        ...process.env, FIRESTORE_PROJECT: projectId, FLYERBASE_URL: emulator.url, FLYERBASE_AUTH_URL: "",
        FLYERBASE_TOKEN: token({ sub: "firebase-bridge", kind: "workload" }), PARITY_LAG_SECONDS: "0", CUTOVER_LAG_SECONDS: "0", CUTOVER_SCOPE: "orders",
      };
      const run = (name: string, more: NodeJS.ProcessEnv = {}) =>
        new Promise<{ code: number; last: Record<string, unknown>; err: string }>((resolve, reject) =>
          execFile(process.execPath, [path.join(programs, name)], { env: { ...env, ...more }, timeout: 40_000 }, (e, out, err) => {
            try {
              resolve({ code: e ? Number(e.code) : 0, last: JSON.parse(out.trim().split("\n").at(-1) || "{}"), err });
            } catch (bad) {
              reject(new Error(`${name}: ${out}${err}`, { cause: bad }));
            }
          }),
        );

      const copied = await run("backfill-main.js");
      assert.equal(copied.code, 0, copied.err);
      assert.deepEqual(copied.last.counts, { applied: 32, duplicate: 0, conflict: 0, echo: 0 });
      const same = await run("parity-main.js");
      assert.deepEqual([same.code, same.last.total, same.last.complete], [0, 0, true], JSON.stringify(same));
      const boundary = new Date().toISOString();
      const ready = await run("cutover-main.js", { CUTOVER_BOUNDARY: boundary });
      assert.deepEqual([ready.code, ready.last.status], [0, "verified"], JSON.stringify(ready));

      await db.doc("orders/o1").update({ owner: "eve" });
      const other = await run("parity-main.js");
      assert.deepEqual([other.code, other.last.total], [0, 1], JSON.stringify(other));
      assert.match(JSON.stringify(other.last.differences), /orders\/o1"/);

      const without = await run("backfill-main.js", { FLYERBASE_TOKEN: "" });
      assert.equal(without.code, 1);
      assert.match(without.err, /FLYERBASE_AUTH_URL is required, or FLYERBASE_TOKEN/);
    } finally {
      await emulator.stop();
      await deleteApp(app);
    }
  });
});
