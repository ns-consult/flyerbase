// Listeners show a batch before the server has it: all of it in one call, each
// count once, and none of it if the server refuses.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, increment, memoryCache, serverTimestamp, type QuerySnapshot } from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const until = async (what: string, check: () => boolean) => {
  for (let i = 0; i < 400 && !check(); i++) await new Promise((r) => setTimeout(r, 25));
  assert.ok(check(), `timed out: ${what}`);
};

describe("a batch in listeners", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  before(async () => {
    emu = await startEmulator({ anyFields: true });
  });
  after(() => emu?.stop());

  /** A client whose commits wait until go() is called, before or after the server has them. */
  const client = (cache = false) => {
    const held = { where: "no" as "no" | "before" | "after", waiting: false, go: () => {} };
    const db = new Flyerbase({
      url: emu.url,
      token: token("u1", { kind: "workload", roles: ["test"] }),
      ...(cache && { cache: memoryCache() }),
      fetch: (async (url: string, init?: RequestInit) => {
        const wait = async () => {
          held.waiting = true;
          await new Promise<void>((r) => (held.go = r));
          held.waiting = false;
        };
        const commit = init?.method === "POST" && /batch|commit/.test(url);
        if (commit && held.where === "before") await wait();
        const res = await fetch(url, init);
        if (commit && held.where === "after") await wait();
        return res;
      }) as typeof fetch,
    });
    return { db, held };
  };
  const show = (s: QuerySnapshot) => s.docs.map((d) => `${d.id.split("-")[1]}${String(d.get("n"))}${d.hasPendingWrites ? "*" : ""}`).join(" ");

  for (const [i, [where, cache]] of ([["before", false], ["after", false], ["after", true]] as const).entries()) {
    test(`shows at once, held ${where} the server has it${cache ? ", with a cache" : ""}`, async () => {
      const { db, held } = client(cache);
      const doc = (id: string) => db.doc(`table/s${i}-${id}`);
      for (const [n, id] of ["a", "b", "c"].entries()) await doc(id).set({ list: i, n: n + 1 });
      const lists: string[] = [];
      const counts: unknown[] = [];
      const stops = [
        db.collection("table").where("list", "==", i).orderBy("n").onSnapshot((s) => lists.push(show(s))),
        doc("b").onSnapshot((d) => counts.push(d.get("n"))),
      ];
      await until("the list", () => lists.at(-1) === "a1 b2 c3" && counts.length > 0);
      lists.length = counts.length = 0;
      held.where = where;
      const done = db
        .batch()
        .update(doc("b"), { n: increment(10), at: serverTimestamp() })
        .delete(doc("a"))
        .set(doc("d"), { list: i, n: 5 })
        .commit();
      assert.deepEqual(lists, ["c3 d5* b12*"], "in one call");
      assert.deepEqual(counts, [12]);
      await until("the commit", () => held.waiting);
      await new Promise((r) => setTimeout(r, 300)); // the server's own change may come before its answer
      held.go();
      await done;
      await new Promise((r) => setTimeout(r, 300));
      // The server's time takes the place of the device's; nothing else moves.
      assert.deepEqual([...new Set(lists.map((l) => l.replaceAll("*", "")))], ["c3 d5 b12"]);
      assert.deepEqual([...new Set(counts)], [12]);
      const s = await db.collection("table").where("list", "==", i).orderBy("n").get({ consistency: "strong" });
      assert.equal(show(s), "c3 d5 b12");
      for (const stop of stops) stop();
    });
  }

  test("is taken back when the server refuses it, and a transaction isn't shown before", async () => {
    const { db, held } = client();
    const doc = (id: string) => db.doc(`table/r-${id}`);
    await doc("a").set({ list: "r", n: 1 });
    const lists: string[] = [];
    const stop = db.collection("table").where("list", "==", "r").orderBy("n").onSnapshot((s) => lists.push(show(s)));
    await until("the list", () => lists.at(-1) === "a1");
    held.where = "before";
    const refused = db.batch().set(doc("b"), { list: "r", n: 2 }).create(doc("a"), { list: "r", n: 0 }).commit();
    assert.equal(lists.at(-1), "a0* b2*");
    await until("the commit", () => held.waiting);
    held.go();
    await assert.rejects(refused, { status: 409 });
    assert.equal(lists.at(-1), "a1");
    const calls = lists.length;
    const tx = db.runTransaction(async (t) => {
      t.update(doc("a"), { n: ((await t.get(doc("a"))).get("n") as number) + 1 });
    });
    await until("the transaction's commit", () => held.waiting);
    assert.equal(lists.length, calls);
    held.go();
    await tx;
    await until("the transaction", () => lists.at(-1) === "a2");
    stop();
  });
});
