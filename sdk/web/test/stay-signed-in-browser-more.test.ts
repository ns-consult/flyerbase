import { test } from "node:test";
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { inspect } from "node:util";
import * as sdk from "../src/index.js";
import { FlyerbaseError } from "../src/index.js";

const webRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

interface Session {
  (): Promise<string>;
  refresh(): Promise<string>;
  signOut(): void;
}

interface Options {
  url: string;
  refreshToken: string;
  onRefreshToken?: (token: string) => void;
  onSignedOut?: () => void;
  fetch?: typeof globalThis.fetch;
}

function make(opts: Options): Session {
  const fn = (sdk as Record<string, unknown>).refreshToken;
  assert.equal(typeof fn, "function", "refreshToken is not exported from @flyerbase/web yet");
  return (fn as (o: Options) => Session)(opts);
}

const rand = (prefix: string) => `${prefix}-${randomBytes(6).toString("hex")}`;
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

/** The refresh token that a call to the Auth API carries. */
async function sent(init?: RequestInit): Promise<string> {
  return new URLSearchParams(await new Response(init?.body ?? "").text()).get("refresh_token") ?? "";
}

/** What p fails with; it is an error of the test if p doesn't fail. */
async function failure(p: Promise<unknown>, what: string): Promise<unknown> {
  try {
    await p;
  } catch (e) {
    return e;
  }
  assert.fail(`${what} must fail`);
}

/** Nothing of an error, also not its cause, its stack or a field of it, has one of the tokens. */
function clean(err: unknown, tokens: string[], what: string): void {
  const all = inspect(err, { depth: 9, showHidden: true, maxStringLength: null, maxArrayLength: null });
  for (const t of tokens) assert.ok(!all.includes(t), `${what}: a token is in the error`);
}

function signedOut(err: unknown, what: string): void {
  assert.ok(err instanceof FlyerbaseError, `${what}: want a FlyerbaseError, got ${inspect(err)}`);
  assert.equal(err.status, 401, `${what}: want the status 401`);
}

test("stay-signed-in-browser: trouble at the Auth API is no refusal", async (t) => {
  const rt = rand("rt");
  const troubles: Array<[string, () => Response]> = [
    ["429", () => json({ error: "slow_down" }, 429)],
    ["500 that names the token", () => json({ error: "server_error", error_description: `no luck with ${rt}` }, 500)],
    ["502 with a proxy's page", () => new Response(`<html>bad gateway ${rt}</html>`, { status: 502, headers: { "Content-Type": "text/html" } })],
    ["503", () => json({ error: "temporarily_unavailable" }, 503)],
    ["a page in place of an answer", () => new Response("<html>Welcome to this Wi-Fi</html>", { status: 200, headers: { "Content-Type": "text/html" } })],
    ["a lost connection", () => { throw new TypeError(`fetch failed, ${rt}`, { cause: new Error(`body was ${rt}`) }); }],
  ];
  t.mock.timers.enable({ apis: ["Date"], now: Date.UTC(2026, 11, 29, 12) });
  for (const [name, trouble] of troubles) {
    const at1 = rand("at1");
    const at2 = rand("at2");
    let mode: "first" | "trouble" | "again" = "first";
    let outs = 0;
    const session = make({
      url: "https://auth.example.test",
      refreshToken: rt,
      onSignedOut: () => { outs++; },
      fetch: async () => (mode === "trouble" ? trouble() : json({ access_token: mode === "first" ? at1 : at2, expires_in: 900 })),
    });
    assert.equal(await session(), at1);
    mode = "trouble";
    t.mock.timers.tick(860_000); // 40 s before the token ends
    assert.equal(await session(), at1, `${name}: requests go on with a token that is still good`);
    // refresh() promises a new token, so it doesn't pass the old one off as one.
    clean(await failure(session.refresh(), `${name}: refresh()`), [rt, at1], name);
    assert.equal(await session(), at1, `${name}: a refresh() that failed takes nothing away`);
    t.mock.timers.tick(100_000); // a minute after it has ended
    clean(await failure(session(), `${name}: a request with a token that has ended`), [rt, at1], name);
    assert.equal(outs, 0, `${name}: nobody is signed out`);
    mode = "again";
    assert.equal(await session(), at2, `${name}: it goes on once the Auth API answers again`);
    assert.equal(outs, 0, `${name}: nobody is signed out`);
  }
});

test("stay-signed-in-browser: a refusal counts at once, also while the last token is still good", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.UTC(2026, 11, 29, 12) });
  for (const how of ["the next request", "refresh()"]) {
    const rt = rand("rt");
    const at = rand("at");
    let asks = 0;
    let outs = 0;
    const session = make({
      url: "https://auth.example.test",
      refreshToken: rt,
      onSignedOut: () => { outs++; },
      fetch: async () => {
        asks++;
        return asks === 1 ? json({ access_token: at, expires_in: 900 }) : json({ error: "invalid_grant", error_description: `${rt} was withdrawn` }, 401);
      },
    });
    assert.equal(await session(), at);
    if (how !== "refresh()") t.mock.timers.tick(860_000); // 40 s before the token ends
    const err = await failure(how === "refresh()" ? session.refresh() : session(), how);
    signedOut(err, how);
    clean(err, [rt, at], how);
    for (const [name, call] of [["a request", () => session()], ["refresh()", () => session.refresh()]] as const) {
      signedOut(await failure(call(), `${name} after a refusal at ${how}`), `${name} after a refusal at ${how}`);
    }
    assert.equal(asks, 2, `${how}: the refused token isn't sent again`);
    assert.equal(outs, 1, `${how}: onSignedOut is called once`);
  }
});

test("stay-signed-in-browser: an onSignedOut that throws doesn't hide that nobody is signed in", async () => {
  const rt = rand("rt");
  let outs = 0;
  const session = make({
    url: "https://auth.example.test",
    refreshToken: rt,
    onSignedOut: () => { outs++; throw new TypeError("no such page"); },
    fetch: async () => json({ error: "invalid_grant" }, 401),
  });
  for (const what of ["the request", "the request after it"]) {
    const err = await failure(session(), what);
    signedOut(err, what);
    clean(err, [rt], what);
  }
  assert.equal(outs, 1, "onSignedOut is called once");
});

test("stay-signed-in-browser: refresh gives a token that was asked for after the call", async () => {
  const rts = [rand("rt1"), rand("rt2"), rand("rt3")];
  const ats = [rand("at1"), rand("at2")];
  const saved: string[] = [];
  let begun!: () => void;
  const hasBegun = new Promise<void>((r) => { begun = r; });
  let let1!: () => void;
  const gate = new Promise<void>((r) => { let1 = r; });
  let asks = 0;
  let outs = 0;
  const session = make({
    url: "https://auth.example.test",
    refreshToken: rts[0],
    onRefreshToken: (x) => { saved.push(x); },
    onSignedOut: () => { outs++; },
    fetch: async (_input, init) => {
      const n = asks++;
      // A refresh token is good once, as the answer brings the next one.
      if ((await sent(init)) !== rts[n]) return json({ error: "invalid_grant" }, 401);
      if (n === 0) {
        begun();
        await gate;
      }
      return json({ access_token: ats[n], refresh_token: rts[n + 1], expires_in: 900 });
    },
  });
  const older = session();
  await hasBegun;
  // Somebody's claims change here, so the answer to the first question doesn't have them.
  const fresh = session.refresh();
  let1();
  assert.equal(await fresh, ats[1], "refresh() gave the token that was asked for before the call");
  assert.ok(ats.includes(await older));
  assert.equal(await session(), ats[1], "a request after it uses the new one");
  assert.deepEqual([asks, outs, saved], [2, 0, rts.slice(1)]);
});

test("stay-signed-in-browser: the question is a form, sent with the browser's own fetch", async (t) => {
  const rt = rand("rt");
  const at = rand("at");
  const seen: Array<{ url: string; method: string; type: string; grant: string | null; token: string | null }> = [];
  // A browser's fetch refuses to be called as a method of another object.
  const own = async function (this: unknown, input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
    if (this !== undefined && this !== globalThis) throw new TypeError("Failed to execute 'fetch' on 'Window': Illegal invocation");
    const req = new Request(input, init);
    const form = new URLSearchParams(await req.text());
    seen.push({ url: req.url, method: req.method, type: req.headers.get("content-type") ?? "", grant: form.get("grant_type"), token: form.get("refresh_token") });
    return json({ access_token: at, expires_in: 900 });
  };
  t.mock.method(globalThis, "fetch", own as typeof globalThis.fetch);
  const session = make({ url: "https://auth.example.test", refreshToken: rt });
  assert.equal(await session(), at);
  assert.equal(seen.length, 1);
  assert.match(seen[0].type, /^application\/x-www-form-urlencoded/i, "the Auth API reads only a form that says it is one");
  assert.deepEqual([seen[0].url, seen[0].method, seen[0].grant, seen[0].token], ["https://auth.example.test/v1/token", "POST", "refresh_token", rt]);
});

test("stay-signed-in-browser: whatever the Auth API says after signOut changes nothing", async () => {
  const answers: Array<[string, (at: string, rt: string) => Response]> = [
    ["a token", (at, rt) => json({ access_token: at, refresh_token: rt, expires_in: 900 })],
    ["a refusal", (_at, rt) => json({ error: "invalid_grant", error_description: rt }, 401)],
    ["a server's error", () => json({ error: "server_error" }, 500)],
    ["a lost connection", (_at, rt) => { throw new TypeError(`fetch failed, ${rt}`); }],
  ];
  for (const [name, answer] of answers) {
    const [rt, rt2, at, at2] = [rand("rt"), rand("rt2"), rand("at"), rand("at2")];
    const saved: string[] = [];
    let asks = 0;
    let outs = 0;
    let begun!: () => void;
    const hasBegun = new Promise<void>((r) => { begun = r; });
    let release!: () => void;
    const gate = new Promise<void>((r) => { release = r; });
    const session = make({
      url: "https://auth.example.test",
      refreshToken: rt,
      onRefreshToken: (x) => { saved.push(x); },
      onSignedOut: () => { outs++; },
      fetch: async () => {
        if (asks++ === 0) return json({ access_token: at, expires_in: 900 });
        begun();
        await gate;
        return answer(at2, rt2);
      },
    });
    assert.equal(await session(), at);
    const late = session.refresh();
    const lateErr = failure(late, `${name}: a refresh() that signOut() overtook`);
    await hasBegun;
    session.signOut();
    const before = outs; // whether signOut() itself calls onSignedOut isn't said
    signedOut(await failure(session(), `${name}: a request while the answer is on its way`), name);
    release();
    const err = await lateErr;
    signedOut(err, `${name}: the refresh() that was on its way`);
    clean(err, [rt, rt2, at, at2], name);
    signedOut(await failure(session(), `${name}: a request after it`), name);
    signedOut(await failure(session.refresh(), `${name}: refresh() after it`), name);
    assert.deepEqual([asks, outs - before, saved], [2, 0, []], `${name}: nothing is asked, called or saved after signOut()`);
  }
});

test("stay-signed-in-browser: the new refresh token isn't lost when the app can't save it", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.UTC(2026, 11, 29, 12) });
  const rts = [rand("rt1"), rand("rt2"), rand("rt3")];
  const ats = [rand("at1"), rand("at2")];
  const asked: string[] = [];
  let outs = 0;
  const session = make({
    url: "https://auth.example.test",
    refreshToken: rts[0],
    onRefreshToken: (x) => { if (x === rts[1]) throw new Error("QuotaExceededError"); },
    onSignedOut: () => { outs++; },
    fetch: async (_input, init) => {
      const n = asked.length;
      asked.push(await sent(init));
      return json({ access_token: ats[n], refresh_token: rts[n + 1], expires_in: 900 });
    },
  });
  // Whether this request hears of the app's own error isn't said.
  await session().catch(() => undefined);
  assert.equal(await session.refresh(), ats[1]);
  assert.deepEqual([asked, outs], [rts.slice(0, 2), 0], "the next question has the new refresh token");
});

test("stay-signed-in-browser: README shows how to keep the token and what that means", () => {
  const lines = readFileSync(path.join(webRoot, "README.md"), "utf8").split("\n");
  const at = lines.findIndex((l) => /\brefreshToken\(/.test(l));
  assert.ok(at >= 0, "sdk/web/README.md shows no call of refreshToken()");
  let fence = false;
  const heads = lines.map((l) => {
    if (/^\s*```/.test(l)) fence = !fence;
    return fence ? 0 : (/^(#+)\s/.exec(l)?.[1].length ?? 0);
  });
  let from = at;
  while (from > 0 && !heads[from]) from--;
  let to = at + 1;
  while (to < lines.length && !(heads[to] && heads[to] <= heads[from])) to++;
  const section = lines.slice(from, to).join("\n");
  for (const [what, re] of [
    ["how the new refresh token is saved", /onRefreshToken/],
    ["where an app keeps it", /localStorage|sessionStorage|IndexedDB|cookie/i],
    ["how the other tabs hear of it", /BroadcastChannel|storage['"`]? event|['"`]storage['"`]|onstorage/i],
    ["who else can read it there", /XSS|cross-site|script|attacker|steal|stolen|malicious|injected/i],
    ["what happens when somebody is signed out", /onSignedOut|signOut/],
  ] as const) {
    assert.match(section, re, `the section on refreshToken() doesn't say ${what}`);
  }
});
