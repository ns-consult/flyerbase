import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, FlyerbaseError, Transaction, average, count, documentId, fieldPath, filter, or, sum, type QuerySnapshot, type DocumentSnapshot } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const post = (owner: string, extra: Record<string, unknown> = {}) => ({
  owner,
  visibility: "private",
  published: false,
  readers: [],
  title: "t",
  ...extra,
});

/** Collects listener callbacks and waits for the next one. */
function collector<T>() {
  const queue: T[] = [];
  let wake: (() => void) | undefined;
  return {
    push(v: T) {
      queue.push(v);
      wake?.();
    },
    async next(ms = 5000): Promise<T> {
      const deadline = Date.now() + ms;
      while (queue.length === 0) {
        if (Date.now() > deadline) throw new Error("no callback");
        await new Promise<void>((r) => {
          wake = r;
          setTimeout(r, 50);
        });
      }
      return queue.shift()!;
    },
  };
}

/** Takes callbacks until one satisfies ok, and returns it. */
async function until<T>(c: { next(ms?: number): Promise<T> }, ok: (v: T) => boolean): Promise<T> {
  for (;;) {
    const v = await c.next();
    if (ok(v)) return v;
  }
}

describe("against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let alice: Flyerbase;
  let bob: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    alice = new Flyerbase({ url: emu.url, token: () => token("alice") });
    bob = new Flyerbase({ url: emu.url, token: token("bob") });
  });
  after(async () => emu?.stop());

  test("documents: create, get, update, set, delete, preconditions", async () => {
    const ref = alice.collection("posts").doc("d1");
    const w = await ref.create(post("alice"));
    assert.equal(w.path, "posts/d1");
    const snap = await ref.get({ minVersion: w.version });
    assert.equal(snap.exists, true);
    assert.equal(snap.get("owner"), "alice");
    assert.equal(snap.version, w.version);

    const u = await ref.update({ title: "new" }, { ifVersion: w.version });
    await assert.rejects(ref.update({ title: "stale" }, { ifVersion: w.version }), (e: FlyerbaseError) => e.conflict);
    assert.equal((await ref.get({ minVersion: u.version })).get("title"), "new");

    await assert.rejects(bob.doc("posts/d1").get(), (e: FlyerbaseError) => e.status === 403);
    const d = await ref.delete();
    assert.equal((await ref.get({ minVersion: d.version })).exists, false);
  });

  test("queries and pages", async () => {
    let v = 0;
    for (let i = 0; i < 5; i++) {
      v = (await alice.doc(`posts/q${i}`).set(post("alice", { title: `q${i}` }))).version;
    }
    const q = alice.collection("posts").where("owner", "==", "alice").orderBy("title").limit(3);
    const p1 = await q.get({ minVersion: v });
    assert.deepEqual(
      p1.docs.map((d) => d.id),
      ["q0", "q1", "q2"],
    );
    assert.ok(p1.nextCursor);
    const p2 = await q.startAfter(p1.nextCursor!).get();
    assert.deepEqual(
      p2.docs.map((d) => d.id),
      ["q3", "q4"],
    );

    // OR and document id filters, and aggregations over the same query.
    const either = alice.collection("posts").where(or(filter("title", "==", "q1"), filter(documentId(), "in", ["q3", "posts/q4"]))).limit(10);
    assert.deepEqual(
      (await either.get()).docs.map((d) => d.id),
      ["q1", "q3", "q4"],
    );
    assert.equal(await either.count(), 3);
    assert.equal(await either.count({ upTo: 2 }), 2);
    const agg = await either.aggregate({ n: count(), s: sum("title"), a: average("title") });
    assert.deepEqual(agg.data, { n: 3, s: 0, a: null });
    assert.ok(agg.readAt >= v);
    assert.equal(await alice.collection("posts").where(fieldPath("owner"), "==", "alice").limit(2).count(), 2);
  });

  test("batch and transaction", async () => {
    const a = alice.doc("posts/t1");
    const b = alice.doc("posts/t2");
    const res = await alice.batch().create(a, post("alice", { title: "1" })).create(b, post("alice", { title: "1" })).commit();
    assert.equal(res.writes.length, 2);
    assert.equal(res.writes[1].version, res.writes[0].version + 1);

    // Two transactions race to bump t1's title; one retries.
    let runs = 0;
    const bump = () =>
      alice.runTransaction(async (tx) => {
        runs++;
        const s = await tx.get(a);
        await new Promise((r) => setTimeout(r, 50));
        tx.update(a, { title: String(Number(s.get("title")) + 1) });
      });
    await Promise.all([bump(), bump()]);
    assert.ok(runs >= 3, `runs ${runs}`);
    // t1 and t2 took two sequences, and each transaction commit takes one.
    const last = await a.get({ minVersion: res.writes[0].version + 3 });
    assert.equal(last.get("title"), "3");
  });

  test("a transaction retry reads at least the version its conflict reported", async () => {
    const ref = alice.doc("posts/tf1");
    const w = await ref.create(post("alice", { title: "0" }));
    await ref.get({ minVersion: w.version });
    // Record the reads; the first attempt loses to a write made after its read.
    const gets: string[] = [];
    const db = new Flyerbase({
      url: emu.url,
      token: () => token("alice"),
      fetch: (input, init) => {
        const u = String(input instanceof Request ? input.url : input);
        if ((init?.method ?? "GET") === "GET" && u.includes("/posts/tf1")) gets.push(new URL(u).searchParams.get("minVersion") ?? "");
        return fetch(input, init);
      },
    });
    let won = 0;
    let runs = 0;
    await db.runTransaction(async (tx) => {
      runs++;
      const s = await tx.get(db.doc("posts/tf1"));
      if (runs === 1) won = (await alice.doc("posts/tf1").update({ title: "other" })).version;
      tx.update(db.doc("posts/tf1"), { title: `${s.get("title")}+1` });
    });
    assert.equal(runs, 2);
    assert.deepEqual(gets, ["", String(won)]);
    assert.equal((await ref.get({ minVersion: won + 1 })).get("title"), "other+1");
  });

  test("a transaction runs again when a retry's read has not caught up", async () => {
    const ref = alice.doc("posts/tf2");
    const w = await ref.create(post("alice", { title: "0" }));
    await ref.get({ minVersion: w.version });
    // The projection is behind for the first two reads that name a version.
    let behind = 2;
    const db = new Flyerbase({
      url: emu.url,
      token: () => token("alice"),
      fetch: (input, init) => {
        const u = String(input instanceof Request ? input.url : input);
        if (u.includes("/posts/tf2?minVersion=") && behind-- > 0) {
          return Promise.resolve(new Response(JSON.stringify({ error: "projection has not caught up" }), { status: 503 }));
        }
        return fetch(input, init);
      },
    });
    let won = 0;
    const append = (maxAttempts: number) => {
      let runs = 0;
      const done = db.runTransaction(
        async (tx) => {
          runs++;
          const s = await tx.get(db.doc("posts/tf2"));
          if (runs === 1) won = (await ref.update({ title: "other" })).version;
          tx.update(db.doc("posts/tf2"), { title: `${s.get("title")}+1` });
        },
        { maxAttempts },
      );
      return done.then(() => runs);
    };
    assert.equal(await append(5), 4);
    assert.equal((await ref.get({ minVersion: won + 1 })).get("title"), "other+1");

    // It still ends after its attempts, with the read's error.
    behind = 100;
    await assert.rejects(append(3), (e: unknown) => e instanceof FlyerbaseError && e.status === 503);
    assert.equal(behind, 98);
  });

  test("transactions one after the other never lose to each other", async () => {
    const ref = alice.doc("posts/tf3");
    await ref.create(post("alice", { title: "0" }));
    const asked: string[] = [];
    let behind = 0;
    const db = new Flyerbase({
      url: emu.url,
      token: () => token("alice"),
      fetch: (input, init) => {
        const u = String(input instanceof Request ? input.url : input);
        if (u.includes("/posts/tf3")) {
          asked.push(new URL(u).searchParams.get("consistency") ?? "");
          if (behind-- > 0) return Promise.resolve(new Response(JSON.stringify({ error: "projection has not caught up" }), { status: 503 }));
        }
        return fetch(input, init);
      },
    });
    let runs = 0;
    const add = () =>
      db.runTransaction(async (tx) => {
        runs++;
        const n = Number((await tx.get(db.doc("posts/tf3"))).get("title")) + 1;
        tx.update(db.doc("posts/tf3"), { title: `${n}` });
        return n;
      });
    let last = 0;
    for (let i = 0; i < 20; i++) last = await add();
    assert.deepEqual([runs, last], [20, 20]);
    // A first read that isn't answered in time costs an attempt.
    behind = 2;
    assert.equal(await add(), 21);
    assert.equal(runs, 23);
    assert.deepEqual([...new Set(asked)], ["strong"]);
  });

  test("a read-only transaction checks its reads against the log", async () => {
    const a = alice.doc("posts/c1");
    const w = await a.create(post("alice", { title: "1" }));
    const tx = new Transaction(alice);
    const s = await tx.get(a, { minVersion: w.version });
    await tx.get(alice.doc("posts/c-none"));
    await tx.check();
    assert.equal(s.get("title"), "1");
    await a.update({ title: "2" });
    await assert.rejects(tx.check(), (e: unknown) => e instanceof FlyerbaseError && e.conflict);
    tx.update(a, { title: "3" });
    await assert.rejects(tx.check(), /commit checks the reads/);
  });

  test("a conflict from check runs the transaction again", async () => {
    const [a, b] = [alice.doc("posts/cr1"), alice.doc("posts/cr2")];
    await a.create(post("alice", { title: "1" }));
    const w = await b.create(post("alice", { title: "1" }));
    await b.get({ minVersion: w.version });
    let runs = 0;
    let moved = 0; // a write that changes nothing would be no conflict
    const read = (moves: number, maxAttempts?: number) => {
      runs = 0;
      return alice.runTransaction(
        async (tx) => {
          runs++;
          const titles = [(await tx.get(a)).get("title"), (await tx.get(b)).get("title")];
          if (runs <= moves) await b.update({ title: `moved ${++moved}` });
          await tx.check();
          return titles;
        },
        { maxAttempts },
      );
    };
    assert.deepEqual(await read(1), ["1", "moved 1"]);
    assert.equal(runs, 2);
    await assert.rejects(read(9, 3), (e: unknown) => e instanceof FlyerbaseError && e.conflict);
    assert.equal(runs, 3);
    // Another error of the function still ends it, also after a conflict.
    runs = 0;
    await assert.rejects(
      alice.runTransaction(async (tx) => {
        runs++;
        await tx.get(b);
        await b.update({ title: "again" });
        await tx.check().catch(() => {});
        throw new Error("mine");
      }),
      /mine/,
    );
    assert.equal(runs, 1);
  });

  test("a strong read sees every write before it", async () => {
    const dave = new Flyerbase({ url: emu.url, token: () => token("dave") });
    const mine = dave.collection("posts").where("owner", "==", "dave").limit(10);
    for (let i = 1; i <= 5; i++) {
      await dave.doc(`posts/st${i}`).create(post("dave", { title: `${i}` }));
      assert.equal((await dave.doc(`posts/st${i}`).get({ consistency: "strong" })).get("title"), `${i}`);
      await dave.doc(`posts/st${i}`).update({ title: "x" });
      const page = await mine.get({ consistency: "strong" });
      assert.deepEqual(page.docs.map((d) => d.get("title")), Array(i).fill("x"));
      assert.equal(page.positions, undefined);
    }
    await dave.doc("posts/st6").create(post("dave"));
    assert.equal(await mine.count({ consistency: "strong" }), 6);
    await dave.doc("posts/st1").delete();
    const got = collector<QuerySnapshot>();
    const stop = mine.onSnapshot((s) => got.push(s), undefined, { consistency: "strong" });
    try {
      assert.equal((await got.next()).size, 5);
    } finally {
      stop();
    }
  });

  test("document listener", async () => {
    const ref = alice.doc("posts/l1");
    const got = collector<DocumentSnapshot>();
    const stop = ref.onSnapshot((s) => got.push(s));
    try {
      assert.equal((await got.next()).exists, false);
      await ref.create(post("alice"));
      const s = await got.next();
      assert.equal(s.exists, true);
      await ref.delete();
      assert.equal((await got.next()).exists, false);
    } finally {
      stop();
    }
  });

  test("query listener keeps order and its limit window", async () => {
    let v = 0;
    for (const t of ["b", "d", "f"]) v = (await alice.doc(`posts/w${t}`).set(post("alice", { title: `w${t}` }))).version;
    await alice.doc("posts/wb").get({ minVersion: v });
    const q = alice.collection("posts").where("owner", "==", "alice").where("title", ">=", "w").orderBy("title").limit(3);
    const got = collector<QuerySnapshot>();
    const stop = q.onSnapshot((s) => got.push(s));
    const ids = (s: QuerySnapshot) => s.docs.map((d) => d.id);
    try {
      assert.deepEqual(ids(await got.next()), ["wb", "wd", "wf"]);
      // Local writes show before the server confirms them; the server's
      // matching event then calls back only if something differs.
      await alice.doc("posts/wa").set(post("alice", { title: "wa" }));
      let s = await got.next();
      assert.deepEqual(ids(s), ["wa", "wb", "wd"]);
      assert.deepEqual(
        s.changes.map((c) => `${c.type} ${c.doc.id}`),
        ["removed wf", "added wa"],
      );
      // Later states depend on whether the server's events or the client's
      // own writes come first, so wait for the state each write leads to.
      // wb moves past the window's end: the client leaves the last place to
      // the server, which fills it with wf.
      await alice.doc("posts/wb").update({ title: "wz" });
      await until(got, (s) => ids(s).join() === "wa,wd,wf");
      await alice.doc("posts/wf").update({ title: "wc" });
      s = await until(got, (s) => ids(s).join() === "wa,wf,wd");
      assert.equal(s.docs[1].get("title"), "wc");
    } finally {
      stop();
    }
  });

  test("collection group queries and listeners", async () => {
    await alice.doc("posts/cg1/comments/a").set(post("alice", { title: "a" }));
    await bob.doc("posts/cg2/comments/b").set(post("bob", { title: "b" }));
    await alice.doc("posts/cg3/notes/n").set(post("alice", { title: "n" }));
    const v = (await alice.doc("posts/cg2/comments/c").set(post("alice", { title: "c" }))).version;
    const q = alice.collectionGroup("comments").orderBy("title").limit(10);
    // The rules narrow the group to what alice may list: bob's comment is
    // left out without her saying so.
    const snap = await q.get({ minVersion: v });
    assert.deepEqual(
      snap.docs.map((d) => d.path),
      ["posts/cg1/comments/a", "posts/cg2/comments/c"],
    );
    assert.throws(() => alice.collectionGroup("a/b"));

    const got = collector<QuerySnapshot>();
    const stop = q.onSnapshot((s) => got.push(s));
    const paths = (s: QuerySnapshot) => s.docs.map((d) => d.path).join();
    try {
      assert.equal(paths(await got.next()), "posts/cg1/comments/a,posts/cg2/comments/c");
      await alice.doc("posts/cg4/comments/b").set(post("alice", { title: "b" }));
      await alice.doc("posts/cg4/notes/x").set(post("alice", { title: "x" }));
      await until(got, (s) => paths(s) === "posts/cg1/comments/a,posts/cg4/comments/b,posts/cg2/comments/c");
    } finally {
      stop();
    }
  });

  test("listener errors are reported", async () => {
    const got = collector<Error>();
    bob.doc("posts/wa").onSnapshot(
      () => {},
      (e) => got.push(e),
    );
    const e = await got.next();
    assert.ok(e instanceof FlyerbaseError && e.status === 403);
  });

  // Runs last: everything the tests above sent and received must match the
  // Data API's OpenAPI document (the emulator runs with -check-openapi).
  test("search by meaning follows the rules", async () => {
    await alice.doc("posts/s-jazz").set(post("alice", { title: "jazz night at the blue lantern" }));
    await alice.doc("posts/s-poetry").set(post("alice", { title: "poetry slam in the library" }));
    const w = await bob.doc("posts/s-bob").set(post("bob", { title: "jazz night at the blue lantern" }));
    // The index follows the log on its own: poll until it has caught up.
    const posts = alice.collection("posts");
    let res = await posts.search("jazz at the blue lantern", { minVersion: w.version, limit: 5 });
    for (let i = 0; i < 50 && !res.hits.some((h) => h.doc.id === "s-poetry"); i++) {
      await new Promise((r) => setTimeout(r, 100));
      res = await posts.search("jazz at the blue lantern", { limit: 5 });
    }
    assert.equal(res.model, "embeddings");
    assert.equal(res.hits[0].doc.id, "s-jazz");
    assert.equal(res.hits[0].doc.get("title"), "jazz night at the blue lantern");
    assert.ok(res.hits[0].distance <= res.hits[1].distance);
    // bob's post is as close as alice's, but alice may not list it.
    assert.ok(!res.hits.some((h) => h.doc.id === "s-bob"));
    await assert.rejects(alice.collection("comments").search("jazz"), (e: FlyerbaseError) => e.status === 404);
  });

  test("Data API traffic matches the OpenAPI document", async () => {
    assert.deepEqual(await emu.mismatches(), []);
  });
});
