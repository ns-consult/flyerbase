// The cutover check: only a slice that was compared whole may switch (#1042).
import { after, before, beforeEach, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, type Data } from "@flyerbase/web";
import {
  Mirror,
  backfill,
  cutoverCheck,
  cutoverMetrics,
  cutoverPath,
  mayCutOver,
  parity,
  readCurrent,
  recordGroup,
  type CutoverOptions,
  type CutoverReport,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";
import { FakeSource } from "./fake.js";

const report: CutoverReport = {
  name: "n", status: "verified", complete: true, reasons: [], scope: ["posts", "users/u1/notes"], boundary: "2026-12-20T09:00:00Z",
  startedAt: "2026-12-20T10:00:00.000Z", finishedAt: "2026-12-20T10:00:05.000Z", visited: 2, compared: 5, skipped: 0, unresolved: 0, oldestGroup: "",
  total: 0, differences: [], unlisted: [], lastCompleteAt: "2026-12-20T10:00:05.000Z",
};

describe("mayCutOver", () => {
  const now = () => Date.parse("2026-12-20T10:10:05Z");
  const why = (r: CutoverReport | undefined, scope = ["posts"], maxAgeSeconds?: number) => mayCutOver(r, { scope, now, maxAgeSeconds }).join("; ");
  test("opens only for a fresh, verified report of the whole scope", () => {
    assert.equal(why(report), "");
    assert.equal(why(report, ["posts/p1/comments", "users/u1/notes"]), "");
    assert.match(why(undefined), /no check has run/);
    assert.match(why({ ...report, status: "incomplete", reasons: ["1 documents changed"] }), /is incomplete; 1 documents changed/);
    assert.match(why({ ...report, status: "different" }), /is different/);
    assert.match(why(report, ["posts", "users"]), /did not cover users/);
    assert.match(why(report, ["postscript"]), /did not cover postscript/);
    assert.match(why(report, []), /no collections were declared/);
    assert.match(why(report, ["posts"], 599), /600 seconds old/);
    assert.match(why({ ...report, status: "incomplete", finishedAt: "", reasons: ["the check has not finished"] }), /not finished$/);
  });
  test("metrics have one series each, without labels", () => {
    const m = cutoverMetrics({ ...report, status: "incomplete", complete: false, skipped: 3 });
    assert.match(m, /^firebase_cutover_ready 0$/m);
    assert.match(m, /^firebase_cutover_skipped 3$/m);
    assert.match(m, /^firebase_cutover_last_complete_timestamp_seconds 1797760805$/m);
    assert.match(cutoverMetrics(report), /^firebase_cutover_ready 1$/m);
    assert.match(cutoverMetrics({ ...report, lastCompleteAt: "" }), /^firebase_cutover_last_complete_timestamp_seconds 0$/m);
    assert.ok(!m.includes("{"));
  });
});

describe("cutoverCheck", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  let mirror: Mirror;
  let src: FakeSource;
  let root: string;
  let n = 0;
  let clock: number;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    mirror = new Mirror({ db });
  });
  after(async () => emu?.stop());
  beforeEach(async () => {
    root = `items/c${n++}/docs`;
    src = new FakeSource();
    clock = Date.parse("2026-12-20T10:05:00Z");
    for (let i = 0; i < 3; i++) src.put(`${root}/d${i}`, { n: i }, i);
    src.put(`${root}/d1/notes/x`, { text: "x" }, 3);
    await copy("first");
  });
  const copy = async (name: string) => {
    await backfill({ source: src, mirror, name: `${name}-${n}`, collections: [root] });
    const w = await db.doc("_mirror/caught-up").set({ path: `${Math.random()}` });
    await db.doc("_mirror/caught-up").get({ minVersion: w.version, source: "server" });
  };
  const check = (o: Partial<CutoverOptions> = {}) =>
    cutoverCheck({ source: src, db, name: `c${n}`, scope: [root], boundary: "2026-12-20T10:04:00Z", now: () => clock, sleep: async () => {}, ...o });
  const stored = async () => (await readCurrent(db, cutoverPath(`c${n}`))).data() as unknown as CutoverReport;

  test("a whole, equal slice is verified, and an empty collection is covered", async () => {
    const r = await check({ scope: [root, `${root}-empty`] });
    assert.deepEqual([r.status, r.complete, r.reasons], ["verified", true, []]);
    assert.deepEqual([r.visited, r.compared, r.skipped], [3, 4, 0]);
    assert.equal(r.lastCompleteAt, r.finishedAt);
  });

  test("a hot document: incomplete, then different, then verified", async () => {
    src.put(`${root}/hot`, { n: 9 }, 59);
    clock = Date.parse("2026-12-20T10:01:10Z");
    const monitor = await parity({ source: src, db, name: `m${n}`, collections: [root], now: () => clock, sleep: async () => {} });
    assert.deepEqual([monitor.total, monitor.collections[root].skipped], [0, 1], "the periodic job says zero");
    const opts = { boundary: "2026-12-20T10:01:10Z" };
    const hot = await check(opts);
    assert.deepEqual([hot.status, hot.compared, hot.skipped, hot.lastCompleteAt], ["incomplete", 4, 1, ""]);

    clock += 120_000;
    const later = await check(opts);
    assert.deepEqual([later.status, later.complete, later.skipped, later.compared], ["different", true, 0, 5]);
    assert.deepEqual(later.differences, [{ path: `${root}/hot`, kind: "missing_in_flyerbase" }]);

    await copy("again");
    const last = await check(opts);
    assert.deepEqual([last.status, last.compared], ["verified", 5]);
  });

  test("a write that the projection has not applied yet is seen", async () => {
    for (let i = 0; i < 10; i++) {
      await db.doc(`${root}/d2`).set({ n: 100 + i });
      const r = await check();
      assert.deepEqual([r.status, r.total], ["different", 1], `round ${i}`);
    }
  });

  test("a document written after writes were paused is not compared", async () => {
    src.docs.get(`${root}/d0`)!.updateTime = "2026-12-20T10:02:00Z";
    const r = await check({ boundary: "2026-12-20T10:01:00Z" });
    assert.deepEqual([r.status, r.skipped], ["incomplete", 1]);
    await assert.doesNotReject(async () => assert.equal((await check({ boundary: "yesterday" })).status, "incomplete"));
  });

  test("no scope, a failed scan, a failed listing and unsettled records are incomplete", async () => {
    assert.match((await check({ scope: [] })).reasons.join(), /no collections were declared/);
    const good = await check();
    assert.equal(good.status, "verified");

    // The second page of a collection never comes.
    src.reads = 0;
    src.failAfterPages = 1;
    clock += 1000;
    const failed = await check({ pageSize: 2 });
    assert.equal(failed.status, "incomplete");
    assert.match(failed.reasons.join(), /source went away/);
    assert.equal(failed.lastCompleteAt, good.finishedAt, "when it was last complete is kept");
    src.failAfterPages = Infinity;

    const ids = src.ids;
    src.ids = () => Promise.reject(new Error("no"));
    const unlisted = await check();
    assert.deepEqual([unlisted.status, unlisted.unlisted.length], ["incomplete", 2]);
    src.ids = ids;

    await recordGroup(db, { group: "g1", reason: "too_large", strict: false, time: "", origin: "", paths: [], deletes: [], members: 251, limit: 250 });
    await db.doc("_mirror_conflicts/blocked-x").set({ heldTime: "unknown" } as Data);
    await db.doc("_mirror_conflicts/lost").set({ heldTime: "native" } as Data); // a plain conflict is settled
    let r = await check();
    assert.deepEqual([r.status, r.unresolved], ["incomplete", 2]);
    await db.doc("_mirror_conflicts/group-g1").delete();
    await db.doc("_mirror_conflicts/blocked-x").delete();
    r = await check();
    assert.equal(r.status, "verified");
  });

  test("a check that is interrupted doesn't leave the last verdict behind", async () => {
    assert.equal((await check()).status, "verified");
    let during: CutoverReport | undefined;
    const page = src.page.bind(src);
    src.page = async (...a) => {
      during = await stored();
      return page(...a);
    };
    await check();
    assert.equal(during!.status, "incomplete");
    assert.match(mayCutOver(during, { scope: [root], now: () => clock }).join(), /has not finished/);
  });
});
