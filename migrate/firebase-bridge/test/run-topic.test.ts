// Functions made with onMessagePublished, run on the events of Flyerbase's topics.

import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { after, describe, test } from "node:test";
import { onInit } from "firebase-functions/v2";
import { onMessagePublished, type Message } from "firebase-functions/v2/pubsub";
import { functionServer, runnable } from "../src/run-function.js";

const sent = { uid: "alice", name: "Zoë", tags: [1, null] };
const heard: { id: string; source: string; subscription: string; message: Message<unknown> }[] = [];
let inits = 0;
onInit(() => void inits++);
const welcome = onMessagePublished("user-signed-up", (e) => {
  heard.push({ id: e.id, source: e.source, subscription: e.data.subscription, message: e.data.message });
  if (e.data.message.attributes.fail) throw new Error("it can't be done");
});
const server = functionServer("welcome", runnable("welcome", welcome)).listen(0);
after(() => server.close());

async function deliver(data: unknown, headers: Record<string, string> = {}) {
  const res = await fetch(`http://127.0.0.1:${(server.address() as AddressInfo).port}/`, {
    method: "POST",
    headers: {
      "content-type": "application/json", "ce-specversion": "1.0", "ce-id": "01MB", "ce-type": "dev.flyerbase.topic.v1.published", "ce-time": "2026-12-30T00:44:25.118Z",
      "ce-source": "//flyerbase/projects/demo/envs/dev/topics", "ce-subject": "topics/user-signed-up", ...headers,
    },
    body: JSON.stringify(data),
  });
  return { status: res.status, text: await res.text(), got: heard.pop() };
}
const published = (message: object, topic = "user-signed-up") => ({ topic, message: { messageId: "01MB", publishTime: "2026-12-30T00:44:25.118Z", ...message } });

describe("a function of a topic", () => {
  test("gets a payload of JSON as Pub/Sub hands it over, in both forms", async () => {
    const { status, got } = await deliver(published({ json: sent, attributes: { plan: "free" } }));
    assert.equal(status, 204);
    assert.equal(inits, 1);
    assert.equal(got!.id, "01MB");
    assert.match(got!.source, /^\/\/pubsub\.googleapis\.com\/projects\/[^/]+\/topics\/user-signed-up$/);
    assert.match(got!.subscription, /^projects\/[^/]+\/subscriptions\/./);
    assert.deepEqual(got!.message.json, sent);
    assert.deepEqual(JSON.parse(Buffer.from(got!.message.data, "base64").toString()), sent);
    assert.deepEqual(got!.message.attributes, { plan: "free" });
    assert.equal(got!.message.messageId, "01MB");
    assert.equal(got!.message.publishTime, "2026-12-30T00:44:25.118Z");
  });

  test("gets bytes, null and attributes alone", async () => {
    const bytes = await deliver(published({ data: Buffer.from("hello").toString("base64") }));
    assert.equal(Buffer.from(bytes.got!.message.data, "base64").toString(), "hello");
    assert.throws(() => bytes.got!.message.json, /Unable to parse/);
    assert.equal((await deliver(published({ json: null }))).got!.message.json, null);
    const alone = await deliver(published({ attributes: { a: "1" } }));
    assert.equal(alone.status, 204);
    assert.equal(alone.got!.message.data, "");
    assert.deepEqual(alone.got!.message.attributes, { a: "1" });
  });

  test("fails with 500, and refuses what isn't a message of a topic with 400", async () => {
    assert.equal((await deliver(published({ attributes: { fail: "1" } }))).status, 500);
    for (const [data, headers] of [
      [published({ json: 1 }), { "ce-type": "dev.flyerbase.task.v1.dispatched" }],
      [published({ json: 1 }, "other"), {}],
      [{ topic: "user-signed-up" }, {}],
      [published({ data: 7 }), {}],
      [published({ attributes: [] }), {}],
      [published({ json: 1 }), { "ce-flyerbasedryrun": "true" }],
    ] as [unknown, Record<string, string>][]) {
      const r = await deliver(data, headers);
      assert.equal(r.status, 400, r.text);
      assert.equal(r.got, undefined);
    }
  });
});
