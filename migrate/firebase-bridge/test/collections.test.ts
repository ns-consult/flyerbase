import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { mirrorCollections, mirrorDatabase, mirrorDocuments, type MirrorDocumentsOptions } from "../src/functions.js";
import type { GroupSource } from "../src/groups.js";
import type { Change, Mirror } from "../src/mirror.js";

/** A mirror that only notes what it is given. */
function noted() {
  const paths: string[][] = [];
  const apply = async (changes: Change[]) => {
    paths.push(changes.map((c) => c.path));
    return changes.map(() => ({ outcome: "applied" as const, version: 1 }));
  };
  const mirror = { apply: async (c: Change) => (await apply([c]))[0], applyAll: apply, recordEvent: async () => {} } as unknown as Mirror;
  return { mirror, paths };
}

const time = "2026-12-20T09:00:00.000000000Z";
const deleted = (document: string) => ({ document, time, authType: "api_key", authId: "u1", data: { before: { exists: false, data: () => undefined }, after: { exists: false, data: () => undefined } } }) as never;
const patternOf = (fn: unknown) => (fn as { __endpoint: { eventTrigger: { eventFilterPathPatterns: { document: string } } } }).__endpoint.eventTrigger.eventFilterPathPatterns.document;

describe("mirrorCollections", () => {
  test("makes one trigger for each collection, named after it", () => {
    const fns = mirrorCollections(["posts", "posts/{post}/comments", "tenants/{t}/open-orders"], { mirror: noted().mirror });
    assert.deepEqual(Object.fromEntries(Object.entries(fns).map(([name, fn]) => [name, patternOf(fn)])), {
      posts: "posts/{id_}",
      posts_comments: "posts/{post}/comments/{id_}",
      tenants_open_orders: "tenants/{t}/open-orders/{id_}",
    });
  });

  test("takes hundreds", () => {
    const names = Array.from({ length: 400 }, (_, i) => `collection${i}`);
    assert.deepEqual(Object.keys(mirrorCollections(names, { mirror: noted().mirror })), names);
  });

  for (const [what, list, message] of [
    ["a document's pattern", ["posts/{id}"], /is not a collection's path/],
    ["an empty segment", ["posts//comments"], /is not a collection's path/],
    ["a wildcard for a collection", ["{any}"], /is not a collection's path/],
    ["one of the bridge's own", ["_mirror_txn"], /never mirrored/],
    ["names that differ in case only", ["orders", "Orders"], /orders and Orders would both be the function Orders/],
    ["the same one twice", ["orders", "orders"], /would both be/],
    ["two paths with one name", ["a/{b}/c", "a_c"], /would both be the function a_c/],
    ["a name that is too long", ["x".repeat(49)], /longer than Firebase takes/],
    ["nothing", [], /no collections/],
  ] as [string, string[], RegExp][]) {
    test(`refuses ${what}`, () => assert.throws(() => mirrorCollections(list, { mirror: noted().mirror }), message));
  }
});

describe("what is left out", () => {
  test("the bridge's own collections and those in exclude, with all below", async () => {
    const { mirror, paths } = noted();
    const fn = mirrorDatabase({ mirror, exclude: ["sessions", "users/{id}/drafts"] });
    assert.equal(patternOf(fn), "{document=**}");
    const mirrored = ["posts/p1", "users/u1", "users/u1/notes/n1", "sessions2/s1", "_mirrors/m1", "a/b/sessions/s1"];
    const left = ["_mirror/x", "_mirror_txn/t1", "_mirror_events/e1", "sessions/s1", "sessions/s1/parts/p1", "users/u1/drafts/d1", "users/u1/drafts/d1/parts/p1"];
    for (const p of mirrored) assert.equal(await fn.run(deleted(p)), "applied", p);
    for (const p of left) assert.equal(await fn.run(deleted(p)), "excluded", p);
    assert.deepEqual(paths, mirrored.map((p) => [p]));
  });

  test("an exclude that is no collection is refused when the function is made", () => {
    assert.throws(() => mirrorDocuments("posts/{id}", { mirror: noted().mirror, exclude: ["sessions/{id}"] }), /is not a collection's path/);
  });

  test("members of a transaction too", async () => {
    const { mirror, paths } = noted();
    const all = ["posts/p1", "sessions/s1", "tags/t1", "other/o1"];
    const groups: GroupSource = {
      manifests: async () => [],
      manifest: async () => ({ id: "g", paths: all, deletes: all }),
      getAll: async (ps) => ps.map((path) => ({ path, exists: false })),
    };
    const opts: MirrorDocumentsOptions = { mirror, groups, exclude: ["sessions"], include: (p) => !p.startsWith("other/") };
    assert.equal(await mirrorDatabase(opts).run(deleted("posts/p1")), "applied");
    assert.deepEqual(paths, [["posts/p1", "tags/t1"]]);
  });
});
