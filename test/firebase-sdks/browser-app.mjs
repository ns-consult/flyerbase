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
// repeat: the SDK sent a write again that was already saved (repeats.mjs).
const check = (name, ok, detail = "", repeat = false) => results.push({ name, ok: !!ok, detail: String(detail), repeat });

// A plain fetch has none of the SDK's retries: with replicas.sh, one in
// flight to the replica being killed fails. The write sets a value, so
// sending it twice is harmless.
async function fetchAgain(url, init) {
  for (let i = 0; ; i++) {
    try {
      const res = await fetch(url, init);
      if (res.ok || i === 2) return res;
    } catch (e) {
      if (i === 2) throw e;
    }
    await new Promise((r) => setTimeout(r, 200));
  }
}

async function main() {
  const ref = doc(db, "notes", `web-${run}`);
  await setDoc(ref, { n: 1, at: Timestamp.fromMillis(1700000000000), text: "héllo ✓" });
  await updateDoc(ref, { n: increment(2), seen: serverTimestamp() });
  const s = await getDoc(ref);
  check("write + read (Write stream)", [3, 5].includes(s.get("n")) && s.get("text") === "héllo ✓", JSON.stringify(s.data()), s.get("n") === 5);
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
  await setDoc(ctr, { n: 0, by: [] });
  let repeat = false;
  await Promise.all(Array.from({ length: 4 }, (_, i) => runTransaction(db, async (tx) => {
    const { n, by } = (await tx.get(ctr)).data();
    if (by.includes(i)) return void (repeat = true); // saved, but its answer was lost
    tx.update(ctr, { n: n + 1, by: [...by, i] });
  })));
  const sum = (await getDoc(ctr)).data();
  check("transactions (REST)", sum.n === 4 && sum.by.length === 4, JSON.stringify(sum), repeat);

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

  // Every match past a page of 1000, and an error in the callback for more than a listener holds.
  const many = collection(db, "rooms", `${run}-many`, "messages");
  for (let i = 0; i < 1500; i += 500) {
    const b = writeBatch(db);
    for (let n = i; n < i + 500; n++) b.set(doc(many, `m${n}`), { n });
    await b.commit();
  }
  const size = await new Promise((resolve, reject) => onSnapshot(many, { includeMetadataChanges: true }, (s) => s.metadata.fromCache || resolve(s.size), reject));
  check("onSnapshot without a limit gives every match", size === 1500, size);
  const refused = await new Promise((resolve) => onSnapshot(query(many, limit(10001)), () => {}, resolve));
  check("onSnapshot over the cap ends with an error", /10000/.test(refused.message), refused.message);

  // Over WebChannel a write is a form, in which JSON is up to three times as long.
  const big = collection(db, "rooms", `${run}-large`, "messages");
  const text = "\"x\" ".repeat((18 << 10) / 4);
  const large = writeBatch(db);
  for (let n = 0; n < 500; n++) large.set(doc(big, `m${n}`), { text });
  await large.commit();
  const stored = await getDocs(query(big, limit(1)));
  check("a batch of 500 writes and 9 MiB", stored.docs[0].get("text") === text);
  const over = writeBatch(db);
  for (let n = 0; n < 19; n++) over.set(doc(big, `over${n}`), { text: "x".repeat(1_000_000) });
  const no = await over.commit().then(() => ({}), (e) => e);
  check("a batch above the limit is refused", no.code === "invalid-argument" && /payload size exceeds the limit/.test(no.message), String(no.message));

  // A change made by someone else (here: a second write through REST) reaches the listener.
  const remote = [];
  await new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("remote timeout " + JSON.stringify(remote))), 15000);
    const unsub = onSnapshot(doc(db, "notes", `web-${run}`), (snap) => {
      remote.push(snap.get("n"));
      if (snap.get("n") === 99) { clearTimeout(t); unsub(); resolve(); }
    }, reject);
    setTimeout(() => fetchAgain(`http://127.0.0.1:8092/v1/projects/demo/databases/(default)/documents:commit`, {
      method: "POST", headers: { "Content-Type": "application/json", Authorization: "Bearer owner" },
      body: JSON.stringify({ writes: [{ update: { name: `projects/demo/databases/(default)/documents/notes/web-${run}`, fields: { n: { integerValue: "99" } } }, updateMask: { fieldPaths: ["n"] } }] }),
    }).catch(reject), 500);
  });
  check("onSnapshot doc sees a write from another client", remote.at(-1) === 99, remote.join());
  await deleteDoc(ref);
  check("delete", !(await getDoc(ref)).exists());
}

main().catch((e) => check("uncaught", false, e.stack || e)).finally(() => { window.__results = results; });
