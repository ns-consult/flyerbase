// The shared query table (internal/query/testdata/match_cases.json), which
// the server and the web SDK's client-side matching already agree on, run as
// real queries against Flyerbase and against Firestore through the adapter.
// Each case gets its own collection in each store.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { initializeApp, deleteApp, type FirebaseApp } from "firebase/app";
import { connectFirestoreEmulator, getFirestore, setLogLevel, terminate, type Firestore } from "firebase/firestore";
import { Flyerbase, average, count, filter, or, sum, type FilterShape } from "@flyerbase/web";
import { firestoreAdapter, type Data, type DataStore, type QueryRef, type WhereOp } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

interface Shape {
  where?: FilterShape[];
  orderBy?: { field: string; direction?: "asc" | "desc" }[];
}
const cases = JSON.parse(readFileSync(new URL("../../../../internal/query/testdata/match_cases.json", import.meta.url), "utf8")) as {
  match: (Shape & { path?: string; data: Data; want: boolean })[];
  compare: (Shape & { a: [string, Data]; b: [string, Data]; want: number | null })[];
};

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;

function shaped(q: QueryRef, s: Shape): QueryRef {
  for (const w of s.where ?? []) q = "field" in w ? q.where(w.field, w.op, w.value) : q.where(w);
  for (const o of s.orderBy ?? []) q = q.orderBy(o.field, o.direction ?? "asc");
  return q;
}

describe("the shared query table, as queries on both stores", { skip }, () => {
  let emu: Emulator;
  let app: FirebaseApp;
  let fs: Firestore;
  let stores: [string, DataStore][];

  before(async () => {
    setLogLevel("silent");
    emu = await startEmulator();
    app = initializeApp({ projectId: `demo-table-${process.pid}` }, `table${process.pid}`);
    fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    stores = [
      ["flyerbase", new Flyerbase({ url: emu.url, token: token({ sub: "adapter-test", kind: "workload", roles: ["test"] }) })],
      ["firestore", firestoreAdapter(fs)],
    ];
  });
  after(async () => {
    if (fs) await terminate(fs);
    if (app) await deleteApp(app);
    await emu?.stop();
  });

  test("match: the document is in the results exactly when the table says", async () => {
    for (const [name, db] of stores) {
      for (const [i, c] of cases.match.entries()) {
        const coll = `table/m${i}/items`;
        const id = c.path ? c.path.slice(c.path.lastIndexOf("/") + 1) : "d";
        await db.doc(`${coll}/${id}`).set(c.data);
        await db.doc(`${coll}/probe`).set({ probe: true });
        // The probe document is there once the projection has both writes.
        await eventually(() => db.collection(coll).get(), (s) => s.size === 2);
        const got = (await shaped(db.collection(coll), c).get()).docs.some((d) => d.id === id);
        assert.equal(got, c.want, `${name}: match ${i} ${JSON.stringify(c)}`);
      }
    }
  });

  test("compare: the two documents come back in the table's order", async () => {
    // Orders of the cases the table calls not comparable (want null): the
    // client can't order them, so it waits for the server; the two stores
    // must still agree with each other.
    const unordered = new Map<number, Record<string, string[]>>();
    for (const [name, db] of stores) {
      for (const [i, c] of cases.compare.entries()) {
        const key = `compare ${i}`;
        const coll = `table/c${i}/items`;
        const id = (p: string) => p.slice(p.lastIndexOf("/") + 1);
        await db.doc(`${coll}/${id(c.a[0])}`).set(c.a[1]);
        await db.doc(`${coll}/${id(c.b[0])}`).set(c.b[1]);
        await eventually(() => db.collection(coll).get(), (s) => s.size === 2);
        const ids = (await shaped(db.collection(coll), c).get()).docs.map((d) => d.id);
        if (c.want === null) {
          unordered.set(i, { ...unordered.get(i), [name]: ids });
          continue;
        }
        const want = c.want < 0 ? [id(c.a[0]), id(c.b[0])] : [id(c.b[0]), id(c.a[0])];
        assert.deepEqual(ids, want, `${name}: ${key} ${JSON.stringify(c)}`);
      }
    }
    assert.ok(unordered.size > 0);
    for (const [i, got] of unordered) assert.deepEqual(got.firestore, got.flyerbase, `compare ${i}: both stores order it alike`);
  });

  test("aggregations agree on both stores", async () => {
    const want = [
      // { m: 1 } lacks n, so a request that sums n leaves it out of the count.
      { n: 4, s: 6.5, a: 6.5 / 3 },
      { n: 2, s: 5.5, a: 2.75 },
      { n: 2, s: 3, a: 3 },
      { n: 0, s: 0, a: null },
    ];
    for (const [name, db] of stores) {
      const coll = "table/agg/items";
      const docs: Data[] = [{ n: 1 }, { n: 2.5 }, { n: "x" }, { m: 1 }, { n: 3 }];
      for (const [i, d] of docs.entries()) await db.doc(`${coll}/d${i}`).set(d);
      await eventually(() => db.collection(coll).get(), (s) => s.size === docs.length);
      const spec = { n: count(), s: sum("n"), a: average("n") };
      const got = [
        (await db.collection(coll).aggregate(spec)).data,
        (await db.collection(coll).where("n", ">=", 2).aggregate(spec)).data,
        // Strings sort after numbers, so the first two by n desc are "x" and 3.
        (await db.collection(coll).orderBy("n", "desc").limit(2).aggregate(spec)).data,
        (await db.collection(coll).where("n", "==", 99).aggregate(spec)).data,
      ];
      assert.deepEqual(got, want, name);
      assert.equal(await db.collection(coll).where(or(filter("n", "==", 1), filter("m", "==", 1))).count(), 2, name);
    }
  });
});
