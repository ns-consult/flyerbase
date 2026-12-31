import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { Bytes, Flyerbase, GeoPoint, Timestamp, type Data } from "@flyerbase/web";
import {
  BlockedError,
  FirestoreMirror,
  Mirror,
  RefPath,
  ReverseBridge,
  changeFromDocumentEvent,
  eventFromHTTP,
  ledgerPath,
  reverseServer,
  type DocumentEvent,
  type FsLike,
  type FsSnapshot,
  type FsTransaction,
  type LedgerEntry,
  type TimestampLike,
} from "../src/index.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const ts = (iso: string): TimestampLike => {
  const ms = Date.parse(iso);
  const frac = /\.(\d+)Z$/.exec(iso)?.[1] ?? "0";
  return { seconds: Math.floor(ms / 1000), nanoseconds: Number(frac.padEnd(9, "0")), toDate: () => new Date(ms) };
};
const at = (s: number) => `2026-12-20T12:00:${String(s).padStart(2, "0")}.000001Z`;

/** An in-memory Firestore with serial transactions; refs are paths. */
class FakeFirestore implements FsLike {
  docs = new Map<string, { data: Record<string, unknown>; updateTime: TimestampLike }>();
  clock = at(0);
  doc(path: string) {
    return path;
  }
  /** A write by an old app build, committed at second s. */
  native(path: string, data: Record<string, unknown> | null, s: number) {
    if (data === null) this.docs.delete(path);
    else this.docs.set(path, { data, updateTime: ts(at(s)) });
  }
  data(path: string) {
    return this.docs.get(path)?.data;
  }
  async runTransaction<T>(fn: (tx: FsTransaction) => Promise<T>): Promise<T> {
    const pending: (() => void)[] = [];
    const tx: FsTransaction = {
      get: async (ref): Promise<FsSnapshot> => {
        const d = this.docs.get(ref as string);
        return { exists: !!d, data: () => (d ? { ...d.data } : undefined), updateTime: d?.updateTime };
      },
      set: (ref, data) => pending.push(() => this.docs.set(ref as string, { data: { ...data }, updateTime: ts(this.clock) })),
      delete: (ref) => pending.push(() => this.docs.delete(ref as string)),
    };
    const out = await fn(tx);
    for (const p of pending) p();
    return out;
  }
}

describe("FirestoreMirror", () => {
  test("applies newer changes, drops redeliveries, echoes and older changes", async () => {
    const fs = new FakeFirestore();
    const m = new FirestoreMirror({ firestore: fs });
    const ch = (data: Data | null, s: number, origin = "user:u1") => ({ path: "items/a", data, time: at(s), origin });

    assert.equal((await m.apply(ch({ name: "one" }, 10))).outcome, "applied");
    assert.deepEqual(fs.data("items/a"), { name: "one" });
    const led = fs.data(ledgerPath("items/a")) as unknown as LedgerEntry;
    assert.equal(led.time, at(10).replace("000001Z", "000001000Z"));
    assert.equal((await m.apply(ch({ name: "one" }, 10))).outcome, "duplicate");
    assert.equal((await m.apply(ch({ name: "old" }, 5))).outcome, "conflict");
    assert.equal((await m.apply(ch({ name: "loop" }, 30, "workload:firebase-bridge"))).outcome, "echo");
    assert.deepEqual(fs.data("items/a"), { name: "one" });

    // An old build writes Firestore at second 20: a Flyerbase change from
    // second 15 loses to it, one from second 25 wins.
    fs.native("items/a", { name: "old build" }, 20);
    const lost = await m.apply(ch({ name: "fifteen" }, 15));
    assert.equal(lost.outcome, "conflict");
    assert.equal(lost.held.time, "2026-12-20T12:00:20.000001000Z");
    assert.deepEqual(lost.heldData, { name: "old build" });
    assert.equal((await m.apply(ch({ name: "twenty-five" }, 25))).outcome, "applied");
    assert.equal((await m.apply(ch(null, 26))).outcome, "applied");
    assert.equal(fs.data("items/a"), undefined);
    assert.equal((fs.data(ledgerPath("items/a")) as unknown as LedgerEntry).deleted, true);
  });

  test("value types go back as Firestore types and the hash still matches", async () => {
    const fs = new FakeFirestore();
    const m = new FirestoreMirror({
      firestore: fs,
      values: {
        timestamp: (s, n) => ({ seconds: s, nanoseconds: n, toDate: () => new Date(s * 1000 + n / 1e6) }),
        geoPoint: (latitude, longitude) => ({ latitude, longitude, isEqual: () => false }),
        vector: (v) => ({ toArray: () => v, isEqual: () => false }),
      },
    });
    // A FakeFirestore ref is its path, so a reference reads back as a string
    // here; firebase-admin's is a DocumentReference, which toFlyerbase knows.
    const data = { when: new Timestamp(1766221200, 123456000), at: new GeoPoint(1, 2), blob: Bytes.fromBase64String("AAE="), list: [new Timestamp(5, 0)], embedding: { __type__: "__vector__", value: [1, 0.5] } };
    assert.equal((await m.apply({ path: "items/t", data, time: at(1), origin: "user:u" })).outcome, "applied");
    const stored = fs.data("items/t") as { when: TimestampLike; at: { latitude: number }; blob: unknown; list: TimestampLike[]; embedding: { toArray(): number[] } };
    assert.equal(stored.when.nanoseconds, 123456000);
    assert.equal(stored.at.latitude, 1);
    assert.ok(Buffer.isBuffer(stored.blob));
    assert.equal(stored.list[0].seconds, 5);
    assert.deepEqual(stored.embedding.toArray(), [1, 0.5]);
    assert.equal((await m.apply({ path: "items/t", data, time: at(1), origin: "user:u" })).outcome, "duplicate");
  });

  test("a document event's type map makes value types", () => {
    const c = changeFromDocumentEvent({
      type: "dev.flyerbase.document.v1.created",
      subject: "documents/items/a",
      time: at(1),
      data: { new: { when: "2026-12-20T09:00:00.123456Z", owner: "users/u1", n: 1 }, types: { when: "timestamp", owner: "reference" } },
    });
    const d = c.data as { when: Timestamp; owner: RefPath; n: number };
    assert.ok(d.when instanceof Timestamp && d.when.nanoseconds === 123456000);
    assert.ok(d.owner instanceof RefPath && d.owner.path === "users/u1");
    assert.equal(d.n, 1);
  });
});

describe("document events", () => {
  test("changeFromDocumentEvent and eventFromHTTP", () => {
    const e = eventFromHTTP(
      {
        "ce-type": "dev.flyerbase.document.v1.updated",
        "ce-subject": "documents/items/a/notes/n",
        "ce-time": "2026-12-20T12:00:01.5Z",
        "ce-sequence": "42",
        "ce-authtype": "user",
        "ce-authid": "u1",
      },
      JSON.stringify({ old: { x: 1 }, new: { x: 2 } }),
    );
    assert.deepEqual(changeFromDocumentEvent(e), { path: "items/a/notes/n", data: { x: 2 }, time: "2026-12-20T12:00:01.5Z", origin: "user:u1" });
    assert.equal(changeFromDocumentEvent({ ...e, type: "dev.flyerbase.document.v1.deleted" }).data, null);
    assert.equal(changeFromDocumentEvent({ ...e, type: "dev.flyerbase.document.v1.erased", data: {} }).data, null);
    assert.throws(() => changeFromDocumentEvent({ ...e, subject: "objects/b/x" }), /not a document/);
    assert.throws(() => eventFromHTTP({}, ""), /required/);
    // What the dispatcher really sends.
    const real = { "ce-type": "dev.flyerbase.document.v1.updated", "ce-subject": "documents/items/a", "ce-time": at(1), "flyerbase-stream-sequence": "42" };
    assert.equal(eventFromHTTP(real, "{}").sequence, "42");
  });

  test("the server answers 204, 400 and 500", async () => {
    let fail: Error | undefined;
    const seen: string[] = [];
    const stub = { handle: async (e: DocumentEvent) => (fail ? Promise.reject(fail) : (seen.push(e.subject), "applied" as const)) };
    const srv = reverseServer(stub as unknown as ReverseBridge).listen(0, "127.0.0.1");
    await new Promise((r) => srv.once("listening", r));
    const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/`;
    const post = (h: Record<string, string>) => fetch(url, { method: "POST", headers: { "content-type": "application/json", ...h }, body: "{}" });
    const good = { "ce-specversion": "1.0", "ce-id": "1", "ce-source": "s", "ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/items/a", "ce-time": at(1) };
    try {
      assert.equal((await post(good)).status, 204);
      assert.deepEqual(seen, ["documents/items/a"]);
      assert.equal((await post({ ...good, "ce-type": "dev.flyerbase.object.v1.finalized" })).status, 400);
      fail = new Error("down");
      assert.equal((await post(good)).status, 500);
      fail = new BlockedError("items/a", at(1));
      const wait = await post(good);
      assert.equal(wait.status, 503);
      assert.equal(wait.headers.get("retry-after"), "60");
    } finally {
      srv.close();
    }
  });
});

describe("both bridges against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let bridgeDb: Flyerbase;
  let userDb: Flyerbase;
  const reverseSA = "service_account:reverse-bridge@acme.iam.gserviceaccount.com";
  before(async () => {
    emu = await startEmulator();
    bridgeDb = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
    userDb = new Flyerbase({ url: emu.url, token: token({ sub: "u1", kind: "user", roles: [], emailVerified: true }) });
  });
  after(async () => emu?.stop());

  /** A native write by a new app build, and the event the dispatcher would deliver for it. */
  const flyerbaseWrite = async (path: string, data: Data | null): Promise<DocumentEvent> => {
    const time = new Date().toISOString();
    const r = data === null ? await userDb.doc(path).delete() : await userDb.doc(path).set(data);
    return {
      type: `dev.flyerbase.document.v1.${data === null ? "deleted" : "updated"}`,
      subject: `documents/${path}`,
      time,
      sequence: (r as { version?: number } | undefined)?.version,
      authtype: "user",
      authid: "u1",
      data: data === null ? {} : { new: data },
    };
  };
  const settle = async (path: string, want: unknown) => {
    for (let i = 0; i < 100; i++) {
      if (JSON.stringify((await bridgeDb.doc(path).get()).data()) === JSON.stringify(want)) return;
      await new Promise((r) => setTimeout(r, 20));
    }
    assert.deepEqual((await bridgeDb.doc(path).get()).data(), want, path);
  };

  test("a new build's write reaches Firestore once, and its echo goes nowhere", async () => {
    const fs = new FakeFirestore();
    const reverse = new ReverseBridge({ db: bridgeDb, firestore: new FirestoreMirror({ firestore: fs, conflicts: bridgeDb }) });
    const forward = new Mirror({ db: bridgeDb, ignoreOrigins: [reverseSA] });

    const e = await flyerbaseWrite("items/rb1", { name: "new build" });
    assert.equal(await reverse.handle(e), "applied");
    assert.equal(await reverse.handle(e), "duplicate", "a redelivery");
    assert.deepEqual(fs.data("items/rb1"), { name: "new build" });
    // Firestore's trigger for the reverse bridge's own write is an echo.
    const echo = await forward.apply({ path: "items/rb1", data: { name: "new build" }, time: fs.clock, origin: reverseSA });
    assert.equal(echo.outcome, "echo");
    // The adopted ledger entry carries the event's commit time.
    const led = (await bridgeDb.doc(ledgerPath("items/rb1")).get()).data() as unknown as LedgerEntry;
    assert.equal(led.origin, "user:u1");
    assert.equal(Date.parse(led.time), Date.parse(e.time));

    // The forward bridge's own writes come back as events by workload
    // firebase-bridge: dropped, Firestore untouched.
    const loop = { ...e, authtype: "workload", authid: "firebase-bridge", data: { new: { name: "loop" } } };
    assert.equal(await reverse.handle(loop), "echo");
    assert.deepEqual(fs.data("items/rb1"), { name: "new build" });
  });

  test("an old build and a new build race: both sides end at the later write", async () => {
    // Old build writes Firestore later than the new build writes Flyerbase,
    // and the forward bridge delivers before the reverse bridge adopts the
    // Flyerbase write, so it first loses to the "native" value.
    const fs = new FakeFirestore();
    const reverse = new ReverseBridge({ db: bridgeDb, firestore: new FirestoreMirror({ firestore: fs, conflicts: bridgeDb }) });
    const forward = new Mirror({ db: bridgeDb, ignoreOrigins: [reverseSA] });

    const e = await flyerbaseWrite("items/rb2", { name: "new build, earlier" });
    const later = new Date(Date.parse(e.time) + 1000).toISOString();
    fs.docs.set("items/rb2", { data: { name: "old build, later" }, updateTime: ts(later) });
    const first = await forward.apply({ path: "items/rb2", data: { name: "old build, later" }, time: later, origin: "user:u2" });
    assert.equal(first.outcome, "conflict", "the Flyerbase write is not in the ledger yet");

    assert.equal(await reverse.handle(e), "conflict");
    await settle("items/rb2", { name: "old build, later" });
    assert.deepEqual(fs.data("items/rb2"), { name: "old build, later" });

    // And the other order: the new build's write is the later one.
    const e2 = await flyerbaseWrite("items/rb3", { name: "new build, later" });
    const earlier = new Date(Date.parse(e2.time) - 1000).toISOString();
    fs.docs.set("items/rb3", { data: { name: "old build, earlier" }, updateTime: ts(earlier) });
    assert.equal(await reverse.handle(e2), "applied");
    const fwd = await forward.apply({ path: "items/rb3", data: { name: "old build, earlier" }, time: earlier, origin: "user:u2" });
    assert.equal(fwd.outcome, "conflict", "older than the adopted write");
    await settle("items/rb3", { name: "new build, later" });
    assert.deepEqual(fs.data("items/rb3"), { name: "new build, later" });
  });

  test("a delete in Flyerbase deletes in Firestore", async () => {
    const fs = new FakeFirestore();
    const reverse = new ReverseBridge({ db: bridgeDb, firestore: new FirestoreMirror({ firestore: fs }) });
    assert.equal(await reverse.handle(await flyerbaseWrite("items/rb4", { name: "x" })), "applied");
    await new Promise((r) => setTimeout(r, 5));
    assert.equal(await reverse.handle(await flyerbaseWrite("items/rb4", null)), "applied");
    assert.equal(fs.data("items/rb4"), undefined);
  });
});
