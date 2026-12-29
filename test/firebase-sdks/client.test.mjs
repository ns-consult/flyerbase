// The Firebase JS client SDK (firebase/firestore) against the compat
// endpoint, unchanged. In Node it speaks gRPC; connectFirestoreEmulator with
// mockUserToken sends an unsigned ID token, which Flyerbase's emulator trusts.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { initializeApp } from "firebase/app";
import {
  getFirestore, connectFirestoreEmulator, doc, collection, setDoc, getDoc, addDoc, updateDoc, deleteDoc,
  query, where, orderBy, limit, getDocs, onSnapshot, runTransaction, writeBatch, increment, serverTimestamp,
  getCountFromServer, Timestamp, terminate,
} from "firebase/firestore";
import { killedSince } from "./repeats.mjs";

const [host, port] = (process.env.FIRESTORE_EMULATOR_HOST ?? "127.0.0.1:8091").split(":");
const app = initializeApp({ projectId: "demo", apiKey: "x" }, "client-" + Date.now());
const db = getFirestore(app);
connectFirestoreEmulator(db, host, Number(port), { mockUserToken: { user_id: "alice", sub: "alice" } });
const run = Date.now().toString(36);
after(() => terminate(db));

test("writes and reads", async () => {
  const start = Date.now();
  const ref = doc(db, "notes", `c-${run}`);
  await setDoc(ref, { title: "hi", at: Timestamp.fromMillis(1700000000000), n: 1 });
  await updateDoc(ref, { n: increment(2), seen: serverTimestamp() });
  const s = await getDoc(ref);
  assert.ok(s.get("n") === 3 || (s.get("n") === 5 && killedSince(start)), `n is ${s.get("n")}, want 3`);
  assert.ok(s.get("at") instanceof Timestamp);
  assert.ok(s.get("seen") instanceof Timestamp);
  const added = await addDoc(collection(db, "notes"), { run, kind: "added" });
  assert.equal((await getDoc(added)).get("kind"), "added");
  await deleteDoc(ref);
  assert.equal((await getDoc(ref)).exists(), false);
});

test("queries and count", async () => {
  const c = collection(db, "cities", run, "cities");
  const b = writeBatch(db);
  for (const [id, pop] of [["a", 3], ["b", 1], ["c", 2], ["d", 5]]) b.set(doc(c, id), { pop, big: pop > 2 });
  await b.commit();
  const qs = await getDocs(query(c, where("pop", ">=", 2), orderBy("pop"), limit(2)));
  assert.deepEqual(qs.docs.map((d) => d.id), ["c", "a"]);
  assert.equal((await getCountFromServer(query(c, where("big", "==", true)))).data().count, 2);
});

test("transaction", async () => {
  const ref = doc(db, "counters", `ct-${run}`);
  await setDoc(ref, { n: 0, by: [] });
  const start = Date.now();
  let repeat = false;
  await Promise.all(Array.from({ length: 5 }, (_, i) => runTransaction(db, async (tx) => {
    const { n, by } = (await tx.get(ref)).data();
    if (by.includes(i)) return void (repeat = true); // saved, but its answer was lost
    tx.update(ref, { n: n + 1, by: [...by, i] });
  })));
  const { n, by } = (await getDoc(ref)).data();
  assert.deepEqual([n, by.length], [5, 5]);
  assert.ok(!repeat || killedSince(start), "a transaction ran again though it was already saved");
});

test("a query without a limit gives every match, past a page of 1000", async () => {
  const c = collection(db, "rooms", `${run}-many`, "messages");
  for (let i = 0; i < 2500; i += 500) {
    const b = writeBatch(db);
    for (let n = i; n < i + 500; n++) b.set(doc(c, `m${n}`), { n });
    await b.commit();
  }
  assert.equal((await getDocs(c)).size, 2500);
  let unsub;
  const sizes = [];
  await new Promise((resolve, reject) => {
    setTimeout(() => reject(new Error("timeout: " + sizes)), 20000);
    unsub = onSnapshot(query(c, orderBy("n")), { includeMetadataChanges: true }, (qs) => {
      sizes.push(qs.size);
      const last = qs.docs.at(-1);
      if (last?.get("seen") === true && qs.size === 2500 && !qs.metadata.hasPendingWrites) return resolve();
      if (sizes.length === 1) updateDoc(doc(c, "m2499"), { seen: true }).catch(reject);
    }, reject);
  });
  unsub();
  // More than a listener holds: an error that names how many, not fewer documents.
  // The callback may first get what the SDK still holds.
  const refused = await new Promise((resolve, reject) => {
    setTimeout(() => reject(new Error("no error")), 10000);
    onSnapshot(query(c, limit(10001)), () => {}, resolve);
  });
  assert.match(refused.message, /10000/);
});

test("onSnapshot with local writes and server confirmation", async () => {
  const c = collection(db, "rooms", run, "messages");
  const events = [];
  let unsub;
  const done = new Promise((resolve, reject) => {
    setTimeout(() => reject(new Error("timeout: " + JSON.stringify(events))), 10000);
    unsub = onSnapshot(query(c, orderBy("n")), { includeMetadataChanges: true }, (qs) => {
      events.push({ ids: qs.docs.map((d) => d.id).join(","), pending: qs.metadata.hasPendingWrites, cache: qs.metadata.fromCache });
      const last = events.at(-1);
      if (last.ids === "m1,m2" && !last.pending && !last.cache) resolve();
    }, reject);
  });
  await new Promise((r) => setTimeout(r, 300));
  await setDoc(doc(c, "m1"), { n: 1 });
  await setDoc(doc(c, "m2"), { n: 2 });
  await done;
  unsub();
  assert.ok(events.some((e) => e.pending), "saw latency-compensated local snapshot");
});
