import { describe, mock, test } from "node:test";
import assert from "node:assert/strict";
import { randomInt } from "node:crypto";
import { readFileSync } from "node:fs";
import { setTimeout as sleep } from "node:timers/promises";
import { Flyerbase, FlyerbaseError, memoryCache, type FlyerbaseOptions } from "../src/index.js";

/** Makes up a word, another one at each call. */
function word(begin: string): string {
  return begin + Array.from({ length: 6 + randomInt(6) }, () => "abcdefghijkmnopqrstuvwxyz"[randomInt(25)]).join("");
}

const DAY = 24 * 60 * 60;

interface Asked {
  method: string;
  /** The address as it goes over the wire: fetch resolves dots, and leaves the fragment out. */
  url: URL;
  headers: Headers;
  body: string;
}

type Task = Parameters<Flyerbase["enqueue"]>[1];

type Answer = (a: Asked) => Response | Promise<Response>;

/** A client whose requests are kept, and answered by answer. */
function client(answer: Answer, opts: Omit<Partial<FlyerbaseOptions>, "url"> & { url?: `/${string}` } = {}) {
  const asked: Asked[] = [];
  const token = word("tok-");
  // The API can be below a path of its host.
  const base = `https://${word("api-")}.test${opts.url ?? ""}`;
  const fetchFn: typeof fetch = async (input, init) => {
    const r = new Request(input, init);
    const a = { method: r.method, url: new URL(r.url), headers: r.headers, body: await r.text() };
    asked.push(a);
    return answer(a);
  };
  return { db: new Flyerbase({ token, fetch: fetchFn, ...opts, url: base }), asked, token, base };
}

function json(body: unknown, status = 201, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
}

/** Takes every task, as the API does: with a time for one that waits. */
function takes(a: Asked): Response {
  const t = JSON.parse(a.body) as { id?: string; scheduleTime?: string; scheduleDelaySeconds?: number };
  const at = t.scheduleTime ?? (t.scheduleDelaySeconds ? new Date(Date.now() + t.scheduleDelaySeconds * 1000).toISOString() : undefined);
  return json({ id: t.id || word("made-up-"), ...(at !== undefined && { at }) });
}

/** What the call fails with. */
async function failure(call: () => Promise<unknown>): Promise<Error> {
  let r: unknown;
  try {
    r = await call();
  } catch (e) {
    assert.ok(e instanceof Error, `it fails with ${String(e)}, want an Error`);
    return e;
  }
  return assert.fail(`the call succeeds with ${JSON.stringify(r)}, want an error`);
}

describe("enqueue", () => {
  // The example of the item, against a queue that knows its ids.
  test("a task goes into the queue once", async () => {
    const queue = new Map<string, unknown>();
    const { db } = client((a) => {
      const t = JSON.parse(a.body) as { id: string; data: unknown };
      if (a.method !== "POST" || a.url.pathname !== "/v1/queues/thumbnails/tasks") return json({ error: "no such page" }, 404);
      if (queue.has(t.id)) return json({ id: t.id, duplicate: true, pending: true });
      queue.set(t.id, t.data);
      return json({ id: t.id });
    });
    const first = await db.enqueue("thumbnails", { id: "photo-42", data: { photo: "photos/42.jpg" } });
    const again = await db.enqueue("thumbnails", { id: "photo-42", data: { photo: "photos/43.jpg" } });
    console.log(`first: id=${first.id} duplicate=${first.duplicate}`);
    console.log(`again: id=${again.id} duplicate=${again.duplicate} pending=${again.pending}`);
    assert.deepEqual([first.id, first.duplicate, first.pending], ["photo-42", false, false]);
    assert.deepEqual([again.id, again.duplicate, again.pending], ["photo-42", true, true]);
    assert.deepEqual([...queue], [["photo-42", { photo: "photos/42.jpg" }]]);
  });

  test("the request says what the task says and nothing else", async () => {
    for (const url of [undefined, `/${word("x")}`, `/a/${word("b%20")}`] as const) {
      const { db, asked, token, base } = client(takes, { url });
      for (const data of [
        { photo: word("p"), list: [1, null, { deep: [word("d")] }], id: word("inner-"), scheduleTime: "x", data: 1 },
        null,
        0,
        false,
        "",
        word('é😀 "quoted" \u2028 '),
        [],
        {},
        -1.5,
      ]) {
        for (const id of [undefined, word("id-"), word('a b/../%2F?#&"é😀')]) {
          const queue = word("q") + "_-9";
          const before = structuredClone(data);
          const r = await db.enqueue(queue, id === undefined ? { data } : { id, data });
          assert.equal(asked.length, 1, "requests for one task");
          const [a] = asked.splice(0);
          assert.equal(`${a!.method} ${a!.url.href}`, `POST ${base}/v1/queues/${queue}/tasks`);
          assert.equal(a!.headers.get("authorization"), `Bearer ${token}`);
          assert.match(a!.headers.get("content-type") ?? "", /^application\/json\b/);
          assert.deepEqual(JSON.parse(a!.body), { data: before, ...(id !== undefined && { id }) });
          assert.deepEqual(data, before, "the data of the caller has changed");
          if (id !== undefined) assert.equal(r.id, id);
          else assert.match(r.id, /^made-up-/, "the id that the API made up");
        }
      }
    }
  });

  test("a fresh token and the global fetch", async () => {
    let n = 0;
    const seen: (string | null)[] = [];
    const real = globalThis.fetch;
    globalThis.fetch = async (input, init) => {
      seen.push(new Request(input, init).headers.get("authorization"));
      return json({ id: "x" });
    };
    try {
      const db = new Flyerbase({ url: "https://api.test/", token: async () => `t${++n}` });
      await db.enqueue("a", { data: 1 });
      await db.enqueue("a", { data: 1 });
      await new Flyerbase({ url: "https://api.test/" }).enqueue("a", { data: 1 });
    } finally {
      globalThis.fetch = real;
    }
    assert.deepEqual(seen, ["Bearer t1", "Bearer t2", null]);
  });

  test("the answer says when it is due and whether it was there already", async () => {
    const id = word("id-");
    const ms = Date.UTC(2027, randomInt(12), 1 + randomInt(28), randomInt(24), randomInt(60), randomInt(60));
    const at = new Date(ms).toISOString().replace(".000Z", "Z");
    for (const [answer, want] of [
      [{ id }, { at: undefined, duplicate: false, pending: false }],
      [
        { id, at },
        { at: ms, duplicate: false, pending: false },
      ],
      [
        { id, duplicate: true, pending: true, at },
        { at: ms, duplicate: true, pending: true },
      ],
      [
        { id, duplicate: true, pending: true },
        { at: undefined, duplicate: true, pending: true },
      ],
      [
        { id, duplicate: true },
        { at: undefined, duplicate: true, pending: false },
      ],
    ] as const) {
      // The API's word counts, also about a task that asked for another time.
      for (const task of [{ id, data: null }, { data: 1 }, { id, data: 1, delaySeconds: 60 }, { id, data: 1, at: new Date(Date.now() + 60_000) }]) {
        const { db } = client(() => json(answer));
        const r = await db.enqueue("mail", task);
        const due: Date | undefined = r.at;
        assert.ok(due === undefined || due instanceof Date, `at is ${String(due)}, want a Date or undefined`);
        assert.deepEqual({ id: r.id, at: due?.getTime(), duplicate: r.duplicate, pending: r.pending }, { id, ...want }, JSON.stringify([task, answer]));
      }
    }
  });

  // Something in between can answer in place of the API, and then nobody knows whether the task is in the queue.
  test("an answer without an id is an error", async () => {
    for (const answer of [
      () => json({}),
      () => json({ id: "" }),
      () => json({ duplicate: true, pending: true }),
      () => new Response(null, { status: 204 }),
      () => new Response("", { status: 200 }),
      () => new Response("<p>Sign in</p>", { status: 200 }),
    ]) {
      const { db, asked } = client(answer);
      await failure(() => db.enqueue("mail", { id: "x", data: 1 }));
      assert.equal(asked.length, 1, "requests for one task");
    }
  });

  test("a task waits until a time or for a while", async () => {
    const { db, asked } = client(takes);
    for (const at of [
      new Date(Date.now() + (60 + randomInt(100_000)) * 1000 + randomInt(1000)),
      new Date(Date.now() + 30 * DAY * 1000 - 60_000),
      new Date(Date.now() - randomInt(1, 1e9)), // has passed: the API has it due at once
      new Date(0),
      new Date(-randomInt(1, 1e9)),
    ]) {
      await db.enqueue("later", { data: 1, at });
      const id = word("id-");
      const r = await db.enqueue("later", { id, data: { n: 1 }, at });
      assert.equal(asked.length, 2);
      const alone = JSON.parse(asked[0]!.body) as { scheduleTime: string };
      const body = JSON.parse(asked.splice(0)[1]!.body) as { scheduleTime: string };
      assert.deepEqual(alone, { data: 1, scheduleTime: alone.scheduleTime });
      assert.equal(Date.parse(alone.scheduleTime), at.getTime());
      assert.deepEqual(body, { id, data: { n: 1 }, scheduleTime: body.scheduleTime });
      assert.equal(r.id, id);
      assert.match(body.scheduleTime, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$/);
      assert.equal(Date.parse(body.scheduleTime), at.getTime());
      assert.equal(r.at?.getTime(), at.getTime());
    }
    for (const delaySeconds of [1, 60 + randomInt(100_000), 30 * DAY]) {
      const r = await db.enqueue("later", { data: 1, delaySeconds });
      assert.deepEqual(JSON.parse(asked.splice(0)[0]!.body), { data: 1, scheduleDelaySeconds: delaySeconds });
      const id = word("id-");
      assert.equal((await db.enqueue("later", { id, data: null, delaySeconds })).id, id);
      assert.deepEqual(JSON.parse(asked.splice(0)[0]!.body), { id, data: null, scheduleDelaySeconds: delaySeconds });
      assert.ok(Math.abs(r.at!.getTime() - Date.now() - delaySeconds * 1000) < 30_000, `due at ${r.at!.toISOString()}`);
    }
    // None at all, and names that are there without a value.
    await db.enqueue("later", { data: 1, delaySeconds: 0 });
    const { scheduleDelaySeconds = 0, ...rest } = JSON.parse(asked.splice(0)[0]!.body) as { scheduleDelaySeconds?: number };
    assert.deepEqual([scheduleDelaySeconds, rest], [0, { data: 1 }]);
    await db.enqueue("later", { data: 1, delaySeconds: 5, at: undefined, id: undefined });
    assert.deepEqual(JSON.parse(asked.splice(0)[0]!.body), { data: 1, scheduleDelaySeconds: 5 });
    const at = new Date(Date.now() + 5000);
    await db.enqueue("later", { data: 1, at, delaySeconds: undefined });
    assert.equal(asked.length, 1);
  });

  test("30 days are the most to the millisecond", async () => {
    const now = Date.UTC(2027, randomInt(12), 1 + randomInt(28), 1, 2, 3, randomInt(1000));
    mock.timers.enable({ apis: ["Date"], now });
    try {
      const { db, asked } = client(() => json({ id: "x" }));
      await db.enqueue("later", { data: 1, at: new Date(now + 30 * DAY * 1000) });
      assert.equal(asked.length, 1);
      await failure(() => db.enqueue("later", { data: 1, at: new Date(now + 30 * DAY * 1000 + 1) }));
      assert.equal(asked.length, 1, "one that is a millisecond too far was sent");
    } finally {
      mock.timers.reset();
    }
  });

  test("a task that makes no sense is an error before anything is sent", async () => {
    const soon = new Date(Date.now() + 60_000);
    const { db, asked } = client(takes, { cache: memoryCache(), offlineWrites: true });
    const wrong: [string, string, Record<string, unknown>][] = [
      ["both a time and a delay", "q", { data: 1, at: soon, delaySeconds: 60 }],
      ["both, with a delay of zero", "q", { data: 1, at: soon, delaySeconds: 0 }],
      ["a delay below zero", "q", { data: 1, delaySeconds: -1 }],
      ["a delay that isn't whole", "q", { data: 1, delaySeconds: 1.5 }],
      ["a delay just below zero", "q", { data: 1, delaySeconds: -0.25 }],
      ["a delay that isn't a number", "q", { data: 1, delaySeconds: NaN }],
      ["an endless delay", "q", { data: 1, delaySeconds: Infinity }],
      ["a delay as a text", "q", { data: 1, delaySeconds: "60" }],
      ["a delay of more than 30 days", "q", { data: 1, delaySeconds: 30 * DAY + 1 }],
      ["a time more than 30 days ahead", "q", { data: 1, at: new Date(Date.now() + 30 * DAY * 1000 + 60_000) }],
      ["a time far ahead", "q", { data: 1, at: new Date(8.64e15) }],
      ["a date that isn't one", "q", { data: 1, at: new Date("tomorrow") }],
      ["a time as a text", "q", { data: 1, at: soon.toISOString() }],
      ["a time as a number", "q", { data: 1, at: soon.getTime() }],
      ["no name of a queue", "", { data: 1 }],
      ["no data", "q", {}],
      ["no data but an id", "q", { id: word("id-") }],
      ["data that is undefined", "q", { data: undefined, delaySeconds: 5 }],
    ];
    for (const [what, queue, task] of wrong) {
      const e = await failure(() => db.enqueue(queue, task as unknown as { data: unknown })).catch((e: Error) => assert.fail(`${what}: ${e.message}`));
      assert.ok(e.message.length > 5, `${what}: the error says ${JSON.stringify(e.message)}`);
      assert.equal(asked.length, 0, `${what}: a request was sent`);
    }
    assert.deepEqual(await db.pendingWrites(), []);
    await db.enqueue("q", { data: 1 });
    assert.equal(asked.length, 1, "a good task after them");
  });

  test("the name of a queue never leads to another address", async () => {
    const { db, asked, base } = client(takes, { url: "/below" });
    const w = word("x");
    for (const queue of [
      ".",
      "..",
      "../documents",
      `../../v1/documents/${w}`,
      `${w}/../..`,
      `${w}/tasks`,
      "/",
      `/${w}`,
      `${w}/`,
      "\\",
      `..\\${w}`,
      `..\\..\\${w}`,
      "%2e%2e",
      "%2E",
      ".%2e",
      "..%2f..",
      `${w}%2Ftasks`,
      `${w}?a=b`,
      `${w}#a`,
      `?${w}`,
      "#",
      "%",
      "%zz",
      ` ${w} `,
      "\t..",
      ".\n.",
      "\n",
      `é${w}😀`,
      `//${w}.test/`,
      `@${w}`,
      `${w};a=1`,
      `${w}&b`,
      `${w}+c`,
    ]) {
      await db.enqueue(queue, { data: 1 }).catch((e: unknown) => assert.ok(e instanceof Error));
      const got = asked.splice(0);
      assert.ok(got.length < 2, `${JSON.stringify(queue)}: ${got.length} requests`);
      if (got.length === 0) continue; // refused
      const u = got[0]!.url;
      const parts = u.pathname.split("/");
      assert.deepEqual([u.origin + "/" + parts[1], u.search, u.hash, parts.length], [base, "", "", 6], `${JSON.stringify(queue)} leads to ${u.href}`);
      assert.deepEqual(parts.map(decodeURIComponent), ["", "below", "v1", "queues", queue, "tasks"], `${JSON.stringify(queue)} leads to ${u.href}`);
    }
  });

  test("a refusal arrives as a FlyerbaseError with its status", async () => {
    for (const status of [400, 401, 403, 404, 409, 413, 500, 503, 504]) {
      const why = word("because ");
      const { db, asked } = client(() => json({ error: why }, status), { cache: memoryCache(), offlineWrites: true });
      const e = await failure(() => db.enqueue("mail", { id: "x", data: 1 }));
      assert.ok(e instanceof FlyerbaseError, `${status}: ${e.name}, want a FlyerbaseError`);
      assert.deepEqual([e.status, e.message], [status, why]);
      await sleep(5);
      assert.equal(asked.length, 1, `${status}: requests for one task`);
      assert.deepEqual(await db.pendingWrites(), [], `${status}: kept for later`);
    }
    // The gateway's own answers aren't JSON.
    const { db, asked } = client(() => new Response("local_rate_limited", { status: 429, headers: { "Retry-After": "7" } }));
    const e = await failure(() => db.enqueue("mail", { data: 1 }));
    assert.ok(e instanceof FlyerbaseError);
    assert.deepEqual([e.status, e.throttled, e.retryAfter, asked.length], [429, true, 7, 1]);
  });

  test("nothing is sent again or kept when the answer gets lost", async () => {
    const lost = new TypeError(word("fetch failed "));
    const cut = () =>
      new Response(new ReadableStream({ start: (c) => c.enqueue(new TextEncoder().encode('{"id":')), pull: (c) => c.error(lost) }), { status: 201 });
    const no = () => Promise.reject(lost);
    const cases: [string, Answer, Task][] = [
      ["no answer", no, { id: "x", data: 1 }],
      ["no answer, and no id", no, { data: 1 }],
      ["no answer, and a delay", no, { id: "x", data: 1, delaySeconds: 60 }],
      ["an answer that breaks off", cut, { id: "x", data: 1 }],
      ["an answer that breaks off, and no id", cut, { data: 1 }],
    ];
    await Promise.all(
      cases.map(async ([what, answer, task]) => {
        let online = false;
        const { db, asked } = client((a) => (online ? takes(a) : answer(a)), { cache: memoryCache(), offlineWrites: true });
        const e = await failure(() => db.enqueue("mail", task));
        assert.ok(!(e instanceof FlyerbaseError), `${what}: ${e.message} has the status of an answer`);
        assert.deepEqual(await db.pendingWrites(), [], `${what}: kept for later`);
        online = true;
        await db.flushPendingWrites();
        await sleep(2300); // the client tries its own writes again after a second
        assert.equal(asked.length, 1, `${what}: requests for one task`);
        // The app may.
        assert.equal((await db.enqueue("mail", { id: "x", data: 1 })).id, "x");
        assert.equal(asked.length, 2);
      }),
    );
  });

  // Writes to documents wait for the server in a queue of their own.
  test("a task doesn't wait behind writes that are kept offline", async () => {
    let online = false;
    const { db, asked } = client(
      (a) => {
        if (a.url.pathname.startsWith("/v1/queues/")) return takes(a);
        if (!online) return Promise.reject(new TypeError("offline"));
        return json({ path: "notes/n1", version: 5, eventId: "e", rulesetRevision: "r" }, 200);
      },
      { cache: memoryCache(), offlineWrites: true },
    );
    const written = db.doc("notes/n1").set({ a: 1 });
    while ((await db.pendingWrites()).length === 0) await sleep(1);
    const r = await db.enqueue("mail", { id: "now", data: 1 });
    assert.equal(r.id, "now");
    assert.equal(asked.filter((a) => a.url.pathname === "/v1/queues/mail/tasks").length, 1);
    assert.equal((await db.pendingWrites()).length, 1, "the write to the document still waits");
    online = true;
    await db.flushPendingWrites();
    assert.equal((await written).version, 5);
    assert.deepEqual(await db.pendingWrites(), []);
    assert.equal(asked.filter((a) => a.url.pathname === "/v1/queues/mail/tasks").length, 1);
  });

  test("the README says how and that an id makes it safe to try again", () => {
    // Compiled, this file is in dist/test.
    const readme = readFileSync(new URL("../../README.md", import.meta.url), "utf8");
    const parts = readme.split(/^(?=## )/m).filter((p) => /\.enqueue\(/.test(p));
    assert.ok(parts.length > 0, "no section shows db.enqueue(");
    const text = parts.join("\n").replace(/\s+/g, " ");
    for (const want of [/\bdelaySeconds\b/, /\bat\b/, /\bduplicate\b/, /\bid\b/, /\bsafe/i, /\bagain\b|\bretry|\brepeat/i, /\boffline\b/i]) {
      assert.match(text, want);
    }
  });
});
