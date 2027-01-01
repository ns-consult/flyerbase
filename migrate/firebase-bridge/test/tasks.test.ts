// getFunctions().taskQueue(): the calls of firebase-admin/functions against the emulator's queues.

import assert from "node:assert/strict";
import { mkdtemp, writeFile } from "node:fs/promises";
import { createServer, type IncomingMessage } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { Functions, FunctionsError, getFunctions } from "../src/tasks.js";
import { pg, startEmulator, token, type Emulator } from "./emulator.js";

const code = (c: string) => (err: unknown) => err instanceof FunctionsError && err.code === c;

const schema = `
entity Workload = { roles: Set<String> };
entity User = { roles: Set<String>, emailVerified: Bool };
entity Item;
entity TaskQueue;
action enqueue appliesTo { principal: [Workload, User], resource: [TaskQueue], context: {} };
`;
const policy = `
@id("shop")
permit (principal == Workload::"shop", action == Action::"enqueue", resource);
`;

describe("taskQueue", { skip: pg ? false : "FLYERBASE_TEST_PG not set" }, () => {
  let emulator: Emulator;
  const queue = (name: string, sub = "shop") => new Functions({ url: `${emulator.url}/`, token: async () => token({ sub, kind: "workload", roles: [] }) }).taskQueue(name);
  const got: { queue: string; data: unknown }[] = [];
  const server = createServer((req: IncomingMessage, res) => {
    let body = "";
    req.on("data", (d) => (body += d)).on("end", () => {
      got.push({ queue: String(req.headers["ce-subject"]), data: JSON.parse(body) });
      res.end();
    });
  });
  const arrived = async (n: number) => {
    for (const end = Date.now() + 20_000; got.length < n && Date.now() < end; ) await new Promise((r) => setTimeout(r, 20));
    return got.slice();
  };
  before(async () => {
    await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
    const dir = await mkdtemp(path.join(tmpdir(), "rules-"));
    await writeFile(path.join(dir, "schema.cedarschema"), schema);
    await writeFile(path.join(dir, "tasks.cedar"), policy);
    const functions = path.join(dir, "functions.yaml");
    await writeFile(functions, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: place-order}
spec:
  image: x
  trigger: {task: {}}
`);
    emulator = await startEmulator(["-rules", dir, "-types", "items=Item", "-functions", functions, "-function", `place-order=http://127.0.0.1:${(server.address() as AddressInfo).port}`]);
  });
  after(async () => {
    await emulator?.stop();
    server.close();
  });

  test("adds tasks to the queue of the Function that the kit deploys", async () => {
    await queue("placeOrder").enqueue({ n: 1 });
    await queue("locations/europe-west1/functions/placeOrder").enqueue({ n: 2 }, { scheduleTime: new Date(Date.now() - 60_000), dispatchDeadlineSeconds: 300, uri: "https://example.com" });
    const from = Date.now();
    await queue("placeOrder").enqueue({ n: 3 }, { scheduleDelaySeconds: 1.5 });
    const all = await arrived(3);
    assert.ok(Date.now() - from >= 1400);
    assert.deepEqual(all.map((t) => t.queue), Array(3).fill("tasks/place-order"));
    assert.deepEqual(all.map((t) => (t.data as { n: number }).n).sort(), [1, 2, 3]);
  });

  test("refuses an id that is taken, in its queue only", async () => {
    const later = { id: "order-1", scheduleDelaySeconds: 3600 };
    await queue("mailOrder").enqueue({}, later);
    await assert.rejects(queue("mailOrder").enqueue({}, later), code("functions/task-already-exists"));
    await queue("printOrder").enqueue({}, later);
  });

  test("fails as Firebase does", async () => {
    await assert.rejects(queue("placeOrder", "somebody").enqueue({}), code("functions/permission-denied"));
    await assert.rejects(queue("placeOrder").enqueue({}, { scheduleDelaySeconds: 31 * 24 * 3600 }), code("functions/invalid-argument"));
    await assert.rejects(queue("placeOrder").enqueue({}, { scheduleTime: new Date(), scheduleDelaySeconds: 1 }), code("functions/invalid-argument"));
    await assert.rejects(queue("placeOrder").enqueue({}, { scheduleTime: new Date("x") }), code("functions/invalid-argument"));
    await assert.rejects(queue("placeOrder").enqueue({}, { headers: { a: "b" } } as never), code("functions/invalid-argument"));
    await assert.rejects(queue("placeOrder").delete("order-1"), /flyerbase tasks delete place-order/);
  });
});

test("names a queue as the kit names the Function", () => {
  const f = new Functions();
  for (const [name, want] of Object.entries({ placeOrder: "place-order", "admin-cleanUp": "admin-clean-up", "place-order": "place-order", "projects/p/locations/l/functions/HTMLToPdf": "html-to-pdf" })) {
    assert.equal(f.taskQueue(name).name, want);
  }
  for (const bad of ["", "a/b", "locations/l/functions/"]) assert.throws(() => f.taskQueue(bad), code("functions/invalid-argument"));
  assert.equal(f.taskQueue("a", { scope: "global" }).name, "a");
  for (const scope of ["resize-images", { scope: "extension", instance: "resize-images" }]) assert.throws(() => f.taskQueue("a", scope), /Extensions/);
});

test("getFunctions says what is missing at the first task", async () => {
  for (const name of ["FLYERBASE_DATA_URL", "FLYERBASE_AUTH_URL", "FLYERBASE_TOKEN"]) delete process.env[name];
  const q = getFunctions({ name: "app" }).taskQueue("placeOrder");
  await assert.rejects(q.enqueue({}), /needs FLYERBASE_DATA_URL/);
  process.env.FLYERBASE_DATA_URL = "http://127.0.0.1:1";
  await assert.rejects(q.enqueue({}), /needs FLYERBASE_AUTH_URL/);
  process.env.FLYERBASE_TOKEN = "t";
  await assert.rejects(q.enqueue({}), code("functions/internal-error"));
});
