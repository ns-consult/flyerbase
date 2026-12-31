import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { Bytes, Flyerbase, GeoPoint, Timestamp } from "@flyerbase/web";
import { documentEventData } from "../src/firestore-event.js";
import { Mirror, RefPath, changeFromEvent, googleWorkloadToken, timestampString, toFlyerbase, type SnapshotLike, type WrittenEventLike } from "../src/index.js";
import { mirrorDocuments } from "../src/functions.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

/** A Firestore Timestamp look-alike. */
const ts = (seconds: number, nanoseconds: number) => ({ seconds, nanoseconds, toDate: () => new Date(seconds * 1000 + nanoseconds / 1e6) });
const geo = (latitude: number, longitude: number) => ({ latitude, longitude, isEqual: () => false });
const ref = (path: string) => ({ path, firestore: {}, collection: () => undefined });
const snap = (data: Record<string, unknown> | undefined, time?: ReturnType<typeof ts>): SnapshotLike => ({
  exists: data !== undefined,
  data: () => data,
  updateTime: time,
});

describe("Firestore values", () => {
  test("toFlyerbase converts every Firestore type", () => {
    assert.deepEqual(
      toFlyerbase({
        at: ts(1766217600, 123456789),
        where: geo(51.5, -0.12),
        author: ref("users/u1"),
        blob: Buffer.from("hi"),
        embedding: { toArray: () => [1, 0.5], isEqual: () => false, _values: [1, 0.5] },
        n: 3,
        bad: NaN,
        list: [ts(0, 1), { deep: ref("a/b") }],
        nothing: null,
      }),
      {
        // Firestore keeps microseconds, as Flyerbase does.
        at: new Timestamp(1766217600, 123456000),
        where: new GeoPoint(51.5, -0.12),
        author: new RefPath("users/u1"),
        blob: Bytes.fromBase64String("aGk="),
        embedding: { __type__: "__vector__", value: [1, 0.5] },
        n: 3,
        bad: null,
        list: [new Timestamp(0, 0), { deep: new RefPath("a/b") }],
        nothing: null,
      },
    );
    assert.equal(timestampString(ts(0, 0)), "1970-01-01T00:00:00.000000000Z");
  });

  test("changeFromEvent: writes use updateTime, deletes the event time", () => {
    const base = { document: "posts/p1", time: "2026-12-20T09:00:00.5Z", authType: "api_key", authId: "uid-1" };
    const w = changeFromEvent({ ...base, data: { before: snap(undefined), after: snap({ title: "x", at: ts(1, 2) }, ts(1766221200, 42)) } });
    assert.deepEqual(w, {
      path: "posts/p1",
      data: { title: "x", at: new Timestamp(1, 0) },
      time: "2025-12-20T09:00:00.000000042Z",
      origin: "api_key:uid-1",
    });
    const d = changeFromEvent({ ...base, authType: "service_account", authId: "sa@p.iam.gserviceaccount.com", data: { before: snap({ title: "x" }), after: snap(undefined) } });
    assert.equal(d.data, null);
    assert.equal(d.time, base.time);
    assert.equal(d.origin, "service_account:sa@p.iam.gserviceaccount.com");
    assert.equal(changeFromEvent({ document: "a/b", time: base.time }).origin, "unknown:");
  });
});

describe("googleWorkloadToken", () => {
  test("exchanges the metadata ID token and caches it", async () => {
    const calls: string[] = [];
    const f = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push(url);
      if (url.startsWith("http://md/identity")) {
        assert.equal((init?.headers as Record<string, string>)["Metadata-Flavor"], "Google");
        assert.match(url, /audience=flyerbase-auth/);
        return new Response("google-id-token\n");
      }
      assert.equal(url, "https://auth.test/v1/token");
      const form = new URLSearchParams(String(init?.body));
      assert.equal(form.get("subject_token"), "google-id-token");
      assert.equal(form.get("subject_token_type"), "urn:ietf:params:oauth:token-type:jwt");
      assert.equal(form.get("grant_type"), "urn:ietf:params:oauth:grant-type:token-exchange");
      return Response.json({ access_token: "fb-token", expires_in: 900 });
    }) as typeof fetch;
    const tok = googleWorkloadToken({ authUrl: "https://auth.test/", audience: "flyerbase-auth", fetch: f, metadataUrl: "http://md/identity" });
    assert.deepEqual(await Promise.all([tok(), tok()]), ["fb-token", "fb-token"]);
    assert.equal(await tok(), "fb-token");
    assert.equal(calls.length, 2, "one exchange, then the cache");
  });

  test("a refused exchange throws", async () => {
    const f = (async (input: RequestInfo | URL) =>
      String(input).includes("identity") ? new Response("t") : Response.json({ error: "access_denied", error_description: "not a workload" }, { status: 403 })) as typeof fetch;
    const tok = googleWorkloadToken({ authUrl: "https://auth.test", audience: "a", fetch: f, metadataUrl: "http://md/identity" });
    await assert.rejects(tok(), /403 not a workload/);
  });
});

describe("the trigger against the emulator", { skip: pg ? false : "set FLYERBASE_TEST_PG" }, () => {
  let emu: Emulator;
  let db: Flyerbase;
  before(async () => {
    emu = await startEmulator();
    db = new Flyerbase({ url: emu.url, token: token({ sub: "firebase-bridge", kind: "workload", roles: ["firebase-bridge"] }) });
  });
  after(async () => emu?.stop());

  test("mirrors writes, drops redeliveries and old events, mirrors deletes", async () => {
    const fn = mirrorDocuments("items/{id}", { mirror: () => new Mirror({ db, ignoreOrigins: ["service_account:reverse@p"] }) });
    const ev = (after: SnapshotLike, s: number, authId = "u1", authType = "api_key"): WrittenEventLike => ({
      document: "items/t1",
      time: `2026-12-20T09:00:${String(s).padStart(2, "0")}Z`,
      authType,
      authId,
      data: { before: snap(undefined), after },
    });
    const v1 = ev(snap({ name: "one" }, ts(1766221201, 0)), 1);
    const v2 = ev(snap({ name: "two", n: 2 }, ts(1766221202, 500)), 2);
    const del = ev(snap(undefined), 3);
    assert.equal(await fn.run(v1 as never), "applied");
    assert.equal(await fn.run(v2 as never), "applied");
    assert.equal(await fn.run(v2 as never), "duplicate");
    assert.equal(await fn.run(v1 as never), "conflict");
    assert.equal(await fn.run(ev(snap({ name: "echo" }, ts(1766221209, 0)), 9, "reverse@p", "service_account") as never), "echo");
    const r = await new Mirror({ db }).apply(changeFromEvent(v2)); // read back through the rule
    assert.equal(r.outcome, "duplicate");
    assert.deepEqual((await db.doc("items/t1").get({ minVersion: r.version })).data(), { name: "two", n: 2 });
    assert.equal(await fn.run(del as never), "applied");
    assert.equal(await fn.run(v2 as never), "conflict", "an update from before the delete loses");
  });
});

describe("an event for a function", () => {
  test("a vector's numbers are doubles, the only ones that the SDKs read in it", async () => {
    const { createRequire } = await import("node:module");
    const protos = createRequire(import.meta.url)("../../node_modules/firebase-functions/protos/compiledFirestore.js") as {
      google: { events: { cloud: { firestore: { v1: { DocumentEventData: { decode(b: Uint8Array): { value: { fields: Record<string, { mapValue: { fields: Record<string, { stringValue: string; arrayValue: { values: unknown[] } }> } }> } } } } } } } };
    };
    const data = { v: { __type__: "__vector__", value: [1, 0.5] } };
    const name = "projects/p/databases/(default)/documents/notes/n";
    const event = protos.google.events.cloud.firestore.v1.DocumentEventData.decode(documentEventData({ value: { name, data, time: new Timestamp(1, 0) } }));
    const v = event.value.fields.v.mapValue.fields;
    assert.equal(v.__type__.stringValue, "__vector__");
    assert.deepEqual(JSON.parse(JSON.stringify(v.value.arrayValue.values)), [{ doubleValue: 1 }, { doubleValue: 0.5 }]);
  });
});
