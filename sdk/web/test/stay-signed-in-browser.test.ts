import { test } from "node:test";
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import * as sdk from "../src/index.js";
import { Flyerbase, FlyerbaseError } from "../src/index.js";

const webRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

interface RefreshTokenOptions {
  url: string;
  refreshToken: string;
  onRefreshToken?: (token: string) => void;
  onSignedOut?: () => void;
  fetch?: typeof globalThis.fetch;
}

interface RefreshSession {
  (): Promise<string>;
  refresh(): Promise<string>;
  signOut(): void;
}

type RefreshTokenFn = (opts: RefreshTokenOptions) => RefreshSession;

function getRefreshToken(): RefreshTokenFn {
  const fn = (sdk as Record<string, unknown>).refreshToken;
  assert.equal(typeof fn, "function", "refreshToken is not exported from @flyerbase/web yet");
  return fn as RefreshTokenFn;
}

function rand(prefix: string): string {
  return `${prefix}-${randomBytes(4).toString("hex")}`;
}

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

function jsonResp(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

interface AuthCall {
  method: string;
  url: string;
  contentType: string;
  grantType: string | null;
  refreshToken: string | null;
}

async function parseAuthCall(input: RequestInfo | URL, init?: RequestInit): Promise<AuthCall> {
  const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
  const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
  const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
  const rawBody =
    init?.body !== undefined && init?.body !== null
      ? await new Response(init.body).text()
      : "";
  const params = new URLSearchParams(rawBody);
  return {
    method,
    url,
    contentType: headers.get("content-type") ?? "",
    grantType: params.get("grant_type"),
    refreshToken: params.get("refresh_token"),
  };
}

function dataFetch(seenAuth: string[]): typeof globalThis.fetch {
  return async (input, init) => {
    const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
    seenAuth.push(headers.get("authorization") ?? "");
    return jsonResp({
      path: "notes/n1",
      data: { ok: true },
      version: 1,
      createTime: "2026-12-29T12:00:00Z",
      updateTime: "2026-12-29T12:00:00Z",
    });
  };
}

test("stay-signed-in-browser: demo", async () => {
  console.log(`@flyerbase/web refreshToken export: ${typeof (sdk as Record<string, unknown>).refreshToken}`);
  const refreshToken = getRefreshToken();
  const rotated: string[] = [];
  let authCalls = 0;
  const authFetch: typeof globalThis.fetch = async (input, init) => {
    const call = await parseAuthCall(input, init);
    authCalls++;
    assert.equal(call.method, "POST");
    assert.equal(call.url, "https://auth.example.test/v1/token");
    assert.equal(call.grantType, "refresh_token");
    return jsonResp({
      access_token: `at-${authCalls}`,
      refresh_token: `rt-${authCalls + 1}`,
      expires_in: 900,
    });
  };

  const session = refreshToken({
    url: "https://auth.example.test",
    refreshToken: "rt-1",
    onRefreshToken: (t) => rotated.push(t),
    fetch: authFetch,
  });

  const seen: string[] = [];
  const fb = new Flyerbase({ url: "https://api.example.test", token: session, fetch: dataFetch(seen) });

  await fb.doc("notes/n1").get();
  console.log(`first read sent: ${seen[0]} (auth calls=${authCalls}, rotated=${rotated.join(",")})`);

  await session.refresh();
  await fb.doc("notes/n1").get();
  console.log(`after refresh() sent: ${seen[1]} (auth calls=${authCalls}, rotated=${rotated.join(",")})`);

  session.signOut();
  let signOutStatus = 0;
  try {
    await fb.doc("notes/n1").get();
  } catch (err) {
    assert.ok(err instanceof FlyerbaseError);
    signOutStatus = err.status;
  }
  console.log(`after signOut() status: ${signOutStatus}`);

  assert.equal(seen[0], "Bearer at-1");
  assert.equal(seen[1], "Bearer at-2");
  assert.deepEqual(rotated, ["rt-2", "rt-3"]);
  assert.equal(signOutStatus, 401);
});

test("stay-signed-in-browser: lazy start, single-flight concurrency, and proactive timing", async (t) => {
  const refreshToken = getRefreshToken();

  // 1. Lazy start & single-flight for many concurrent requests.
  const rt1 = rand("rt1");
  const at1 = rand("at1");
  let authCalls = 0;
  const seenCalls: AuthCall[] = [];
  const authFetch1: typeof globalThis.fetch = async (input, init) => {
    const c = await parseAuthCall(input, init);
    seenCalls.push(c);
    authCalls++;
    await sleep(60);
    return jsonResp({ access_token: at1, expires_in: 900 });
  };

  const session1 = refreshToken({
    url: "https://auth.example.test/",
    refreshToken: rt1,
    fetch: authFetch1,
  });
  // Must not call Auth API before first token is needed.
  assert.equal(authCalls, 0, "refreshToken must fetch lazily when first needed");

  const seenAuth: string[] = [];
  const fb = new Flyerbase({ url: "https://api.example.test", token: session1, fetch: dataFetch(seenAuth) });
  await Promise.all(Array.from({ length: 8 }, () => fb.doc("notes/n1").get()));
  assert.equal(authCalls, 1, "many concurrent requests must ask the Auth API only once");
  assert.equal(seenCalls[0].url, "https://auth.example.test/v1/token");
  assert.equal(seenCalls[0].grantType, "refresh_token");
  assert.equal(seenCalls[0].refreshToken, rt1);
  assert.equal(seenAuth.length, 8);
  for (const h of seenAuth) {
    assert.equal(h, `Bearer ${at1}`);
  }

  // 2. Shorter life (< 2 min): reuses before halfway, refreshes after halfway.
  let shortN = 0;
  const shortAt1 = rand("short1");
  const shortAt2 = rand("short2");
  const shortSession = refreshToken({
    url: "https://auth.example.test",
    refreshToken: rand("rt-short"),
    fetch: async () => {
      shortN++;
      return jsonResp({ access_token: shortN === 1 ? shortAt1 : shortAt2, expires_in: 0.8 });
    },
  });
  assert.equal(await shortSession(), shortAt1);
  await sleep(150);
  assert.equal(await shortSession(), shortAt1, "must reuse cached token before halfway of a short life");
  assert.equal(shortN, 1);
  await sleep(350); // total ~500ms > 400ms (halfway of 0.8s)
  assert.equal(await shortSession(), shortAt2, "must refresh after halfway of a short life");
  assert.equal(shortN, 2);

  // 3. Standard 15-minute life: reuses at 13m50s (past halfway, before last minute), refreshes at 14m10s (within last minute).
  t.mock.timers.enable({ apis: ["Date"] });
  try {
    let longN = 0;
    const longAt1 = rand("long1");
    const longAt2 = rand("long2");
    const longSession = refreshToken({
      url: "https://auth.example.test",
      refreshToken: rand("rt-long"),
      fetch: async () => {
        longN++;
        return jsonResp({ access_token: longN === 1 ? longAt1 : longAt2, expires_in: 900 });
      },
    });
    assert.equal(await longSession(), longAt1);
    t.mock.timers.tick(830_000); // 13m50s: 70s before expiry (still before the last minute)
    assert.equal(await longSession(), longAt1, "must reuse 15-minute token before the last minute");
    assert.equal(longN, 1);
    t.mock.timers.tick(20_000); // 14m10s: 50s before expiry (inside the last minute)
    assert.equal(await longSession(), longAt2, "must refresh 15-minute token inside the last minute before expiry");
    assert.equal(longN, 2);
  } finally {
    t.mock.timers.reset();
  }
});

test("stay-signed-in-browser: refresh token rotation and forced refresh while requests run", async () => {
  const refreshToken = getRefreshToken();
  const rt1 = rand("rt1");
  const rt2 = rand("rt2");
  const rt3 = rand("rt3");
  const at1 = rand("at1");
  const at2 = rand("at2");
  const at3 = rand("at3");

  const sentRTs: Array<string | null> = [];
  const rotated: string[] = [];
  let n = 0;
  const session = refreshToken({
    url: "https://auth.example.test",
    refreshToken: rt1,
    onRefreshToken: (t) => rotated.push(t),
    fetch: async (input, init) => {
      const c = await parseAuthCall(input, init);
      sentRTs.push(c.refreshToken);
      n++;
      if (n === 1) return jsonResp({ access_token: at1, refresh_token: rt2, expires_in: 900 });
      if (n === 2) {
        await sleep(50);
        return jsonResp({ access_token: at2, refresh_token: rt3, expires_in: 900 });
      }
      return jsonResp({ access_token: at3, expires_in: 900 });
    },
  });

  // First acquisition rotates rt1 -> rt2.
  assert.equal(await session(), at1);
  assert.deepEqual(sentRTs, [rt1]);
  assert.deepEqual(rotated, [rt2]);

  // Run data requests concurrently while calling session.refresh().
  const seenAuth: string[] = [];
  let releaseInFlight!: () => void;
  const inFlightGate = new Promise<void>((r) => { releaseInFlight = r; });
  let slowStarted!: () => void;
  const slowStartedP = new Promise<void>((r) => { slowStarted = r; });

  const fb = new Flyerbase({
    url: "https://api.example.test",
    token: session,
    fetch: async (input, init) => {
      const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
      const auth = headers.get("authorization") ?? "";
      seenAuth.push(auth);
      if (seenAuth.length === 1) {
        slowStarted();
        await inFlightGate;
      }
      return jsonResp({ path: "notes/n1", data: { ok: true }, version: 1 });
    },
  });

  const slowReq = fb.doc("notes/n1").get();
  await slowStartedP;

  // Forced refresh while slowReq is still in flight gets at2 and rotates rt2 -> rt3.
  const refreshed = await session.refresh();
  assert.equal(refreshed, at2);
  assert.deepEqual(sentRTs, [rt1, rt2]);
  assert.deepEqual(rotated, [rt2, rt3]);

  // Requests starting after await session.refresh() must use at2.
  await fb.doc("notes/n1").get();
  releaseInFlight();
  await slowReq;

  assert.equal(seenAuth[0], `Bearer ${at1}`);
  assert.equal(seenAuth[1], `Bearer ${at2}`);

  // Next refresh sends rt3 and when response has no new refresh_token, onRefreshToken is not called again.
  assert.equal(await session.refresh(), at3);
  assert.deepEqual(sentRTs, [rt1, rt2, rt3]);
  assert.deepEqual(rotated, [rt2, rt3]);
});

test("stay-signed-in-browser: unreachable Auth API with good vs ended token", async () => {
  const refreshToken = getRefreshToken();
  const rt = rand("rt-net");
  const at1 = rand("at-net1");
  const at2 = rand("at-net2");
  let mode: "ok1" | "down" | "ok2" = "ok1";
  let signedOut = 0;

  const session = refreshToken({
    url: "https://auth.example.test",
    refreshToken: rt,
    onSignedOut: () => { signedOut++; },
    fetch: async () => {
      if (mode === "down") {
        throw new TypeError(`network down for ${rt}`);
      }
      if (mode === "ok1") {
        return jsonResp({ access_token: at1, expires_in: 0.8 });
      }
      return jsonResp({ access_token: at2, expires_in: 900 });
    },
  });

  // Acquire token (life 0.8s, proactive refresh at 0.4s, ends at 0.8s).
  assert.equal(await session(), at1);

  // Auth API goes away after halfway (0.45s) while token is still good (0.35s left).
  mode = "down";
  await sleep(450);
  const stillGood = await session();
  assert.equal(stillGood, at1, "must keep using valid cached token when Auth API is unreachable");
  assert.equal(signedOut, 0, "network outage must not trigger onSignedOut");

  // Wait until token has actually ended (> 0.8s total). Now request must fail without leaking tokens.
  await sleep(450);
  let err: unknown;
  try {
    await session();
  } catch (e) {
    err = e;
  }
  assert.ok(err instanceof Error, "must fail when token has ended and Auth API is unreachable");
  assert.ok(!String(err).includes(rt), "error must not contain refresh token");
  assert.ok(!String(err).includes(at1), "error must not contain access token");
  assert.equal(signedOut, 0, "unreachable Auth API must not call onSignedOut");

  // Once Auth API recovers, session works again.
  mode = "ok2";
  assert.equal(await session(), at2);
});

test("stay-signed-in-browser: refused refresh token returns 401, calls onSignedOut once, and stops retrying", async () => {
  const refreshToken = getRefreshToken();
  for (const status of [400, 401, 403]) {
    const rt = rand(`rt-refused-${status}`);
    let calls = 0;
    let signedOut = 0;

    const session = refreshToken({
      url: "https://auth.example.test",
      refreshToken: rt,
      onSignedOut: () => { signedOut++; },
      fetch: async () => {
        calls++;
        return jsonResp({ error: "invalid_grant", error_description: `bad token ${rt}` }, status);
      },
    });

    const fb = new Flyerbase({ url: "https://api.example.test", token: session, fetch: dataFetch([]) });
    const results = await Promise.allSettled([fb.doc("notes/a").get(), fb.doc("notes/b").get()]);
    assert.equal(calls, 1, `status ${status}: concurrent calls must hit Auth API only once`);
    assert.equal(signedOut, 1, `status ${status}: onSignedOut must be called once`);
    for (const r of results) {
      assert.equal(r.status, "rejected");
      assert.ok(r.reason instanceof FlyerbaseError, `status ${status}: want FlyerbaseError`);
      assert.equal(r.reason.status, 401, `status ${status}: want FlyerbaseError.status === 401`);
      assert.ok(!String(r.reason).includes(rt), "refusal error must not contain refresh token");
    }

    // Subsequent calls must fail with 401 FlyerbaseError without sending the refused token again.
    let err2: unknown;
    try {
      await fb.doc("notes/c").get();
    } catch (e) {
      err2 = e;
    }
    assert.ok(err2 instanceof FlyerbaseError);
    assert.equal(err2.status, 401);
    assert.equal(calls, 1, `status ${status}: refused refresh token must not be sent again`);
    assert.equal(signedOut, 1, `status ${status}: onSignedOut must still only have been called once`);
    assert.ok(!String(err2).includes(rt), "subsequent error must not contain refresh token");
  }
});

test("stay-signed-in-browser: signOut forgets tokens even while an Auth API answer is in flight", async () => {
  const refreshToken = getRefreshToken();
  const rt1 = rand("rt-so1");
  const rt2 = rand("rt-so2");
  const at1 = rand("at-so1");

  let releaseAuth!: () => void;
  const authGate = new Promise<void>((r) => { releaseAuth = r; });
  let authStarted!: () => void;
  const authStartedP = new Promise<void>((r) => { authStarted = r; });

  let calls = 0;
  const rotated: string[] = [];
  const session = refreshToken({
    url: "https://auth.example.test",
    refreshToken: rt1,
    onRefreshToken: (t) => rotated.push(t),
    fetch: async () => {
      calls++;
      authStarted();
      await authGate;
      return jsonResp({ access_token: at1, refresh_token: rt2, expires_in: 900 });
    },
  });

  // Start a request so Auth API call is in flight, then call signOut() before it resolves.
  const inflight = session();
  await authStartedP;
  session.signOut();
  releaseAuth();

  let err1: unknown;
  try {
    await inflight;
  } catch (e) {
    err1 = e;
  }
  assert.ok(err1 instanceof FlyerbaseError, "in-flight call resolved after signOut() must fail with FlyerbaseError");
  assert.equal(err1.status, 401);
  assert.ok(!String(err1).includes(rt1) && !String(err1).includes(rt2) && !String(err1).includes(at1));
  assert.deepEqual(rotated, [], "late rotated refresh token must be ignored after signOut()");

  // Subsequent requests must fail with 401 without calling Auth API again.
  let err2: unknown;
  try {
    await session();
  } catch (e) {
    err2 = e;
  }
  assert.ok(err2 instanceof FlyerbaseError);
  assert.equal(err2.status, 401);
  assert.equal(calls, 1, "must not call Auth API after signOut()");
});

test("stay-signed-in-browser: empty address or empty token throws at once, and README documents persistence and tabs", () => {
  const refreshToken = getRefreshToken();
  for (const bad of [
    { url: "", refreshToken: "rt-ok" },
    { url: "   ", refreshToken: "rt-ok" },
    { url: "https://auth.example.test", refreshToken: "" },
    { url: "https://auth.example.test", refreshToken: "   " },
  ]) {
    assert.throws(
      () => refreshToken(bad),
      (err: unknown) => err instanceof Error && !String(err).includes("rt-ok"),
      `expected synchronous throw for ${JSON.stringify(bad)}`,
    );
  }

  const readme = readFileSync(path.join(webRoot, "README.md"), "utf8");
  assert.match(readme, /refreshToken/, "sdk/web/README.md must document refreshToken");
  assert.match(readme, /onRefreshToken/, "sdk/web/README.md must show saving rotated refresh tokens");
  assert.match(readme, /tab|BroadcastChannel|storage/i, "sdk/web/README.md must explain keeping other tabs in sync");
  assert.match(readme, /XSS|localStorage|sessionStorage|browser/i, "sdk/web/README.md must explain what keeping a refresh token in the browser means");
});

test("stay-signed-in-browser: existing static and custom token functions stay unchanged", async () => {
  const seen: string[] = [];
  const staticTok = rand("static");
  const fnTok = rand("fn");

  const fb1 = new Flyerbase({ url: "https://api.example.test", token: staticTok, fetch: dataFetch(seen) });
  await fb1.doc("notes/n1").get();

  const fb2 = new Flyerbase({ url: "https://api.example.test", token: async () => fnTok, fetch: dataFetch(seen) });
  await fb2.doc("notes/n1").get();

  assert.deepEqual(seen, [`Bearer ${staticTok}`, `Bearer ${fnTok}`]);
});
