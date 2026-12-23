// Runs in a real browser: the full firebase/firestore web SDK, whose
// streams (Listen, Write) use WebChannel and whose one-shot calls use REST.
import { initializeApp } from "firebase/app";
import {
  initializeFirestore, connectFirestoreEmulator, doc, collection, setDoc, getDoc, updateDoc, deleteDoc, query,
  where, orderBy, limit, getDocs, onSnapshot, runTransaction, writeBatch, increment, serverTimestamp,
  getCountFromServer, Timestamp,
} from "firebase/firestore";

const params = new URLSearchParams(location.search);
const app = initializeApp({ projectId: "demo", apiKey: "x" });
const db = initializeFirestore(app, { experimentalForceLongPolling: params.has("longpoll") });
connectFirestoreEmulator(db, "127.0.0.1", 8092, { mockUserToken: { user_id: "alice", sub: "alice" } });
const run = Date.now().toString(36) + (params.has("longpoll") ? "lp" : "st");
const results = [];
const check = (name, ok, detail = "") => results.push({ name, ok: !!ok, detail: String(detail) });

async function main() {
  const ref = doc(db, "notes", `web-${run}`);
  await setDoc(ref, { n: 1, at: Timestamp.fromMillis(1700000000000), text: "héllo ✓" });
  await updateDoc(ref, { n: increment(2), seen: serverTimestamp() });
  const s = await getDoc(ref);
  check("write + read (Write stream)", s.get("n") === 3 && s.get("text") === "héllo ✓", JSON.stringify(s.data()));
  check("timestamp type", s.get("at") instanceof Timestamp && s.get("seen") instanceof Timestamp);

  const c = collection(db, "cities", run, "cities");
  const b = writeBatch(db);
  for (const [id, pop] of [["a", 3], ["b", 1], ["c", 2], ["d", 5]]) b.set(doc(c, id), { pop, big: pop > 2 });
  await b.commit();
  const qs = await getDocs(query(c, where("pop", ">=", 2), orderBy("pop"), limit(2)));
  check("query (Listen stream, getDocs)", qs.docs.map((d) => d.id).join() === "c,a", qs.docs.map((d) => d.id).join());
  const count = (await getCountFromServer(query(c, where("big", "==", true)))).data().count;
  check("count (REST)", count === 2, count);

  const ctr = doc(db, "counters", `web-${run}`);
  await setDoc(ctr, { n: 0 });
  await Promise.all(Array.from({ length: 4 }, () => runTransaction(db, async (tx) => {
    const cur = await tx.get(ctr);
    tx.update(ctr, { n: cur.get("n") + 1 });
  })));
  const n = (await getDoc(ctr)).get("n");
  check("transactions (REST)", n === 4, n);

  const room = collection(db, "rooms", run, "messages");
  const seen = [];
  await new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("listener timeout " + JSON.stringify(seen))), 15000);
    const unsub = onSnapshot(query(room, orderBy("n")), { includeMetadataChanges: true }, (snap) => {
      seen.push({ ids: snap.docs.map((d) => d.id).join(), pending: snap.metadata.hasPendingWrites, cache: snap.metadata.fromCache });
      const last = seen.at(-1);
      if (last.ids === "m1,m2" && !last.pending && !last.cache) {
        clearTimeout(t);
        unsub();
        resolve();
      }
    }, reject);
    setTimeout(async () => {
      await setDoc(doc(room, "m1"), { n: 1 });
      await setDoc(doc(room, "m2"), { n: 2 });
    }, 300);
  });
  check("onSnapshot query, local then confirmed", seen.some((e) => e.pending), JSON.stringify(seen));

  // A change made by someone else (here: a second write through REST) reaches the listener.
  const remote = [];
  await new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("remote timeout " + JSON.stringify(remote))), 15000);
    const unsub = onSnapshot(doc(db, "notes", `web-${run}`), (snap) => {
      remote.push(snap.get("n"));
      if (snap.get("n") === 99) { clearTimeout(t); unsub(); resolve(); }
    }, reject);
    setTimeout(() => fetch(`http://127.0.0.1:8092/v1/projects/demo/databases/(default)/documents:commit`, {
      method: "POST", headers: { "Content-Type": "application/json", Authorization: "Bearer owner" },
      body: JSON.stringify({ writes: [{ update: { name: `projects/demo/databases/(default)/documents/notes/web-${run}`, fields: { n: { integerValue: "99" } } }, updateMask: { fieldPaths: ["n"] } }] }),
    }), 500);
  });
  check("onSnapshot doc sees a write from another client", remote.at(-1) === 99, remote.join());
  await deleteDoc(ref);
  check("delete", !(await getDoc(ref)).exists());
}

main().catch((e) => check("uncaught", false, e.stack || e)).finally(() => { window.__results = results; });
