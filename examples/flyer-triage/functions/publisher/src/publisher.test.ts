import { test } from "node:test";
import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { CloudEvent } from "cloudevents";
import { DataAPI, DRY_RUN_TYPE } from "./flyerbase.js";
import { ApprovalGranted, DocumentUpdated, handle, Rejected, type DocumentData } from "./publisher.js";
import { server } from "./server.js";

/** An in-memory Data API that applies Cedar rule 04-publish's shape. */
function fakeData(docs: Record<string, Record<string, unknown>>) {
  const calls: { method: string; url: string; headers: Record<string, string>; body?: unknown }[] = [];
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = new URL(String(input));
    const path = url.pathname.replace(/^\/v1\/documents\//, "");
    const headers = Object.fromEntries(Object.entries((init?.headers ?? {}) as Record<string, string>).map(([k, v]) => [k.toLowerCase(), v]));
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ method: init?.method ?? "GET", url: url.pathname + url.search, headers, body });
    const doc = docs[path];
    if (!doc) return new Response("not found", { status: 404 });
    if (init?.method === "PATCH") {
      const mask = url.searchParams.get("updateMask")!.split(",");
      if (doc.status === "pending" || (doc.status === "flagged" && headers["ce-approvalid"] !== "a1")) {
        return new Response("denied", { status: 403 });
      }
      for (const k of mask) doc[k] = body[k];
      return Response.json({ path, version: 2 });
    }
    return Response.json({ path, data: structuredClone(doc), version: 1 });
  }) as typeof fetch;
  return { data: new DataAPI("http://data", async () => "tok", f), calls };
}

const updated = (id: string, doc: Record<string, unknown>, extra: Record<string, unknown> = {}) =>
  new CloudEvent<DocumentData>({
    id: "01TRIGGER", source: "//flyerbase/projects/demo/envs/dev/databases/default",
    type: DocumentUpdated, subject: `documents/events/${id}`, time: "2026-12-17T20:00:00.000Z",
    correlationid: "01ROOT", hops: 3, taint: "untrusted-image",
    data: { old: { ...doc, status: "pending" }, new: doc, updateMask: ["status"] }, ...extra,
  });

const granted = (event: string, approvalid = "a1") =>
  new CloudEvent<DocumentData>({
    id: "01APPROVAL", source: "//flyerbase/projects/demo/envs/dev/databases/default",
    type: ApprovalGranted, subject: `documents/approvals/${approvalid}`, time: "2026-12-17T21:00:00.000Z",
    correlationid: "01ROOT", hops: 4, approvalid,
    data: { new: { event, decision: "granted", approver: "carol" } },
  });

test("publishes an event the checker passed, in the same causal chain", async () => {
  const { data, calls } = fakeData({ "events/e1": { title: "Jazz night", status: "ok" } });
  const hooks: string[] = [];
  const out = await handle(updated("e1", { title: "Jazz night", status: "ok" }), {
    data, webhook: async (b, key) => { hooks.push(`${b.id}:${key}`); },
  });
  assert.equal(out, "published");
  const patch = calls.find((c) => c.method === "PATCH")!;
  assert.equal(patch.url, "/v1/documents/events/e1?updateMask=published,publishedAt");
  assert.deepEqual(patch.body, { published: true, publishedAt: "2026-12-17T20:00:00.000Z" });
  assert.equal(patch.headers["ce-correlationid"], "01ROOT");
  assert.equal(patch.headers["ce-causationid"], "01TRIGGER");
  assert.equal(patch.headers["ce-hops"], "3");
  assert.equal(patch.headers["ce-taint"], "untrusted-image");
  assert.equal(patch.headers["ce-approvalid"], undefined);
  assert.equal(patch.headers["authorization"], "Bearer tok");
  assert.deepEqual(hooks, ["e1:01TRIGGER"]);
});

test("is idempotent: its own update and redeliveries publish nothing", async () => {
  const { data, calls } = fakeData({ "events/e1": { status: "ok", published: true } });
  assert.equal(await handle(updated("e1", { status: "ok", published: true }), { data }), "already-published");
  assert.equal(calls.length, 0);
});

test("skips pending and flagged events", async () => {
  const { data, calls } = fakeData({});
  assert.equal(await handle(updated("e1", { status: "pending" }), { data }), "skipped");
  assert.equal(await handle(updated("e1", { status: "flagged" }), { data }), "skipped");
  assert.equal(calls.length, 0);
});

test("publishes a flagged event under a granted approval", async () => {
  const { data, calls } = fakeData({ "events/e1": { status: "flagged", flags: ["overlap"] } });
  assert.equal(await handle(granted("e1"), { data }), "published");
  const patch = calls.find((c) => c.method === "PATCH")!;
  assert.equal(patch.headers["ce-approvalid"], "a1");
  assert.equal(patch.headers["ce-causationid"], "01APPROVAL");
  assert.deepEqual(patch.body, { published: true, publishedAt: "2026-12-17T21:00:00.000Z" });
  // Redelivery of the approval: already published.
  assert.equal(await handle(granted("e1"), { data }), "already-published");
});

test("an approval for an event that is no longer flagged does nothing", async () => {
  const { data } = fakeData({ "events/e1": { status: "ok", published: true } });
  assert.equal(await handle(granted("e1"), { data }), "skipped");
});

test("a refusal from the rules dead-letters, it does not retry", async () => {
  const { data } = fakeData({ "events/e1": { status: "flagged" } });
  await assert.rejects(handle(granted("e1", "forged"), { data }), Rejected);
});

test("rejects malformed triggers", async () => {
  const { data } = fakeData({});
  await assert.rejects(handle(updated("e1", { status: "ok" }, { subject: "documents/posts/p1" }), { data }), Rejected);
  const noEvent = granted("e1");
  await assert.rejects(handle(noEvent.cloneWith({ data: { new: { decision: "granted" } } }), { data }), Rejected);
  await assert.rejects(handle(granted("missing"), { data }), Rejected);
});

test("over HTTP: 204 on success, 400 to dead-letter, 500 to retry", async () => {
  let fail = false;
  const { data } = fakeData({ "events/e1": { status: "ok" } });
  const flaky = new DataAPI("http://data", async () => {
    if (fail) throw new Error("auth down");
    return "tok";
  }, (data as unknown as { f: typeof fetch }).f);
  const srv = server({ data: flaky }).listen(0);
  try {
    const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/`;
    const headers = {
      "ce-specversion": "1.0", "ce-id": "01TRIGGER", "ce-source": "//flyerbase",
      "ce-type": DocumentUpdated, "ce-subject": "documents/events/e1", "ce-hops": "1",
      "ce-correlationid": "01ROOT", "content-type": "application/json",
    };
    const post = (body: string, h: Record<string, string> = headers) => fetch(url, { method: "POST", headers: h, body });
    fail = true;
    assert.equal((await post('{"new": {"status": "ok"}}')).status, 500);
    fail = false;
    assert.equal((await post('{"new": {"status": "ok"}}')).status, 204);
    assert.equal((await post('"just a string"')).status, 400);
    assert.equal((await post("{}", { "content-type": "application/json" })).status, 400);
  } finally {
    srv.close();
  }
});

test("dry run: reads, but records the write and skips the webhook", async () => {
  const { data, calls } = fakeData({
    "events/e2": { title: "Quiz", status: "flagged" }, "events/e1": { status: "ok" },
  });
  const hooks: string[] = [];
  const srv = server({ data, webhook: async (b) => { hooks.push(b.id); } }).listen(0);
  try {
    const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/`;
    const res = await fetch(url, {
      method: "POST",
      headers: {
        "ce-specversion": "1.0", "ce-id": "01APPROVAL", "ce-source": "//flyerbase", "ce-type": ApprovalGranted,
        "ce-subject": "documents/approvals/a1", "ce-approvalid": "a1", "ce-flyerbasedryrun": "true",
        "content-type": "application/json",
      },
      body: JSON.stringify({ new: { event: "e2", decision: "granted" } }),
    });
    assert.equal(res.status, 200);
    assert.equal(res.headers.get("ce-type"), DRY_RUN_TYPE);
    const { writes } = (await res.json()) as { writes: { method: string; path: string; updateMask: string }[] };
    assert.deepEqual(writes.map((w) => [w.method, w.path, w.updateMask]), [["PATCH", "events/e2", "published,publishedAt"]]);
    assert.deepEqual(calls.map((c) => c.method), ["GET"]);
    assert.deepEqual(hooks, []);
  } finally {
    srv.close();
  }
});

test("over HTTP: the publish joins the delivery's trace", async () => {
  const { data, calls } = fakeData({ "events/e1": { status: "ok" } });
  const srv = server({ data }).listen(0);
  try {
    const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/`;
    const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
    const res = await fetch(url, {
      method: "POST", body: '{"new": {"status": "ok"}}',
      headers: {
        "ce-specversion": "1.0", "ce-id": "01TRIGGER", "ce-source": "//flyerbase",
        "ce-type": DocumentUpdated, "ce-subject": "documents/events/e1", "content-type": "application/json",
        traceparent: tp,
      },
    });
    assert.equal(res.status, 204);
    assert.equal(calls.find((c) => c.method === "PATCH")!.headers["traceparent"], tp);
  } finally {
    srv.close();
  }
});
