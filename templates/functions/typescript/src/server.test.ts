import { test, after } from "node:test";
import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { server } from "./server.js";

const srv = server().listen(0);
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
