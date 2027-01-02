// The live seam through a promotion and a rollback, with two tabs, open
// listeners, old references, and a device that was offline meanwhile (#1043).
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { deleteApp, initializeApp, type FirebaseApp } from "firebase/app";
import { connectFirestoreEmulator, disableNetwork, enableNetwork, getFirestore, terminate, type Firestore } from "firebase/firestore";
import { Flyerbase, FlyerbaseError, GeoPoint, Timestamp, memoryCache, type Cache } from "@flyerbase/web";
import { RouteChangedError, firestoreAdapter, liveSeam, type DataStore, type DocSnap, type OutstandingWrite, type QueryRef, type QuerySnap } from "../src/index.js";
import { eventually, firestoreHost, pg, startEmulator, token, type Emulator } from "./emulators.js";

const skip = !pg ? "set FLYERBASE_TEST_PG" : !firestoreHost ? "set FIRESTORE_EMULATOR_HOST" : false;
const until = (check: () => boolean | Promise<boolean>) => eventually(async () => check(), (ok) => ok).then((ok) => assert.ok(ok, `timed out: ${check}`));

/** Counts how often each subscription of a store is opened and released. */
function counted(store: DataStore): { store: DataStore; subs: { released: number }[] } {
  const subs: { released: number }[] = [];
  const wrap = <T extends object>(o: T): T =>
    new Proxy(o, {
      get(t, k) {
        const v = Reflect.get(t, k, t) as unknown;
        if (typeof v !== "function") return v;
        if (k === "onSnapshot") {
          return (...a: unknown[]) => {
            const stop = (v as (...a: unknown[]) => () => void).apply(t, a);
            const sub = { released: 0 };
            subs.push(sub);
            return () => {
              sub.released++;
              stop();
            };
          };
        }
        if (["collection", "collectionGroup", "where", "orderBy", "limit"].includes(k as string)) return (...a: unknown[]) => wrap((v as (...a: unknown[]) => object).apply(t, a));
        return (v as (...a: unknown[]) => unknown).bind(t);
      },
    });
  const doc = store.doc.bind(store);
  const s = wrap(store);
  return { store: new Proxy(s, { get: (t, k) => (k === "doc" ? (p: string) => ({ onSnapshot: wrap(doc(p)).onSnapshot, get: () => doc(p).get() }) : Reflect.get(t, k)) }), subs };
}

describe("a live seam", { skip }, () => {
  let emu: Emulator;
  let n = 0;
  const project = `demo-live-${process.pid}`;
  const open: { app: FirebaseApp; fs: Firestore }[] = [];

  /** Says who may write to Firestore, as deployed Security Rules do. */
  const firestoreFence = async (up: boolean) => {
    const content = `service cloud.firestore { match /databases/{db}/documents { match /{p=**} { allow read: if true; allow write: if ${!up}; } } }`;
    const r = await fetch(`http://${firestoreHost}/emulator/v1/projects/${project}:securityRules`, { method: "PUT", body: JSON.stringify({ rules: { files: [{ name: "f", content }] } }) });
    assert.ok(r.ok, await r.text());
  };
  /** One browser tab: its own Firebase app, Flyerbase client and flags. */
  const tab = (cache: Cache = memoryCache()) => {
    const app = initializeApp({ projectId: project }, `live${process.pid}-${++n}`);
    const fs = getFirestore(app);
    const [host, port] = firestoreHost!.split(":");
    connectFirestoreEmulator(fs, host, Number(port));
    open.push({ app, fs });
    const state = { online: true, fenced: false };
    const flyerbase = new Flyerbase({
      url: emu.url,
      token: () => token({ sub: "live-test", kind: "workload", roles: state.fenced ? ["test", "fenced"] : ["test"] }),
      cache,
      offlineWrites: true,
      fetch: ((...a: Parameters<typeof fetch>) => (state.online ? fetch(...a) : Promise.reject(new TypeError("offline")))) as typeof fetch,
    });
    const firestore = firestoreAdapter(fs);
    const flags = { read: false, write: false };
    const late: OutstandingWrite[] = [];
    const flag = (k: string) => flags[k.split(".")[2] as "read" | "write"];
    const seam = liveSeam({ flyerbase, firestore, flag, onLateWrite: (w) => late.push(w) });
    return {
      seam, flyerbase, firestore, flags, late, state, flag,
      posts: seam.store("posts"),
      /** The new flags reach this tab. */
      flip: (on: boolean) => {
        flags.read = flags.write = on;
        seam.refresh();
      },
      offline: async () => {
        state.online = false;
        await disableNetwork(fs);
      },
      back: async () => {
        state.online = true;
        await enableNetwork(fs);
        void flyerbase.flushPendingWrites();
      },
    };
  };
  const changed = (owner: string) => (e: unknown) => e instanceof RouteChangedError && e.owner === owner && e.conflict;
  /** What the bridge does. */
  const both = async (t: ReturnType<typeof tab>, path: string, data: Record<string, unknown>) => {
    await t.firestore.doc(path).set(data);
    await t.flyerbase.doc(path).set(data);
  };
  const has = async (s: DataStore, path: string, title: string | undefined) => {
    const d = await eventually(() => s.doc(path).get(), (d) => d.get("title") === title);
    assert.equal(d.get("title"), title);
  };

  before(async () => {
    emu = await startEmulator();
    await firestoreFence(false);
  });
  after(async () => {
    for (const { app, fs } of open) {
      await terminate(fs);
      await deleteApp(app);
    }
    await emu?.stop();
  });

  test("listeners in two tabs follow a promotion and a rollback", async () => {
    const c = "posts/two/items";
    const tabs = [tab(), tab()];
    await both(tabs[0], `${c}/a`, { title: "one", n: 1 });
    await both(tabs[0], `${c}/b`, { title: "one", n: 2 });
    await eventually(() => tabs[0].flyerbase.collection(c).get(), (q) => q.size === 2);
    const seen = tabs.map((t) => {
      const fb = counted(t.flyerbase);
      const fs = counted(t.firestore);
      const seam = liveSeam({ flyerbase: fb.store, firestore: fs.store, flag: t.flag });
      const s = seam.store("posts");
      const docs: DocSnap[] = [];
      const queries: QuerySnap[] = [];
      const stops = [s.doc(`${c}/a`).onSnapshot((d) => docs.push(d)), s.collection(c).orderBy("n").onSnapshot((q) => queries.push(q))];
      return { t, seam, fb, fs, docs, queries, stops, title: () => [docs.at(-1)?.get("title"), queries.at(-1)?.docs[0]?.get("title")].join() };
    });
    // Both documents: Firestore may first show the one it has from the other listener.
    await until(() => seen.every((s) => s.title() === "one,one" && s.queries.at(-1)!.size === 2));

    // The first tab moves; the second one doesn't know yet.
    const flip = (i: number, on: boolean) => {
      tabs[i].flags.read = tabs[i].flags.write = on;
      seen[i].seam.refresh();
      seen[i].seam.refresh();
    };
    flip(0, true);
    const before = seen[0].queries.length;
    await until(() => seen[0].queries.length > before);
    assert.deepEqual(seen[0].queries[before].changes, [], "the same documents aren't added again");
    await tabs[0].flyerbase.doc(`${c}/a`).set({ title: "two", n: 1 });
    await until(() => seen[0].title() === "two,two");
    assert.deepEqual(seen[0].queries.at(-1)!.changes.map((x) => [x.type, x.doc.id]), [["modified", "a"]]);
    assert.equal(seen[1].title(), "one,one");

    // The second one moves, and gets what it missed as changes.
    const missed = seen[1].queries.length;
    flip(1, true);
    await until(() => seen[1].title() === "two,two");
    assert.deepEqual(seen[1].queries.slice(missed).flatMap((q) => q.changes.map((x) => [x.type, x.doc.id])), [["modified", "a"]]);

    // Back, with a delete and an add that the bridge has brought.
    await tabs[0].firestore.doc(`${c}/b`).delete();
    await tabs[0].firestore.doc(`${c}/c`).set({ title: "three", n: 0 });
    await tabs[0].firestore.doc(`${c}/a`).set({ title: "two", n: 1 });
    const at = seen.map((s) => s.queries.length);
    for (const i of [0, 1]) flip(i, false);
    await until(() => seen.every((s) => s.title() === "two,three" && s.queries.at(-1)!.docs.map((d) => d.id).join() === "c,a"));
    // A view that only applies changes has the right documents. (Firestore may show its cache first, so "a" can change twice.)
    for (const [i, s] of seen.entries()) {
      const view = new Map(s.queries[at[i] - 1].docs.map((d) => [d.id, d.get("title")]));
      const changes = s.queries.slice(at[i]).flatMap((q) => q.changes);
      for (const { type, doc } of changes) {
        assert.equal(view.has(doc.id), type !== "added", `${type} ${doc.id}`);
        if (type === "removed") view.delete(doc.id);
        else view.set(doc.id, doc.get("title"));
      }
      assert.deepEqual([...view].sort(), [["a", "two"], ["c", "three"]]);
    }

    for (const s of seen) for (const stop of [...s.stops, ...s.stops]) stop();
    const calls = seen.map((s) => [s.docs.length, s.queries.length]);
    for (const s of seen) {
      assert.deepEqual([s.fs.subs, s.fb.subs].map((x) => x.map((y) => y.released)), [[1, 1, 1, 1], [1, 1]], "each subscription is released once");
    }
    await tabs[0].firestore.doc(`${c}/a`).set({ title: "four", n: 1 });
    flip(0, true);
    await new Promise((r) => setTimeout(r, 200));
    assert.deepEqual(seen.map((s) => [s.docs.length, s.queries.length]), calls, "nothing after the end");
  });

  test("documents with a time, a place and a reference aren't changes when the side does", async () => {
    const t = tab();
    const rows = t.seam.store("table");
    const coll = `table/live${n}/items`;
    for (const id of ["a", "b"]) await both(t, `${coll}/${id}`, { at: new Timestamp(1766000000, 123456000), where: new GeoPoint(1, 2), author: rows.doc("table/u1") });
    await eventually(() => t.flyerbase.collection(coll).get(), (q) => q.size === 2);
    const seen: QuerySnap[] = [];
    const stop = rows.collection(coll).onSnapshot((q) => seen.push(q), (e) => assert.fail(e));
    await until(() => seen.at(-1)?.size === 2);
    const before = seen.length;
    t.flip(true);
    await until(() => seen.length > before);
    stop();
    assert.deepEqual(seen.slice(before).flatMap((q) => q.changes), []);
    assert.ok(seen.at(-1)!.docs[0].get("at") instanceof Timestamp);
  });

  test("old references write to the owner, and a transaction stays on one side", async () => {
    const t = tab();
    const a = t.posts.doc("posts/ref-a");
    const b = t.posts.collection("posts").doc("ref-b");
    const batch = t.posts.batch().set(a, { title: "batch" }).set(b, { title: "batch" });
    await a.set({ title: "firestore" });
    await has(t.firestore, "posts/ref-a", "firestore");
    t.flip(true);
    // The references, and the batch, were made before the switch.
    await a.set({ title: "flyerbase" });
    await has(t.flyerbase, "posts/ref-a", "flyerbase");
    await has(t.firestore, "posts/ref-a", "firestore");
    await batch.commit();
    await has(t.flyerbase, "posts/ref-b", "batch");
    await has(t.firestore, "posts/ref-b", undefined);
    await assert.rejects(batch.commit(), /was committed/);

    // A rollback in the middle of a transaction.
    for (const to of [false, true]) {
      const from = to ? "firestore" : "flyerbase";
      let runs = 0;
      const tx = () =>
        t.posts.runTransaction(async (tx) => {
          const was = await tx.get(a);
          if (++runs === 1) t.flip(to);
          tx.set(a, { title: `${was.get("title")} again` });
        });
      const was = (await t.posts.doc("posts/ref-a").get()).get("title");
      await assert.rejects(tx(), changed(from));
      assert.equal(runs, 1);
      await has(t[from], "posts/ref-a", was as string);
      await tx();
      await has(to ? t.flyerbase : t.firestore, "posts/ref-a", `${to ? "batch" : "firestore"} again`);
    }
    assert.deepEqual(await t.seam.outstanding(), []);
    assert.throws(() => t.posts.batch().set(t.firestore.doc("posts/x"), {}), /another store/);
  });

  test("a batch or a transaction can't span slices with two owners", async () => {
    const t = tab();
    const seam = liveSeam({ flyerbase: t.flyerbase, firestore: t.firestore, flag: (k) => k === "fb.moved.write" });
    const [here, there] = [seam.store("here").doc("posts/span-a"), seam.store("moved").doc("posts/span-b")];
    await assert.rejects(seam.store("here").batch().set(here, { title: "x" }).set(there, { title: "x" }).commit(), changed("firestore"));
    await assert.rejects(seam.store("moved").runTransaction(async (tx) => void tx.set(there, { title: "x" }).set(here, { title: "x" })), changed("flyerbase"));
    for (const p of ["span-a", "span-b"]) for (const s of [t.firestore, t.flyerbase]) await has(s, `posts/${p}`, undefined);
  });

  test("a disconnected client comes back after the switch, with the fence up", async () => {
    const t = tab();
    await both(t, "posts/off", { title: "before" });
    const titles: unknown[] = [];
    const stop = t.posts.doc("posts/off").onSnapshot((d) => titles.push(d.get("title")));
    await until(() => titles.at(-1) === "before");
    await t.offline();
    const write = t.posts.doc("posts/off").set({ title: "written offline" });
    write.catch(() => undefined);
    const [w] = await t.seam.outstanding("posts");
    assert.deepEqual([w.owner, w.kind, w.paths, w.slice], ["firestore", "write", ["posts/off"], "posts"]);
    assert.deepEqual(await t.seam.outstanding("other"), []);

    // Meanwhile the slice moves, and the fence keeps old writers out.
    await firestoreFence(true);
    try {
      const other = tab();
      other.flip(true);
      await other.posts.doc("posts/off").set({ title: "on flyerbase" });

      // The flags arrive first: a newer write can't overtake the one on its way.
      t.flip(true);
      await assert.rejects(t.posts.doc("posts/off").set({ title: "newer" }), /earlier write to firestore has no answer yet/);
      await assert.rejects(t.posts.batch().delete(t.posts.doc("posts/off")).commit(), changed("flyerbase"));
      await t.back();
      await assert.rejects(write, (e) => changed("firestore")(e) && ((e as Error).cause as FlyerbaseError).status === 403);
      await t.seam.settled("firestore");
      assert.deepEqual(await t.seam.outstanding(), []);
      await until(() => titles.at(-1) === "on flyerbase");
      await t.posts.doc("posts/off").set({ title: "made again" });
      await until(() => titles.at(-1) === "made again");
      await has(t.firestore, "posts/off", "before");
      assert.deepEqual(t.late, []);

      // One that still has the old flags is refused, and gets through once it has the new ones.
      const old = tab();
      await assert.rejects(old.posts.doc("posts/off").set({ title: "old flags" }), (e) => e instanceof FlyerbaseError && e.status === 403 && !(e instanceof RouteChangedError));
      old.flip(true);
      await old.posts.doc("posts/off").set({ title: "new flags" });
      await until(() => titles.at(-1) === "new flags");
    } finally {
      stop();
      await firestoreFence(false);
    }
  });

  test("without a fence the late write lands on the old side, and is reported", async () => {
    const t = tab();
    await t.offline();
    const write = t.posts.doc("posts/late").set({ title: "late" });
    t.flip(true);
    let settled = false;
    const done = t.seam.settled("firestore").then(() => (settled = true));
    await new Promise((r) => setTimeout(r, 100));
    assert.equal(settled, false);
    await t.back();
    await write;
    await done;
    await has(t.firestore, "posts/late", "late");
    assert.deepEqual(t.late.map((w) => [w.owner, w.paths]), [["firestore", ["posts/late"]]]);
  });

  test("after a rollback, Flyerbase's offline queue has a known owner too", async () => {
    const cache = memoryCache();
    const t = tab(cache);
    t.flip(true);
    await t.posts.doc("posts/q1").set({ title: "one" });
    t.state.online = false;
    const write = t.posts.doc("posts/q1").set({ title: "queued" });
    write.catch(() => undefined);
    await until(async () => (await t.flyerbase.pendingWrites()).length === 1);
    assert.deepEqual((await t.seam.outstanding()).map((w) => [w.owner, w.paths]), [["flyerbase", ["posts/q1"]]], "listed once");
    t.flip(false);
    await assert.rejects(t.posts.doc("posts/q1").set({ title: "newer" }), changed("firestore"));
    t.state.fenced = true;
    await t.back();
    await assert.rejects(write, changed("flyerbase"));
    await t.seam.settled("flyerbase");
    await has(t.flyerbase, "posts/q1", "one");

    // A page that was closed leaves its queue to the next one.
    await cache.addPending({ op: "set", path: "posts/q2", data: { title: "from the last page" }, idempotencyKey: "k".repeat(32) } as never);
    const next = tab(cache);
    next.state.online = false;
    assert.deepEqual((await next.seam.outstanding()).map((w) => [w.slice, w.owner, w.paths]), [[undefined, "flyerbase", ["posts/q2"]]]);
    next.state.online = true;
    await next.seam.settled("flyerbase");
    assert.deepEqual(await next.seam.outstanding(), []);
    await has(next.flyerbase, "posts/q2", "from the last page");
  });
});

test("late callbacks are dropped, and a refused listener starts again on the other side", () => {
  type Sub = { next: (s: QuerySnap) => void; error: (e: Error) => void; released: number };
  const fake = () => {
    const subs: Sub[] = [];
    const q = { onSnapshot: (next: Sub["next"], error: Sub["error"]) => (subs.push({ next, error, released: 0 }), () => void subs.at(-1)!.released++) } as unknown as QueryRef;
    return { subs, store: { collection: () => q } as unknown as DataStore };
  };
  const [a, b] = [fake(), fake()];
  let on = false;
  const seam = liveSeam({ firestore: a.store, flyerbase: b.store, flag: () => on });
  const got: unknown[] = [];
  const stop = seam.store("posts").collection("posts").onSnapshot((s) => got.push(s), (e) => got.push(e.message));
  const snap = (name: string) => ({ name, docs: [], changes: [] }) as unknown as QuerySnap;
  const first = snap("first");
  a.subs[0].next(first);
  a.subs[0].error(new Error("denied"));
  on = true;
  // Any use of the slice moves it, not only refresh.
  seam.route("posts");
  assert.deepEqual([a.subs[0].released, b.subs.length], [1, 1]);
  a.subs[0].next(snap("late"));
  a.subs[0].error(new Error("late"));
  assert.deepEqual(got, [first, "denied"]);
  b.subs[0].error(new Error("on the new side"));
  on = false;
  seam.refresh();
  assert.equal(a.subs.length, 2);
  seam.close();
  stop();
  a.subs[1].next(snap("late"));
  assert.deepEqual(got, [first, "denied", "on the new side"]);
  assert.deepEqual([a.subs.map((s) => s.released), b.subs.map((s) => s.released)], [[1, 1], [1]]);
});
