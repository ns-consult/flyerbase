// firebase/firestore/lite (REST over fetch) against the compat endpoint.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { initializeApp } from "firebase/app";
import {
  getFirestore, connectFirestoreEmulator, doc, collection, setDoc, getDoc, updateDoc, query, where, orderBy,
  getDocs, runTransaction, writeBatch, increment, getCount, Timestamp, terminate,
} from "firebase/firestore/lite";

const [host, port] = (process.env.FIRESTORE_REST_HOST ?? "127.0.0.1:8092").split(":");
const app = initializeApp({ projectId: "demo", apiKey: "x" }, "lite-" + Date.now());
const db = getFirestore(app);
connectFirestoreEmulator(db, host, Number(port), { mockUserToken: { user_id: "alice", sub: "alice" } });
const run = Date.now().toString(36);
after(() => terminate(db));

test("lite: writes, reads, queries, count, transaction", async () => {
  const ref = doc(db, "notes", `lite-${run}`);
  await setDoc(ref, { n: 1, at: Timestamp.fromMillis(1700000000000) });
  await updateDoc(ref, { n: increment(1) });
  const s = await getDoc(ref);
  assert.equal(s.get("n"), 2);
  assert.ok(s.get("at") instanceof Timestamp);
  const c = collection(db, "cities", `lite-${run}`, "cities");
  const b = writeBatch(db);
  for (const [id, pop] of [["x", 3], ["y", 1], ["z", 2]]) b.set(doc(c, id), { pop });
  await b.commit();
  assert.deepEqual((await getDocs(query(c, where("pop", ">", 1), orderBy("pop")))).docs.map((d) => d.id), ["z", "x"]);
  assert.equal((await getCount(c)).data().count, 3);
  await runTransaction(db, async (tx) => {
    const cur = await tx.get(ref);
    tx.update(ref, { n: cur.get("n") * 10 });
  });
  assert.equal((await getDoc(ref)).get("n"), 20);
});

// The SDK checks the documents that a transaction read and didn't write with
// a verify write, which REST carries as JSON.
test("lite: transaction that reads more than it writes", async () => {
  const [read, written, missing] = ["r", "w", "m"].map((id) => doc(db, "notes", `lite-${id}-${run}`));
  await setDoc(read, { n: 1 });
  await runTransaction(db, async (tx) => {
    const n = (await tx.get(read)).get("n");
    if (!(await tx.get(missing)).exists()) tx.set(written, { n: n + 1 });
  });
  assert.equal((await getDoc(written)).get("n"), 2);
  let runs = 0;
  const seen = await runTransaction(db, async (tx) => {
    const n = (await tx.get(read)).get("n");
    if (++runs === 1) await updateDoc(read, { n: 5 });
    return n;
  });
  assert.deepEqual([seen, runs], [5, 2]);
});

test("lite: a batch of 500 writes and 9 MiB, and one above the limit", async () => {
  const c = collection(db, "rooms", `lite-large-${run}`, "messages");
  const text = "x".repeat(18 << 10);
  const b = writeBatch(db);
  for (let n = 0; n < 500; n++) b.set(doc(c, `m${n}`), { text });
  await b.commit();
  assert.equal((await getCount(c)).data().count, 500);
  assert.equal((await getDoc(doc(c, "m499"))).get("text"), text);
  const over = writeBatch(db);
  for (let n = 0; n < 19; n++) over.set(doc(c, `over${n}`), { text: "x".repeat(1_000_000) });
  // The SDK names every answer 400 failed-precondition.
  await assert.rejects(over.commit(), (e) => e.code === "failed-precondition" && /payload size exceeds the limit/.test(e.message));
  assert.equal((await getDoc(doc(c, "over0"))).exists(), false);
});
