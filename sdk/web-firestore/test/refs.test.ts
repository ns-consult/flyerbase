// From a snapshot to its document, its collection and what is under it, and
// where a list's changes go: the same in either store and through the seams.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import { connectFirestoreEmulator, getFirestore, setLogLevel, terminate, type Firestore } from "firebase/firestore";
import { Flyerbase } from "@flyerbase/web";
import { firestoreAdapter, liveSeam, seam, type DataStore, type QuerySnap } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

describe("from a snapshot to its document", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let flyerbase: DataStore;
  let firestore: DataStore;
  before(async () => {
    setLogLevel("silent");
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-r-${process.pid}` }, `r${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    flyerbase = new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) });
    firestore = firestoreAdapter(fs);
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  const stores = (): [string, DataStore][] => [
    ["flyerbase", flyerbase],
    ["firestore", firestore],
    ["seam", seam({ flyerbase, firestore, flag: () => true }).store("table")],
    ["live seam", liveSeam({ flyerbase, firestore, flag: () => false }).store("table")],
  ];

  test("read, then write through the snapshot's reference, and go up and down", async () => {
    for (const [i, [name, db]] of stores().entries()) {
      const top = db.doc(`table/refs${process.pid}-${i}`);
      const items = top.collection("items");
      assert.equal(items.path, `${top.path}/items`, name);
      assert.equal(items.parent!.path, top.path, name);
      assert.equal(top.parent.path, "table", name);
      assert.equal(top.parent.parent, null, name);
      assert.equal(top.collection("items/a/more").parent!.parent.path, items.path, name);
      for (const [n, id] of ["a", "b", "c"].entries()) await items.doc(id).set({ n });
      const all = await eventually(() => items.orderBy("n").get(), (s) => s.size === 3);
      const seen: string[] = [];
      all.forEach((d) => seen.push(d.ref.path));
      assert.deepEqual(seen, ["a", "b", "c"].map((id) => `${items.path}/${id}`), name);
      assert.deepEqual(all.changes.map((c) => [c.type, c.oldIndex, c.newIndex]), [["added", -1, 0], ["added", -1, 1], ["added", -1, 2]], name);

      await all.docs[0].ref.update({ n: 5 });
      await db.batch().delete(all.docs[1].ref).set(all.changes[2].doc.ref, { n: 6 }).commit();
      const left = await eventually(() => items.orderBy("n").get(), (s) => s.size === 2 && s.docs[1].get("n") === 6);
      assert.deepEqual(left.docs.map((d) => d.get("n")), [5, 6], name);

      const missing = await items.doc("none").get();
      assert.equal(missing.exists, false, name);
      await missing.ref.set({ n: 7 });
      await db.runTransaction(async (tx) => {
        const s = await tx.get(left.docs[0].ref);
        tx.update(s.ref, { n: (s.get("n") as number) + 10 });
      });
      const a = await eventually(() => items.doc("a").get(), (s) => s.get("n") === 15);
      assert.equal(a.ref.parent.parent!.path, top.path, name);
      // Firestore's own snapshot is still there to go on from.
      assert.equal((await eventually(() => items.orderBy("n").startAt(a).get(), (s) => s.size === 1)).docs[0].id, "a", name);
    }
  });

  test("while writes go to the other side, a snapshot's reference writes there", async () => {
    const path = `table/split${process.pid}`;
    await flyerbase.doc(path).set({ n: 1 });
    await firestore.doc(path).set({ n: 1 });
    const flags = { flyerbase, firestore, flag: (k: string) => k.endsWith(".read") };
    for (const [n, db] of [seam(flags).store("table"), liveSeam(flags).store("table")].entries()) {
      const s = await db.doc(path).get();
      const listed = (await eventually(() => db.collection("table").where("__name__", "==", `split${process.pid}`).get(), (q) => q.size === 1)).docs[0];
      await s.ref.update({ [`one${n}`]: true });
      await db.batch().update(listed.ref, { [`two${n}`]: true }).commit();
      await db.runTransaction(async (tx) => void tx.update((await tx.get(listed.ref)).ref, { [`three${n}`]: true }));
      const there = (await firestore.doc(path).get()).data()!;
      assert.deepEqual([there[`one${n}`], there[`two${n}`], there[`three${n}`]], [true, true, true]);
    }
    assert.deepEqual((await flyerbase.doc(path).get()).data(), { n: 1 });
  });

  test("the places of a listener's changes, applied one by one, give its list", async () => {
    for (const [i, [name, db]] of stores().entries()) {
      const c = db.collection(`table/places${process.pid}-${i}/items`);
      for (const [n, id] of ["a", "b", "c", "d"].entries()) await c.doc(id).set({ n: n * 10 });
      await eventually(() => c.get(), (s) => s.size === 4);
      const list: string[] = [];
      const wrong: string[] = [];
      const ids = (s: QuerySnap) => s.docs.map((d) => d.ref.id).join("");
      const stop = c.orderBy("n").onSnapshot((s) => {
        for (const ch of s.changes) {
          if (ch.oldIndex >= 0 && list.splice(ch.oldIndex, 1)[0] !== ch.doc.id) wrong.push(`${ch.type} ${ch.doc.id} from ${ch.oldIndex}`);
          if (ch.newIndex >= 0) list.splice(ch.newIndex, 0, ch.doc.id);
        }
        if (list.join("") !== ids(s)) wrong.push(`${list.join("")} for ${ids(s)}`);
      });
      const shows = (want: string) => eventually(async () => list.join(""), (l) => l === want);
      try {
        await shows("abcd");
        await c.doc("a").update({ n: 25 });
        await shows("bcad");
        await db.batch().update(c.doc("d"), { n: 1 }).delete(c.doc("c")).update(c.doc("b"), { n: 50 }).set(c.doc("e"), { n: 2 }).commit();
        await shows("deab");
      } finally {
        stop();
      }
      assert.deepEqual(wrong, [], name);
      assert.equal(list.join(""), "deab", name);
    }
  });
});
