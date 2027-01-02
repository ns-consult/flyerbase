// Queries without a limit, or with one above a page, and what a listener
// says changed. The seam's queries.test.ts runs the same against the
// emulator and Firestore.
import { test } from "node:test";
import assert from "node:assert/strict";
import { filter, Flyerbase, FlyerbaseError, memoryCache, or, type QuerySnapshot } from "../src/index.js";

const doc = (n: number) => ({ path: `c/${String(n).padStart(5, "0")}`, data: { n }, version: n + 1 });
const numbers = (from: number, to: number) => Array.from({ length: to - from }, (_, i) => doc(from + i));

/** Answers each query with the next page, and keeps what was asked. */
function pages(...answers: object[]) {
  const asked: Record<string, unknown>[] = [];
  const db = new Flyerbase({
    url: "http://x",
    fetch: (async (_url: unknown, init?: RequestInit) => {
      asked.push(JSON.parse(String(init?.body)));
      return new Response(JSON.stringify(answers[asked.length - 1]), { status: 200 });
    }) as typeof fetch,
  });
  return { db, asked };
}

test("a query without a limit reads page after page, and a document that moved between two comes once", async () => {
  const { db, asked } = pages(
    { documents: numbers(0, 1000), readAt: 7, nextCursor: "one" },
    { documents: [doc(5), ...numbers(1000, 1003)], readAt: 9 },
  );
  const s = await db.collection("c").orderBy("n").get({ consistency: "strong" });
  assert.equal(s.size, 1003);
  assert.equal(new Set(s.docs.map((d) => d.id)).size, 1003);
  assert.equal(s.nextCursor, undefined);
  assert.equal(s.readAt, 7); // everything in it is at least this new
  assert.deepEqual(
    asked.map(({ limit, whole, startAfter, minVersion, consistency }) => ({ limit, whole, startAfter, minVersion, consistency })),
    [
      { limit: 1000, whole: {}, startAfter: undefined, minVersion: undefined, consistency: "strong" },
      { limit: 1000, whole: {}, startAfter: "one", minVersion: 7, consistency: "strong" },
    ],
  );
});

test("a limit above a page reads just as many, from where the query starts, and says where to go on", async () => {
  const { db, asked } = pages(
    { documents: numbers(0, 1000), readAt: 7, positions: [3, 4], nextCursor: "one" },
    { documents: numbers(1000, 1500), readAt: 9, positions: [5, 4], nextCursor: "two" },
  );
  const s = await db.collection("c").startAt("here").limit(1500).get();
  assert.equal(s.size, 1500);
  assert.equal(s.nextCursor, "two");
  assert.deepEqual(asked, [
    { collection: "c", startAt: "here", limit: 1000, whole: { limit: 1500 } },
    { collection: "c", startAfter: "one", limit: 500, whole: { limit: 1500 }, minPositions: [3, 4] },
  ]);
});

test("a limit within a page is one question, as it was", async () => {
  const { db, asked } = pages({ documents: numbers(0, 2), readAt: 7, nextCursor: "one" });
  assert.equal((await db.collection("c").limit(2).get()).nextCursor, "one");
  assert.deepEqual(asked, [{ collection: "c", limit: 2 }]);
});

test("limit() and where() refuse what would have found other documents", () => {
  const c = pages().db.collection("c");
  const bad = (e: unknown) => e instanceof FlyerbaseError && e.status === 400;
  for (const n of [0, -1, 1.5, NaN]) assert.throws(() => c.limit(n), bad, String(n));
  assert.throws(() => c.where("owner", "==", undefined), bad);
  assert.throws(() => c.where("owner", "in", ["a", undefined]), bad);
  assert.throws(() => c.where(or(filter("owner", "==", "a"), filter("owner", "==", undefined))), bad);
  c.where("owner", "==", null);
});

test("a listener asks for every match, and a later snapshot says what changed since", async () => {
  const urls: string[] = [];
  let push!: (ev: string, id: number, data: unknown) => void;
  const db = new Flyerbase({
    url: "http://x",
    fetch: (async (url: unknown, init?: RequestInit) => {
      urls.push(String(url));
      const body = new ReadableStream<Uint8Array>({
        start(c) {
          push = (ev, id, data) => c.enqueue(new TextEncoder().encode(`id: ${id}\nevent: ${ev}\ndata: ${JSON.stringify(data)}\n\n`));
          init?.signal?.addEventListener("abort", () => c.error(new DOMException("aborted", "AbortError")));
        },
      });
      return new Response(body, { status: 200 });
    }) as typeof fetch,
  });
  const got: QuerySnapshot[] = [];
  const settle = () => new Promise((r) => setTimeout(r, 20));
  const stops = [db.collection("c").limit(5).onSnapshot(() => {}), db.collection("c").limit(1001).onSnapshot(() => {})];
  await settle();
  stops.push(db.collection("c").orderBy("n").onSnapshot((s) => got.push(s)));
  await settle();
  assert.deepEqual(urls.map((u) => new URL(u).searchParams.get("documents")), [null, "all", "all"]);

  push("snapshot", 7, { documents: numbers(0, 3), readAt: 7 });
  await settle();
  // The gateway sends a whole snapshot again after a break.
  push("snapshot", 9, { documents: numbers(0, 3), readAt: 9 });
  await settle();
  push("snapshot", 11, { documents: [doc(0), { ...doc(1), data: { n: 1, x: 1 }, version: 11 }, doc(4)], readAt: 11 });
  await settle();
  assert.deepEqual(
    got.map((s) => s.changes.map((c) => `${c.type} ${Number(c.doc.id)}`)),
    [["added 0", "added 1", "added 2"], ["removed 2", "modified 1", "added 4"]],
  );
  for (const stop of stops) stop();
});

const cursor = (q: unknown) => JSON.parse(Buffer.from(String(q), "base64url").toString());

test("limitToLast asks for the order turned round and shows it the right way, from the cache too", async () => {
  const asked: Record<string, unknown>[] = [];
  const db = new Flyerbase({
    url: "http://x",
    cache: memoryCache(),
    fetch: (async (_url: unknown, init?: RequestInit) => {
      asked.push(JSON.parse(String(init?.body)));
      return new Response(JSON.stringify({ documents: [doc(3), doc(2)], readAt: 7, nextCursor: "one" }), { status: 200 });
    }) as typeof fetch,
  });
  const q = db.collection("c").where("n", ">", 0).orderBy("n").orderBy("`a.b`", "desc").limitToLast(2);
  const s = await q.get();
  assert.deepEqual(asked[0].orderBy, [{ field: "n", direction: "desc" }, { field: "`a.b`", direction: "asc" }]);
  assert.equal(asked[0].limit, 2);
  assert.deepEqual(s.docs.map((d) => d.get("n")), [2, 3]);
  assert.equal(s.nextCursor, undefined);
  const cached = await q.get({ source: "cache" });
  assert.deepEqual(cached.docs.map((d) => d.get("n")), [2, 3]);
  assert.equal(asked.length, 1);
});

test("a query begins or ends at a document: its values in the order's fields, and its path", async () => {
  const at = { path: "c/é", data: { n: "NaN", t: "x", big: 1.5 }, types: { n: "double" }, version: 3 };
  const { db, asked } = pages({ documents: [at], readAt: 7 }, { documents: [], readAt: 7 }, { documents: [], readAt: 7 }, { documents: [], readAt: 7 });
  const c = db.collection("c");
  const last = (await c.get()).docs[0];
  await c.startAfter(last).orderBy("t").orderBy("n", "desc").get();
  const sent = cursor(asked[1].startAfter);
  assert.equal(sent.p, "c/é");
  assert.deepEqual([sent.v[0], sent.v[1], sent.d], ["x", "NaN", [1]]);
  await c.endAt(last).get(); // without an order: by name, from the end
  assert.deepEqual(asked[2].orderBy, [{ field: "__name__", direction: "desc" }]);
  assert.equal(cursor(asked[2].startAt).p, "c/é");
  await c.startAfter(undefined as unknown as string).get(); // the first page of a loop, as before
  assert.equal(asked[3].startAfter, undefined);
});
