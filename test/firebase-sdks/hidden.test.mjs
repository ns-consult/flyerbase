// A query that Firestore's rules would refuse finds here what they let the caller
// list. It has to end like that also if the SDK holds a document that the rules hide
// from the query and let it get. Runs with list-rules/firestore.rules.
import { test, after } from "node:test";
import assert from "node:assert/strict";
import { initializeApp } from "firebase/app";
import {
  getFirestore, connectFirestoreEmulator, collection, collectionGroup, doc, query, where, orderBy, limit, getDoc, getDocs,
  getCountFromServer, onSnapshot, setDoc, setLogLevel, terminate,
} from "firebase/firestore";
import { initializeApp as adminApp } from "firebase-admin/app";
import { getFirestore as adminFirestore } from "firebase-admin/firestore";

process.env.FIRESTORE_EMULATOR_HOST ??= "127.0.0.1:8095";
const [host, port] = process.env.FIRESTORE_EMULATOR_HOST.split(":");
const projectId = process.env.PROJECT ?? "demo";
setLogLevel("silent");
const server = adminFirestore(adminApp({ projectId }));
const open = [];
let n = 0;
const run = Date.now().toString(36);
const fresh = () => {
  const db = getFirestore(initializeApp({ projectId, apiKey: "x" }, `u1-${++n}`));
  connectFirestoreEmulator(db, host, Number(port), { mockUserToken: { sub: "u1", user_id: "u1" } });
  open.push(db);
  return db;
};
after(async () => {
  await Promise.all([...open.map((db) => terminate(db)), server.terminate()]);
});

const soon = (what, p) => {
  let t;
  return Promise.race([p, new Promise((_, no) => { t = setTimeout(() => no(new Error(`${what} doesn't end`)), 10_000); })])
    .finally(() => clearTimeout(t));
};
const ids = (s) => s.docs.map((d) => d.id).sort().join();
// The first result of a listener that is complete.
const listened = (q) => new Promise((yes, no) => {
  const stop = onSnapshot(q, { includeMetadataChanges: true }, (s) => { if (!s.metadata.fromCache) { stop(); yes(ids(s)); } }, no);
});

for (const [name, path, all] of [
  ["a collection", `votes`, (db) => collection(db, "votes")],
  ["a nested collection", `sessions/${run}/feedback`, (db) => collection(db, `sessions/${run}/feedback`)],
  // It also finds what the test before left in its own collection.
  ["a collection group", `rooms/${run}/feedback`, (db) => collectionGroup(db, "feedback")],
]) {
  test(name, async () => {
    const own = `${run}-mine`, theirs = `${run}-theirs`, later = `${run}-later`;
    await server.doc(`${path}/${own}`).set({ userId: "u1", at: 1 });
    await server.doc(`${path}/${theirs}`).set({ userId: "u2", at: 2 });
    const want = await soon("a fresh client's getDocs", getDocs(all(fresh())).then(ids));
    assert.ok(want.includes(own) && !want.includes(theirs), want);

    for (const [how, know] of Object.entries({
      "read before": (db) => getDoc(doc(db, path, theirs)),
      "written before": (db) => setDoc(doc(db, path, theirs), { userId: "u2", at: 2 }),
    })) {
      const db = fresh();
      await know(db);
      assert.equal(await soon(`${how}: getDocs`, getDocs(all(db)).then(ids)), want, how);
      await know(db);
      assert.equal(await soon(`${how}: onSnapshot`, listened(all(db))), want, how);
      await know(db);
      assert.equal(await soon(`${how}: ordered`, listened(query(all(db), orderBy("at", "desc"), limit(50)))), want, how);
      // Dropped from the cache, not lost.
      assert.equal((await getDoc(doc(db, path, theirs))).get("userId"), "u2");
      const filtered = query(all(db), where("userId", "==", "u1"));
      assert.equal(await soon("with the filter", getDocs(filtered).then(ids)), want);
      assert.equal((await getCountFromServer(filtered)).data().count, want.split(",").length);
    }

    // The app shows the hidden document in a listener of its own, so the query is
    // refused, as from Firestore, and the listener goes on.
    const db = fresh();
    const seen = [];
    const ref = doc(db, path, theirs);
    let stop;
    await soon("the document", new Promise((yes, no) => {
      stop = onSnapshot(ref, (s) => { seen.push(s.exists() && s.get("at")); yes(); }, no);
    }));
    await assert.rejects(soon("the query beside it", getDocs(all(db))), { code: "permission-denied" });
    await server.doc(`${path}/${theirs}`).update({ at: 3 });
    await soon("the document's change", (async () => { while (seen.at(-1) !== 3) await new Promise((r) => setTimeout(r, 20)); })());
    assert.deepEqual(seen.filter((x) => x === false), [], "the listener saw the document go");
    stop();

    // A document that only stopped to fit is no hidden one: the SDK gets it.
    const other = fresh();
    await server.doc(`${path}/${later}`).set({ userId: "u1", at: 1 });
    const mine = query(all(other), where("userId", "==", "u1"), where("at", "==", 1));
    assert.ok((await getDocs(mine).then(ids)).includes(later));
    await server.doc(`${path}/${later}`).update({ at: 9 });
    assert.ok(!(await soon("after a change", listened(mine))).includes(later));
    await server.doc(`${path}/${later}`).delete();
  });
}
