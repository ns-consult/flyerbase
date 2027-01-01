// PubSub: what server code publishes reaches an onMessagePublished function on the emulator.

import assert from "node:assert/strict";
import { mkdtemp, writeFile } from "node:fs/promises";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { onMessagePublished } from "firebase-functions/v2/pubsub";
import { PubSub, PubSubError } from "../src/pubsub.js";
import { functionServer, runnable } from "../src/run-function.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const code = (c: number) => (err: unknown) => err instanceof PubSubError && err.code === c;

describe("PubSub", { skip: pg ? false : "FLYERBASE_TEST_PG not set" }, () => {
  let emulator: Emulator;
  const pubsub = (sub = "shop") => new PubSub({ projectId: "acme", url: emulator.url, token: async () => token({ sub, kind: "workload", roles: [] }) });
  const got: { id: string; json: unknown; text: string; attributes: unknown }[] = [];
  const fn = onMessagePublished("sign-ups", ({ data: { message } }) => {
    const text = Buffer.from(message.data, "base64").toString();
    got.push({ id: message.messageId, json: text.startsWith("{") ? message.json : undefined, text, attributes: message.attributes });
  });
  const server = functionServer("signUps", runnable("signUps", fn));
  before(async () => {
    await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
    const dir = await mkdtemp(path.join(tmpdir(), "rules-"));
    await writeFile(path.join(dir, "schema.cedarschema"), `
entity Workload = { roles: Set<String> };
entity User = { roles: Set<String>, emailVerified: Bool };
entity Item;
entity EventTopic;
action publish appliesTo { principal: [Workload, User], resource: [EventTopic], context: {} };
`);
    await writeFile(path.join(dir, "topics.cedar"), `@id("shop") permit (principal == Workload::"shop", action == Action::"publish", resource);\n`);
    const functions = path.join(dir, "functions.yaml");
    await writeFile(functions, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: sign-ups}
spec:
  image: x
  trigger: {topic: {name: sign-ups}}
`);
    emulator = await startEmulator(["-rules", dir, "-types", "items=Item", "-functions", functions, "-function", `sign-ups=http://127.0.0.1:${(server.address() as AddressInfo).port}`]);
  });
  after(async () => {
    await emulator?.stop();
    server.close();
  });

  test("messages arrive as onMessagePublished reads them", async () => {
    const topic = pubsub().topic("sign-ups", { batching: { maxMessages: 10 } });
    const json = { uid: "ana" };
    const text = JSON.stringify(json);
    const want = [
      { id: await topic.publishMessage({ json, attributes: { plan: "free" } }), json, text, attributes: { plan: "free" } },
      { id: await topic.publishMessage({ data: Buffer.from(text) }), json, text, attributes: {} },
      { id: await topic.publishMessage({ data: Buffer.from("plain ü") }), json: undefined, text: "plain ü", attributes: {} },
      { id: await pubsub().topic("projects/acme/topics/sign-ups").publish(Buffer.from(text), { old: "1" }), json, text, attributes: { old: "1" } },
      { id: await topic.publishJSON(json), json, text, attributes: {} },
    ];
    for (const end = Date.now() + 20_000; got.length < want.length && Date.now() < end; ) await new Promise((r) => setTimeout(r, 20));
    const byId = (a: { id: string }, b: { id: string }) => a.id.localeCompare(b.id);
    assert.deepEqual(got.sort(byId), want.sort(byId));
  });

  test("refuses what would get lost", async () => {
    const topic = pubsub().topic("sign-ups");
    await assert.rejects(topic.publishMessage({ json: 1, orderingKey: "a" } as never), /no orderingKey/);
    await assert.rejects(topic.publishMessage({ json: 1 }, () => {}), /no callback/);
    await assert.rejects(topic.publishMessage({ json: 1, data: Buffer.from("1") }), code(3));
    await assert.rejects(topic.publishMessage({ data: "text" as never }), /is a Buffer/);
    await assert.rejects(topic.publishMessage({}), code(3));
    await assert.rejects(pubsub().topic("x").publishMessage({ json: 1 }), code(3)); // too short a name
    await assert.rejects(pubsub("somebody").topic("sign-ups").publishMessage({ json: 1 }), code(7));
  });
});

test("says what is missing at the first message, and when nobody answers", async () => {
  for (const name of ["FLYERBASE_DATA_URL", "FLYERBASE_AUTH_URL", "FLYERBASE_TOKEN"]) delete process.env[name];
  await assert.rejects(new PubSub().topic("sign-ups").publishMessage({ json: 1 }), /PubSub needs FLYERBASE_DATA_URL/);
  await assert.rejects(new PubSub({ url: "http://127.0.0.1:1", token: async () => "t" }).topic("sign-ups").publishMessage({ json: 1 }), code(14));
});
