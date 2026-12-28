// recordGroups: each batch or transaction that changes two or more
// documents leaves a manifest in _mirror_txn, which the Firebase bridge uses
// to mirror them as one Flyerbase transaction.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import {
  Timestamp,
  collection,
  connectFirestoreEmulator,
  getDocs,
  getFirestore,
  query,
  terminate,
  where,
  type Firestore,
} from "firebase/firestore";
import { FlyerbaseError } from "@flyerbase/web";
import { firestoreAdapter, groupCollection, type DataStore, type DocRef } from "../src/index.js";
import { firestoreHost } from "./emulators.js";

describe("recordGroups", { skip: firestoreHost ? false : "set FIRESTORE_EMULATOR_HOST" }, () => {
  let app: FirebaseApp;
  let fs: Firestore;
  let db: DataStore;
  let plain: DataStore;
  const run = `g${process.pid}`;

  before(async () => {
    app = initializeApp({ projectId: `demo-groups-${process.pid}` }, `groups${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    db = firestoreAdapter(fs, { recordGroups: true });
    plain = firestoreAdapter(fs);
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
  });

  const manifests = async (path: string) =>
    (await getDocs(query(collection(fs, groupCollection), where("paths", "array-contains", path)))).docs.map((d) => d.data());

  test("a transaction records its paths and deletes", async () => {
    const a = db.doc(`${run}-orders/o1`);
    const b = db.doc(`${run}-stock/s1`);
    const c = db.doc(`${run}-carts/c1`);
    await c.set({ items: 1 });
    await b.set({ left: 10 });
    await db.runTransaction(async (tx) => {
      await tx.get(a);
      tx.create(a, { total: 5 });
      tx.update(b, { left: 9 });
      tx.delete(c);
      return null;
    });
    const [m] = await manifests(a.path);
    assert.ok(m, "a manifest names the order");
    assert.deepEqual(m.paths, [a.path, b.path, c.path]);
    assert.deepEqual(m.deletes, [c.path]);
    assert.ok(m.at instanceof Timestamp);
    assert.ok((m.expireAt as Timestamp).toMillis() > Date.now() + 6 * 24 * 3600 * 1000, "expires in about a week");
  });

  test("a batch records one too, with the last write deciding a path", async () => {
    const a = db.doc(`${run}-orders/o2`);
    const b = db.doc(`${run}-stock/s2`);
    await db.batch().set(a, { total: 1 }).set(b, { left: 1 }).delete(b).commit();
    const [m] = await manifests(a.path);
    assert.deepEqual(m.paths, [a.path, b.path]);
    assert.deepEqual(m.deletes, [b.path]);
  });

  test("a commit that can't be mirrored whole is refused before it writes", async () => {
    const at = (s: DataStore, n: number, coll = "big") => Array.from({ length: n }, (_, i) => s.doc(`${run}-${coll}/d${i}`));
    const tooLarge = (e: unknown) => e instanceof FlyerbaseError && e.status === 400 && /250 mirrored documents.*249/.test(e.message);
    const batch = (s: DataStore, refs: DocRef[]) => refs.reduce((b, r) => b.set(r, { n: 1 }), s.batch());
    await assert.rejects(batch(db, at(db, 250)).commit(), tooLarge);
    await assert.rejects(
      db.runTransaction(async (tx) => {
        for (const r of at(db, 250)) tx.set(r, { n: 1 });
      }),
      tooLarge,
    );
    assert.equal((await db.collection(`${run}-big`).get()).size, 0);

    await batch(db, at(db, 249)).commit();
    assert.equal((await manifests(`${run}-big/d0`))[0].paths.length, 249);
    // Only what is mirrored counts.
    const slice = firestoreAdapter(fs, { recordGroups: { include: (p) => p.startsWith(`${run}-slice/`) } });
    await batch(slice, [...at(slice, 100, "slice"), ...at(slice, 200, "audit")]).commit();
    assert.equal((await manifests(`${run}-slice/d0`))[0].paths.length, 300);
  });

  test("one document, or recordGroups off, records nothing", async () => {
    const a = db.doc(`${run}-orders/o3`);
    await db.runTransaction(async (tx) => {
      tx.set(a, { total: 2 });
      return null;
    });
    await db.batch().set(a, { total: 3 }).commit();
    assert.equal((await manifests(a.path)).length, 0);
    const p = plain.doc(`${run}-orders/o4`);
    const q = plain.doc(`${run}-stock/s4`);
    await plain.batch().set(p, { total: 1 }).set(q, { left: 1 }).commit();
    assert.equal((await manifests(p.path)).length, 0);
  });
});
