import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase, FlyerbaseError } from "../src/index.js";

type Flag = { key: string; value?: unknown; variant?: string; reason?: string; errorCode?: string };

/** A fake OFREP bulk endpoint behind fetch. */
function ofrep(initial: Flag[]) {
  const s = {
    flags: initial,
    rev: 1,
    calls: [] as { auth?: string; ifNoneMatch?: string; context: Record<string, unknown> }[],
    status: 200,
    retryAfter: "",
    down: false,
  };
  const fetch: typeof globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    assert.equal(String(input), "https://api.test/ofrep/v1/evaluate/flags");
    assert.equal(init?.method, "POST");
    if (s.down) throw new TypeError("fetch failed");
    const h = init?.headers as Record<string, string>;
    const body = JSON.parse(String(init?.body));
    s.calls.push({ auth: h["Authorization"], ifNoneMatch: h["If-None-Match"], context: body.context });
    if (s.status !== 200) {
      const headers: Record<string, string> = s.retryAfter ? { "Retry-After": s.retryAfter } : {};
      return new Response(JSON.stringify({ errorCode: "GENERAL", errorDetails: `status ${s.status}` }), {
        status: s.status,
        headers,
      });
    }
    const etag = `"${s.rev}-${JSON.stringify(body.context)}"`;
    if (h["If-None-Match"] === etag) return new Response(null, { status: 304, headers: { ETag: etag } });
    return new Response(JSON.stringify({ flags: s.flags }), { headers: { ETag: etag } });
  };
  return { s, fetch };
}

const flags: Flag[] = [
  { key: "banner", value: true, variant: "on", reason: "TARGETING_MATCH" },
  { key: "greeting", value: "hi", variant: "short", reason: "STATIC" },
  { key: "limit", value: 20, variant: "low", reason: "STATIC" },
  { key: "theme", value: { color: "blue" }, variant: "blue", reason: "STATIC" },
  { key: "broken", errorCode: "PARSE_ERROR" },
];

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

describe("remote config", () => {
  test("typed getters with defaults", async () => {
    const { s, fetch } = ofrep(flags);
    const db = new Flyerbase({ url: "https://api.test/", token: () => "tok", fetch });
    const rc = db.remoteConfig({ context: { targetingKey: "device-1", plan: "pro" } });
    assert.equal(rc.getBoolean("banner", false), false, "nothing before the first fetch");
    assert.equal(rc.lastFetchTime, undefined);
    assert.equal(await rc.fetchAndActivate(), true);
    assert.equal(s.calls[0].auth, "Bearer tok");
    assert.deepEqual(s.calls[0].context, { targetingKey: "device-1", plan: "pro" });
    assert.equal(rc.getBoolean("banner", false), true);
    assert.equal(rc.getString("greeting", "x"), "hi");
    assert.equal(rc.getNumber("limit", 5), 20);
    assert.deepEqual(rc.getObject("theme", {}), { color: "blue" });
    // wrong type, error and missing all give the default
    assert.equal(rc.getNumber("greeting", 7), 7);
    assert.equal(rc.getBoolean("broken", true), true);
    assert.equal(rc.getString("nope", "d"), "d");
    assert.equal(rc.getDetails("nope").errorCode, "FLAG_NOT_FOUND");
    assert.equal(rc.getDetails("banner").variant, "on");
    assert.deepEqual(Object.keys(rc.getAll()).sort(), ["banner", "broken", "greeting", "limit", "theme"]);
    assert.ok((rc.lastFetchTime as unknown) instanceof Date);
  });

  test("ETag: an unchanged set is a 304 and changes nothing", async () => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig();
    await rc.fetchAndActivate();
    assert.equal(s.calls[0].auth, undefined, "a guest sends no token");
    assert.equal(await rc.fetchAndActivate(), false);
    assert.ok(s.calls[1].ifNoneMatch);
    assert.equal(rc.getString("greeting", ""), "hi");
  });

  test("setContext refetches without the old ETag", async () => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig({ context: { a: 1 } });
    await rc.fetchAndActivate();
    await rc.setContext({ a: 2 });
    assert.equal(s.calls[1].ifNoneMatch, undefined);
    assert.deepEqual(s.calls[1].context, { a: 2 });
  });

  test("onUpdate reports changed keys and polls", async (t) => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig({ refreshInterval: 0.05 });
    const updates: string[][] = [];
    const stop = rc.onUpdate((u) => updates.push(u.changed));
    t.after(() => rc.stop());
    await wait(30);
    assert.deepEqual(updates, [["banner", "broken", "greeting", "limit", "theme"]]);
    await wait(250); // polls that get 304 fire nothing
    assert.equal(updates.length, 1);
    assert.ok(s.calls.length >= 2);
    s.flags = [...flags.filter((f) => f.key !== "limit" && f.key !== "greeting"), { key: "greeting", value: "hello" }];
    s.rev++;
    await wait(250);
    assert.deepEqual(updates[1], ["greeting", "limit"]);
    stop();
    const n = s.calls.length;
    await wait(250);
    assert.equal(s.calls.length, n, "no polling after the last listener leaves");
  });

  test("errors keep the last values", async () => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig();
    await rc.fetchAndActivate();
    s.down = true;
    await assert.rejects(rc.fetchAndActivate(), TypeError);
    assert.equal(rc.getNumber("limit", 0), 20);
    s.down = false;
    s.status = 401;
    await assert.rejects(rc.fetchAndActivate(), (e) => e instanceof FlyerbaseError && e.status === 401);
    assert.equal(rc.getNumber("limit", 0), 20);
  });

  test("429 waits out Retry-After", async () => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig();
    s.status = 429;
    s.retryAfter = "30";
    await assert.rejects(rc.fetchAndActivate(), (e) => e instanceof FlyerbaseError && e.status === 429);
    s.status = 200;
    assert.equal(await rc.fetchAndActivate(), false);
    assert.equal(s.calls.length, 1, "no request while Retry-After lasts");
  });

  test("concurrent fetches share one request", async () => {
    const { s, fetch } = ofrep(flags);
    const rc = new Flyerbase({ url: "https://api.test", fetch }).remoteConfig();
    await Promise.all([rc.fetchAndActivate(), rc.fetchAndActivate()]);
    assert.equal(s.calls.length, 1);
  });
});
