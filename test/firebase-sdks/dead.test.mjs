// firebase-admin while one of two replicas is dead and still gets requests, as
// for the moments until Kubernetes takes it out (replicas.sh, envoy.yaml's
// :8093). Every second request meets it first. Envoy passes a small one on to
// the other replica; of a large one it no longer has all, and the SDK has to
// hear that it can send it again.
import { test, after } from "node:test";
import assert from "node:assert/strict";

process.env.FIRESTORE_EMULATOR_HOST = "127.0.0.1:8093";
const { adminFirestore } = await import("./admin-app.mjs");
const db = adminFirestore("dead-" + Date.now());
const rooms = db.collection("rooms").doc(Date.now().toString(36)).collection("rooms");
after(() => db.terminate());

test("small and large commits while a replica is dead", async () => {
  for (let i = 0; i < 6; i++) await rooms.doc(`small${i}`).create({ i });
  const text = "x".repeat(18 << 10);
  for (let i = 0; i < 6; i++) {
    const b = db.batch();
    for (let n = 0; n < 500; n++) b.create(rooms.doc(`large${i}-${n}`), { text });
    await b.commit();
  }
  assert.equal((await rooms.count().get()).data().count, 6 + 6 * 500);
});
