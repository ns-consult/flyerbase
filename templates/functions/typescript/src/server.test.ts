import { test, after } from "node:test";
import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { server } from "./server.js";
import { DataAPI, DRY_RUN_TYPE, type Data } from "./flyerbase.js";

const srv = server(undefined).listen(0);
after(() => srv.close());
const url = () => `http://127.0.0.1:${(srv.address() as AddressInfo).port}/`;

const headers = {
  "ce-specversion": "1.0", "ce-id": "01MA26QH58CQ8NBNTF9KGEM51Z",
  "ce-source": "//flyerbase/projects/demo/envs/dev/databases/default",
  "ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/events/e1",
  "ce-authtype": "user", "ce-authid": "alice", "ce-hops": "0", "content-type": "application/json",
};

test("acknowledges an event", async () => {
  const res = await fetch(url(), { method: "POST", headers, body: '{"new": {"title": "Jazz night"}}' });
  assert.equal(res.status, 204);
});

test("dead-letters non-object data", async () => {
  const res = await fetch(url(), { method: "POST", headers, body: '"just a string"' });
  assert.equal(res.status, 400);
});

test("dead-letters a request that is not a CloudEvent", async () => {
  const res = await fetch(url(), { method: "POST", headers: { "content-type": "application/json" }, body: "{}" });
  assert.equal(res.status, 400);
});

test("lines have the function, its revision and the event's trace", async () => {
  const lines: Record<string, unknown>[] = [];
  const print = console.log;
  console.log = (line: string) => lines.push(JSON.parse(line));
  Object.assign(process.env, { FLYERBASE_FUNCTION: "pay", K_REVISION: "pay-00002" });
  const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
  try {
    await fetch(url(), { method: "POST", headers: { ...headers, "ce-traceparent": traceparent }, body: '{"new": {}}' });
    await fetch(url(), { method: "POST", headers: { ...headers, "ce-traceparent": traceparent }, body: '"text"' });
    await fetch(url(), { method: "POST", headers, body: '{"new": {}}' });
  } finally {
    console.log = print;
  }
  const say = ({ severity, message, function: fn, revision, trace_id }: Record<string, unknown>) => [severity, message, fn, revision, trace_id];
  assert.deepEqual(lines.map(say), [
    ["INFO", "event", "pay", "pay-00002", "4bf92f3577b34da6a3ce929d0e0e4736"],
    ["ERROR", "rejected", "pay", "pay-00002", "4bf92f3577b34da6a3ce929d0e0e4736"],
    ["INFO", "event", "pay", "pay-00002", undefined],
  ]);
});

/** A Data API that records every request. */
function fakeData() {
  const calls: { method: string; url: string; headers: Record<string, string> }[] = [];
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = new URL(String(input));
    calls.push({ method: init?.method ?? "GET", url: url.pathname + url.search, headers: (init?.headers ?? {}) as Record<string, string> });
    if ((init?.method ?? "GET") === "GET") return Response.json({ path: "events/e1", data: { title: "Jazz night" }, version: 3 });
    return Response.json({});
  }) as typeof fetch;
  return { api: new DataAPI("http://data", async () => "tok", f), calls };
}

const summarize = async (_e: unknown, db: Data) => {
  const doc = await db.get("events/e1");
  await db.update("summaries/e1", { title: doc?.data.title, seen: true });
};

test("dry run records writes and answers with them", async () => {
  const { api, calls } = fakeData();
  const s = server(api, summarize).listen(0);
  try {
    const res = await fetch(`http://127.0.0.1:${(s.address() as AddressInfo).port}/`, {
      method: "POST", headers: { ...headers, "ce-flyerbasedryrun": "true" }, body: "{}",
    });
    assert.equal(res.status, 200);
    assert.equal(res.headers.get("ce-type"), DRY_RUN_TYPE);
    const body = (await res.json()) as { writes: { method: string; path: string; updateMask: string }[] };
    assert.deepEqual(body.writes.map((w) => [w.method, w.path, w.updateMask]), [["PATCH", "summaries/e1", "seen,title"]]);
    assert.deepEqual(calls.map((c) => c.method), ["GET"]);
  } finally {
    s.close();
  }
});

test("dry run records calls to other services", async () => {
  let calls = 0;
  const s = server(undefined, async (_e, db) => {
    if (!db.outside("POST", "https://ledger.example/entries", { cents: 1250 })) calls++;
  }).listen(0);
  try {
    const at = `http://127.0.0.1:${(s.address() as AddressInfo).port}/`;
    const dry = await fetch(at, { method: "POST", headers: { ...headers, "ce-flyerbasedryrun": "true" }, body: "{}" });
    assert.deepEqual(await dry.json(), {
      writes: [],
      calls: [{ method: "POST", address: "https://ledger.example/entries", body: { cents: 1250 } }],
    });
    assert.equal(calls, 0);
    const live = await fetch(at, { method: "POST", headers, body: "{}" });
    assert.equal(live.status, 204);
    assert.equal(calls, 1);
  } finally {
    s.close();
  }
});

test("live run writes with the event as cause", async () => {
  const { api, calls } = fakeData();
  const s = server(api, summarize).listen(0);
  try {
    const res = await fetch(`http://127.0.0.1:${(s.address() as AddressInfo).port}/`, {
      method: "POST", headers: { ...headers, "ce-correlationid": "corr1", "ce-hops": "2" }, body: "{}",
    });
    assert.equal(res.status, 204);
    assert.deepEqual(calls.map((c) => c.method), ["GET", "PATCH"]);
    assert.equal(calls[1].url, "/v1/documents/summaries/e1?updateMask=seen%2Ctitle");
    assert.equal(calls[1].headers["Ce-Causationid"], headers["ce-id"]);
    assert.equal(calls[1].headers["Ce-Correlationid"], "corr1");
    assert.equal(calls[1].headers["Ce-Hops"], "2");
    assert.equal(calls[1].headers.authorization, "Bearer tok");
  } finally {
    s.close();
  }
});

test("writes keep types", async () => {
  const at = { at: "2026-05-01T10:00:00.000000Z" };
  const types = { at: "timestamp" };
  const sent: unknown[] = [];
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    if (init?.method === "GET") return Response.json({ path: "events/e1", data: at, types, version: 3 });
    sent.push([init?.method, new URL(String(input)).pathname, JSON.parse(String(init?.body))]);
    return Response.json({});
  }) as typeof fetch;
  const s = server(new DataAPI("http://data", async () => "tok", f), async (_e, db) => {
    const doc = await db.get("events/e1");
    await db.set("copies/e1", doc!.data, doc!.types);
    await db.update("copies/e2", doc!.data, doc!.types);
  }).listen(0);
  try {
    const url = `http://127.0.0.1:${(s.address() as AddressInfo).port}/`;
    const dry = await fetch(url, { method: "POST", headers: { ...headers, "ce-flyerbasedryrun": "true" }, body: "{}" });
    assert.deepEqual(await dry.json(), {
      writes: [
        { method: "PUT", path: "copies/e1", body: at, types },
        { method: "PATCH", path: "copies/e2", updateMask: "at", body: at, types },
      ],
    });
    assert.deepEqual(sent, []);
    await fetch(url, { method: "POST", headers, body: "{}" });
    assert.deepEqual(sent, [
      ["POST", "/v1/batch", { writes: [{ op: "set", path: "copies/e1", data: at, types }] }],
      ["POST", "/v1/batch", { writes: [{ op: "update", path: "copies/e2", data: at, types, updateMask: ["at"] }] }],
    ]);
  } finally {
    s.close();
  }
});
