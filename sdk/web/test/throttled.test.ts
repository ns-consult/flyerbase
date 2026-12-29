import { test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, FlyerbaseError, memoryCache } from "../src/index.js";

/** What the gateway answers over a limit: plain text, not the API's JSON. */
const tooMany = (after?: string) => new Response("local_rate_limited", { status: 429, headers: after ? { "Retry-After": after } : {} });

test("a throttled request is an error of its own", async () => {
  let after: string | undefined = "7";
  const db = new Flyerbase({ url: "http://data", fetch: async () => tooMany(after) });
  await assert.rejects(db.doc("posts/p1").set({ a: 1 }), (e: unknown) => {
    assert.ok(e instanceof FlyerbaseError);
    assert.deepEqual([e.status, e.throttled, e.conflict, e.retryAfter], [429, true, false, 7]);
    return true;
  });
  after = undefined;
  await assert.rejects(db.doc("posts/p1").get(), (e: unknown) => e instanceof FlyerbaseError && e.throttled && e.retryAfter === undefined);
  const refused = new Flyerbase({ url: "http://data", fetch: async () => Response.json({ error: "denied" }, { status: 403 }) });
  await assert.rejects(refused.doc("posts/p1").get(), (e: unknown) => e instanceof FlyerbaseError && !e.throttled && e.message === "denied");
});

test("a throttled listener opens again by itself", async () => {
  const at: number[] = [];
  const db = new Flyerbase({
    url: "http://data",
    fetch: async () => {
      at.push(Date.now());
      if (at.length === 1) return tooMany("1");
      const doc = { path: "posts/p1", data: { a: 1 }, version: 3 };
      return new Response(`id: 3\nevent: snapshot\ndata: ${JSON.stringify({ documents: [doc], readAt: 3 })}\n\n`);
    },
  });
  const got = await new Promise((resolve, reject) => {
    const stop = db.doc("posts/p1").onSnapshot((s) => {
      stop();
      resolve(s.data());
    }, reject);
  });
  assert.deepEqual(got, { a: 1 });
  assert.ok(at[1] - at[0] >= 950, `asked again after ${at[1] - at[0]} ms, not the second it was told`);
});

test("a queued write waits out a throttle", async () => {
  let mode: "offline" | "throttled" | "up" = "offline";
  const lost: unknown[] = [];
  const db = new Flyerbase({
    url: "http://data",
    cache: memoryCache(),
    offlineWrites: true,
    onWriteError: (_, e) => lost.push(e),
    fetch: async () => {
      if (mode === "offline") throw new TypeError("fetch failed");
      if (mode === "throttled") return tooMany("1");
      return Response.json({ path: "posts/p1", version: 4, eventId: "e", rulesetRevision: "r" });
    },
  });
  const written = db.doc("posts/p1").set({ a: 1 });
  while ((await db.pendingWrites()).length === 0) await new Promise((r) => setTimeout(r, 5));
  mode = "throttled";
  await db.flushPendingWrites();
  assert.equal((await db.pendingWrites()).length, 1);
  mode = "up";
  await db.flushPendingWrites();
  assert.equal((await written).version, 4);
  assert.deepEqual([lost, await db.pendingWrites()], [[], []]);
});
