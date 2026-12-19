import { test } from "node:test";
import assert from "node:assert/strict";
import { applyUpdate, Flyerbase, type DocumentSnapshot } from "../src/index.js";

/**
 * A Data API and realtime gateway in memory. Writes are answered at once;
 * their change events reach listeners only on deliver(), so a test can
 * look at the moment between the two.
 */
function fakeBackend() {
  const docs = new Map<string, { data: Record<string, unknown>; version: number }>();
  let seq = 100; // above the versions tests seed documents with
  const outbox: { path: string; type: string; data?: unknown; version: number }[] = [];
  const streams: { match(p: string): boolean; push(ev: string, id: number, data: unknown): void; window: string[] }[] = [];
  const enc = new TextEncoder();
  const ctl = { fail: false };
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = new URL(String(input));
    const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
    if (url.pathname === "/v1/listen") {
      const doc = url.searchParams.get("doc");
      const q = url.searchParams.get("query");
      const coll = q ? (JSON.parse(q).collection as string) : undefined;
      const match = (p: string) => (doc ? p === doc : p.startsWith(coll + "/"));
      const initial = [...docs].filter(([p]) => match(p)).sort(([a], [b]) => a.localeCompare(b));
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
        if (ev.type === "removed") s.window = s.window.filter((p) => p !== ev.path);
        else if (!s.window.includes(ev.path)) s.window = [...s.window, ev.path].sort();
        const newIndex = s.window.indexOf(ev.path);
        s.push("change", ev.version, { type: ev.type, path: ev.path, data: ev.data, version: ev.version, newIndex });
      }
    }
  };
  return { f, docs, deliver, ctl };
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
