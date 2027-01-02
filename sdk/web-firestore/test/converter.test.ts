// withConverter() and add(): an app's own objects go in and come out, with a
// converter that was written for Firebase, in either store and through the seams.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import { connectFirestoreEmulator, getFirestore, setLogLevel, terminate, type Firestore, type FirestoreDataConverter, type QueryDocumentSnapshot } from "firebase/firestore";
import { Flyerbase, increment, serverTimestamp, Timestamp } from "@flyerbase/web";
import { firestoreAdapter, liveSeam, seam, type DataStore, type DocRef, type DocSnap } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

class Post {
  constructor(
    readonly id: string,
    readonly title: string,
    readonly likes: number,
    readonly at: Date,
  ) {}
}

/** As an app has it, with Firebase's types. */
const converter: FirestoreDataConverter<Post> = {
  toFirestore(p: Partial<Record<keyof Post, unknown>>, options?: unknown) {
    const d: Record<string, unknown> = { t: p.title, likes: p.likes, at: p.at };
    if (options) for (const k of Object.keys(d)) if (d[k] === undefined) delete d[k];
    return d;
  },
  fromFirestore(s: QueryDocumentSnapshot, options) {
    const d = s.data(options);
    return new Post(s.id, d.t as string, d.likes as number, (d.at as Timestamp).toDate());
  },
};

describe("an app's own objects", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let flyerbase: DataStore;
  let firestore: DataStore;
  before(async () => {
    setLogLevel("silent");
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-c-${process.pid}` }, `c${process.pid}`);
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
  const at = new Date(1_700_000_000_000);
  /** The newest state, in any of the stores. */
  const now = <T>(db: DataStore, ref: DocRef<T>): Promise<DocSnap<T>> => db.runTransaction((tx) => tx.get(ref));

  test("go in and come out, by every way to write and to read", async () => {
    for (const [i, [name, db]] of stores().entries()) {
      const plain = db.collection(`table/conv${process.pid}-${i}/posts`);
      const posts = plain.withConverter(converter);
      const ref: DocRef<Post> = await posts.add(new Post("", "one", 1, at));
      assert.equal(ref.parent.path, plain.path, name);
      const one = (await now(db, ref)).data()!;
      assert.ok(one instanceof Post, name);
      assert.deepEqual(one, new Post(ref.id, "one", 1, at), name);
      assert.deepEqual(Object.keys((await now(db, plain.doc(ref.id))).data()!).sort(), ["at", "likes", "t"], name);

      // @ts-expect-error a Post has a title
      const wrong = () => posts.doc("x").set({ likes: 1, at, id: "x" });
      assert.ok(wrong);
      await posts.doc("b").set(new Post("b", "two", 2, at));
      await posts.doc("b").set({ likes: increment(5) }, { merge: true });
      await posts.doc("b").set({ title: "zwei", likes: 0 }, { mergeFields: ["t"] });
      await posts.doc("b").update({ "extra.x": 1 });
      assert.deepEqual((await now(db, posts.doc("b"))).data(), new Post("b", "zwei", 7, at), name);

      await posts.doc("c").create(new Post("c", "three", 3, at));
      await db.batch().create(posts.doc("d"), new Post("d", "four", 4, at)).set(posts.doc("e"), new Post("e", "five", 5, at)).set(posts.doc("c"), { title: "drei" }, { merge: true }).commit();
      await db.runTransaction(async (tx) => {
        const c = await tx.get(posts.doc("c"));
        const f = await tx.get(posts.doc("f"));
        assert.ok(c.data() instanceof Post && f.data() === undefined, name);
        tx.set(c.ref, new Post("c", c.data()!.title + "!", 33, at)).create(f.ref, new Post("f", "six", 6, at));
      });

      const q = posts.where("likes", ">", 3).orderBy("likes");
      const got = await eventually(() => q.get(), (s) => s.size === 5);
      assert.deepEqual(got.docs.map((d) => d.data()!.title), ["four", "five", "six", "zwei", "drei!"], name);
      assert.ok(got.docs.every((d) => d.data() instanceof Post) && got.changes.every((c) => c.doc.data() instanceof Post), name);
      assert.equal(got.docs[3].get("extra.x"), 1, `${name}: get() has the stored fields`);
      assert.ok((await got.docs[0].ref.get()).data() instanceof Post, name);
      assert.ok((await got.docs[0].ref.parent.doc("c").get()).data() instanceof Post, name);
      // On from a document, and without the converter.
      assert.deepEqual((await q.startAfter(got.docs[2]).limit(1).get()).docs.map((d) => d.id), ["b"], name);
      assert.equal(((await posts.withConverter(null).doc("d").get()).data() as { t: string }).t, "four", name);
      assert.equal((await q.withConverter({ toFirestore: () => ({}), fromFirestore: (s: DocSnap) => s.id }).limit(1).get()).docs[0].data(), "d", name);
      assert.equal(await q.count(), 5, name);

      const shown: (string | undefined)[] = [];
      const stops = [
        posts.doc("g").onSnapshot((s) => shown.push(s.data()?.title)),
        posts.where("t", "==", "seven").onSnapshot((s) => s.docs.forEach((d) => shown.push(d.data() instanceof Post ? "listed" : "plain"))),
      ];
      try {
        await eventually(async () => shown.length, (n) => n > 0);
        await posts.doc("g").set({ title: "seven", likes: 0, at: serverTimestamp() } as unknown as Post);
        await eventually(async () => shown, (s) => s.includes("seven") && s.includes("listed"));
      } finally {
        for (const stop of stops) stop();
      }
      assert.ok(shown.includes(undefined) && shown.includes("seven") && shown.includes("listed") && !shown.includes("plain"), `${name}: ${shown.join()}`);
    }
  });

  test("a list goes on in the other store, from a document with a converter", async () => {
    const path = `table/over${process.pid}/posts`;
    for (const [n, id] of ["a", "b", "c"].entries()) for (const db of [flyerbase, firestore]) await db.doc(`${path}/${id}`).set({ t: id, likes: n, at });
    for (const [from, to] of [[flyerbase, firestore], [firestore, flyerbase]]) {
      const list = (db: DataStore) => db.collection(path).withConverter(converter).orderBy("likes");
      const first = await eventually(() => list(from).limit(1).get(), (s) => s.size === 1);
      const next = await eventually(() => list(to).startAfter(first.docs[0]).get(), (s) => s.size === 2);
      assert.deepEqual(next.docs.map((d) => d.data()!.title), ["b", "c"]);
    }
  });
});
