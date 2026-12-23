import { test } from "node:test";
import assert from "node:assert/strict";
import { applyUpdate, Flyerbase, type DocumentSnapshot } from "../src/index.js";
import { matches } from "../src/match.js";

/**
 * A Data API and realtime gateway in memory. Writes are answered at once;
 * their change events reach listeners only on deliver(), so a test can
 * look at the moment between the two.
 */
function fakeBackend() {
  const docs = new Map<string, { data: Record<string, unknown>; version: number }>();
  let seq = 100; // above the versions tests seed documents with
  const outbox: { path: string; type: string; data?: unknown; version: number }[] = [];
  const streams: {
    match(p: string, data?: Record<string, unknown>): boolean;
    push(ev: string, id: number, data: unknown): void;
    window: string[];
  }[] = [];
  const enc = new TextEncoder();
  const ctl = { fail: false };
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = new URL(String(input));
    const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
    if (url.pathname === "/v1/listen") {
      const doc = url.searchParams.get("doc");
      const q = url.searchParams.get("query");
      const coll = q ? (JSON.parse(q).collection as string) : undefined;
      const match = (p: string, data?: Record<string, unknown>) =>
        doc ? p === doc : p.startsWith(coll + "/") && (data === undefined || matches(JSON.parse(q!), p, data));
      const limit = q ? (JSON.parse(q).limit as number | undefined) : undefined;
      const initial = [...docs]
        .filter(([p, d]) => match(p, d.data))
        .sort(([a], [b]) => a.localeCompare(b))
        .slice(0, limit);
      let push!: (ev: string, id: number, data: unknown) => void;
      const body = new ReadableStream<Uint8Array>({
        start(c) {
          push = (ev, id, data) => c.enqueue(enc.encode(`id: ${id}\nevent: ${ev}\ndata: ${JSON.stringify(data)}\n\n`));
          init?.signal?.addEventListener("abort", () => c.error(new DOMException("aborted", "AbortError")));
        },
      });
      const s = { match, push, window: initial.map(([p]) => p) };
      streams.push(s);
      push("snapshot", seq, { documents: initial.map(([path, d]) => ({ path, ...d })), readAt: seq });
      return new Response(body, { status: 200 });
    }
    if (ctl.fail) return json(403, { error: "denied" });
    const path = decodeURIComponent(url.pathname.replace(/^\/v1\/documents\//, ""));
    const method = init?.method ?? "GET";
    const cur = docs.get(path);
    if (method === "GET") return cur ? json(200, { path, ...cur }) : json(404, { error: "not found" });
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    const version = ++seq;
    if (method === "DELETE") {
      docs.delete(path);
      outbox.push({ path, type: "removed", version });
    } else {
      const data = method === "PATCH" ? applyUpdate(cur!.data, body) : body;
      docs.set(path, { data, version });
      outbox.push({ path, type: cur ? "modified" : "added", data, version });
    }
    return json(200, { path, version, eventId: "e", rulesetRevision: "r" });
  }) as typeof fetch;
  /** Sends the queued change events to the listeners. */
  const deliver = () => {
    for (const ev of outbox.splice(0)) {
      for (const s of streams) {
        if (!s.match(ev.path)) continue;
        const was = s.window.includes(ev.path);
        const is = ev.type !== "removed" && s.match(ev.path, ev.data as Record<string, unknown>);
        if (!was && !is) continue;
        s.window = s.window.filter((p) => p !== ev.path);
        if (is) s.window = [...s.window, ev.path].sort();
        const type = !is ? "removed" : was ? "modified" : "added";
        const newIndex = s.window.indexOf(ev.path);
        s.push("change", ev.version, { type, path: ev.path, data: ev.data, version: ev.version, newIndex });
      }
    }
  };
  return { f, docs, outbox, deliver, ctl };
}

function collect<T>() {
  const got: T[] = [];
  return {
    got,
    push: (v: T) => void got.push(v),
    async until(n: number) {
      for (let i = 0; i < 200 && got.length < n; i++) await new Promise((r) => setTimeout(r, 5));
      assert.equal(got.length, n, `expected ${n} callbacks, got ${got.length}`);
    },
  };
}

const view = (s: DocumentSnapshot) => [s.get("title"), s.hasPendingWrites];

test("a document listener shows a local write before the server confirms it", async () => {
  const be = fakeBackend();
  be.docs.set("posts/p1", { data: { title: "v1" }, version: 1 });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const c = collect<DocumentSnapshot>();
  const stop = db.doc("posts/p1").onSnapshot(c.push, undefined, { includeMetadataChanges: true });
  await c.until(1);
  assert.deepEqual(view(c.got[0]), ["v1", false]);

  const w = db.doc("posts/p1").update({ title: "v2" });
  // At once, before the server answers.
  assert.equal(c.got.length, 2);
  assert.deepEqual(view(c.got[1]), ["v2", true]);
  await w;
  // Confirmed by the API but not yet seen by the listener: still pending, no new callback.
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(c.got.length, 2);
  be.deliver();
  await c.until(3);
  assert.deepEqual(view(c.got[2]), ["v2", false]);
  stop();
});

test("a refused write is rolled back in listeners", async () => {
  const be = fakeBackend();
  be.docs.set("posts/p1", { data: { title: "v1" }, version: 1 });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const c = collect<DocumentSnapshot>();
  const stop = db.doc("posts/p1").onSnapshot(c.push);
  await c.until(1);
  be.ctl.fail = true;
  await assert.rejects(db.doc("posts/p1").update({ title: "nope" }));
  await c.until(3);
  assert.deepEqual(c.got.map(view), [
    ["v1", false],
    ["nope", true],
    ["v1", false],
  ]);
  stop();
});

test("by default only data changes call back; a confirmation alone does not", async () => {
  const be = fakeBackend();
  be.docs.set("posts/p1", { data: { title: "v1" }, version: 1 });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const c = collect<DocumentSnapshot>();
  const stop = db.doc("posts/p1").onSnapshot(c.push);
  await c.until(1);
  await db.doc("posts/p1").update({ title: "v2" });
  be.deliver();
  await db.doc("posts/p1").delete();
  be.deliver();
  await c.until(3);
  await new Promise((r) => setTimeout(r, 30));
  assert.deepEqual(
    c.got.map((s) => [s.exists, s.get("title"), s.hasPendingWrites]),
    [
      [true, "v1", false],
      [true, "v2", true],
      [false, undefined, true],
    ],
  );
  stop();
});

test("the server's key order does not count as a change", async () => {
  const be = fakeBackend();
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const c = collect<DocumentSnapshot>();
  const stop = db.doc("posts/k").onSnapshot(c.push);
  await c.until(1);
  await db.doc("posts/k").set({ title: "t", owner: "alice", tags: { z: 1, a: 2 } });
  // The Go server writes object keys sorted, unlike the order written.
  be.docs.set("posts/k", { data: { owner: "alice", tags: { a: 2, z: 1 }, title: "t" }, version: be.docs.get("posts/k")!.version });
  for (const ev of be.outbox) if (ev.path === "posts/k") ev.data = be.docs.get("posts/k")!.data;
  be.deliver();
  await new Promise((r) => setTimeout(r, 30));
  assert.deepEqual(c.got.map((s) => s.exists), [false, true]);
  stop();
});

test("unconfirmed writes are dropped once listeners catch up", async () => {
  const be = fakeBackend();
  be.docs.set("posts/p1", { data: { title: "v1" }, version: 1 });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  await db.doc("posts/p1").update({ title: "v2" }); // no listener: dropped when confirmed
  assert.equal((db as unknown as { locals: unknown[] }).locals.length, 0);
  const c = collect<DocumentSnapshot>();
  const stop = db.doc("posts/p1").onSnapshot(c.push);
  await c.until(1);
  await db.doc("posts/p1").update({ title: "v3" });
  assert.equal((db as unknown as { locals: unknown[] }).locals.length, 1);
  be.deliver();
  const locals = () => (db as unknown as { locals: unknown[] }).locals.length;
  for (let i = 0; i < 100 && locals() > 0; i++) await new Promise((r) => setTimeout(r, 5));
  assert.equal(locals(), 0);
  assert.equal(c.got.length, 2); // v1, then v3 at once; the confirmation adds nothing
  stop();
});

test("a query listener evaluates local writes: enter, leave, move, settle", async () => {
  const be = fakeBackend();
  be.docs.set("posts/b", { data: { title: "B", n: 2 }, version: 1 });
  be.docs.set("posts/d", { data: { title: "D", n: 4 }, version: 2 });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const got: string[][] = [];
  const pendings: boolean[] = [];
  const stop = db
    .collection("posts")
    .where("n", ">", 0)
    .onSnapshot((s) => {
      got.push(s.docs.map((d) => `${d.id}${d.get("n")}`));
      pendings.push(s.hasPendingWrites);
    });
  for (let i = 0; i < 100 && got.length < 1; i++) await new Promise((r) => setTimeout(r, 5));
  const a = db.doc("posts/a").set({ title: "A", n: 1 }); // enters first
  const b = db.doc("posts/b").update({ n: 9 }); // moves last
  const d = db.doc("posts/d").update({ n: -1 }); // leaves
  const x = db.doc("posts/x").update({ n: 5 }); // not seen: can't be applied
  await assert.rejects(x); // the fake has no posts/x
  await Promise.all([a, b, d]);
  assert.deepEqual(got, [["b2", "d4"], ["a1", "b2", "d4"], ["a1", "d4", "b9"], ["a1", "b9"]]);
  assert.deepEqual(pendings, [false, true, true, true]);
  be.deliver();
  for (let i = 0; i < 100 && pendings[pendings.length - 1]; i++) await new Promise((r) => setTimeout(r, 5));
  await new Promise((r) => setTimeout(r, 20));
  // The server agrees: no new documents, so only metadata changed and nothing more was called.
  assert.equal(got.length, 4);
  assert.equal((db as unknown as { locals: unknown[] }).locals.length, 0);
  stop();
});

test("with a full window, a document moving past its end waits for the server", async () => {
  const be = fakeBackend();
  for (const [id, n] of [["a", 1], ["b", 2], ["c", 3]] as const) be.docs.set(`posts/${id}`, { data: { n }, version: n });
  const db = new Flyerbase({ url: "http://x", fetch: be.f });
  const got: string[][] = [];
  const stop = db
    .collection("posts")
    .orderBy("n")
    .limit(2)
    .onSnapshot((s) => void got.push(s.docs.map((d) => d.id)));
  for (let i = 0; i < 100 && got.length < 1; i++) await new Promise((r) => setTimeout(r, 5));
  assert.deepEqual(got[0], ["a", "b"]);
  await db.doc("posts/a").update({ n: 10 });
  assert.deepEqual(got[1], ["b"]); // c may come before it: only the server knows
  stop();
});
