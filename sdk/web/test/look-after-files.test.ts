import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import { Flyerbase, FlyerbaseError, memoryCache } from "../src/index.js";

interface RecordedRequest {
  method: string;
  url: string;
  headers: Headers;
  body: Uint8Array;
}

type FakeHandler = (req: RecordedRequest, attempt: number) => Response | Promise<Response>;

function storageHarness(handler: FakeHandler) {
  const calls: RecordedRequest[] = [];
  const fetchFn: typeof globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
    const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
    const body =
      init?.body !== undefined && init?.body !== null
        ? new Uint8Array(await new Response(init.body).arrayBuffer())
        : new Uint8Array(0);
    const rec: RecordedRequest = { method, url, headers, body };
    calls.push(rec);
    return handler(rec, calls.length);
  };
  return { calls, fetch: fetchFn };
}

function randTag(prefix: string): string {
  return `${prefix}-${randomBytes(4).toString("hex")}`;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("look-after-files", () => {
  test("demo", async () => {
    const stored = new Map<string, { size: number; contentType: string }>();
    const { fetch } = storageHarness((req) => {
      const u = new URL(req.url);
      if (req.method === "PUT" && u.pathname === "/v1/buckets/uploads/objects/users/alice/cat.jpg") {
        const contentType = req.headers.get("content-type") ?? "";
        stored.set("users/alice/cat.jpg", { size: req.body.byteLength, contentType });
        return jsonResponse(
          { bucket: "uploads", name: "users/alice/cat.jpg", size: req.body.byteLength, contentType },
          201,
        );
      }
      if (req.method === "GET" && u.pathname === "/v1/buckets/uploads/objects/users/alice/cat.jpg" && u.searchParams.get("alt") === "url") {
        return jsonResponse({
          url: "https://storage.test/signed/users/alice/cat.jpg",
          expiresAt: "2026-12-28T20:15:00Z",
        });
      }
      if (req.method === "GET" && u.pathname === "/v1/buckets/uploads/objects") {
        const files = [...stored.entries()].map(([name, meta]) => ({ name, size: meta.size, contentType: meta.contentType }));
        return jsonResponse({ files, folders: ["users/alice/thumbs"] });
      }
      if (req.method === "DELETE" && u.pathname === "/v1/buckets/uploads/objects/users/alice/cat.jpg") {
        const prev = stored.get("users/alice/cat.jpg");
        stored.delete("users/alice/cat.jpg");
        return jsonResponse({
          bucket: "uploads",
          name: "users/alice/cat.jpg",
          size: prev?.size ?? 0,
          contentType: prev?.contentType ?? "",
        });
      }
      return jsonResponse({ error: "unexpected request" }, 404);
    });

    const db = new Flyerbase({ url: "https://api.test", token: "demo-tok", fetch });
    const obj = db.bucket("uploads").object("users/alice/cat.jpg");
    const file = new File([new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x00])], "cat.jpg", { type: "image/jpeg" });

    const up = await obj.upload(file);
    const link = await obj.url();
    const all = await db.bucket("uploads").listAll("users/alice");
    const del = await obj.delete();

    console.log(`upload: name=${up.name} size=${up.size} contentType=${up.contentType}`);
    console.log(`url: ${link.url} expiresAt=${link.expiresAt}`);
    console.log(`listAll: files=${all.files.length} folders=${all.folders.length}`);
    console.log(`delete: name=${del.name} size=${del.size} contentType=${del.contentType}`);

    assert.equal(up.name, "users/alice/cat.jpg");
    assert.equal(up.size, 5);
    assert.equal(up.contentType, "image/jpeg");
    assert.equal(link.url, "https://storage.test/signed/users/alice/cat.jpg");
    assert.equal(link.expiresAt, "2026-12-28T20:15:00Z");
    assert.equal(all.files.length, 1);
    assert.deepEqual(all.folders, ["users/alice/thumbs"]);
    assert.equal(del.name, "users/alice/cat.jpg");
    assert.equal(del.size, 5);
    assert.equal(del.contentType, "image/jpeg");
  });

  test("upload sends File, Blob, and bytes as-is with the right content type", async () => {
    const bucket = randTag("bkt");
    const { calls, fetch } = storageHarness((req) => {
      const u = new URL(req.url);
      const prefix = `/v1/buckets/${bucket}/objects/`;
      assert.ok(u.pathname.startsWith(prefix), `unexpected path ${u.pathname}`);
      const name = u.pathname.slice(prefix.length).split("/").map(decodeURIComponent).join("/");
      return jsonResponse(
        {
          bucket,
          name,
          size: req.body.byteLength,
          contentType: req.headers.get("content-type") ?? "",
          eventId: "ev-1",
          sequence: 1,
        },
        201,
      );
    });

    let tokNum = 0;
    const db = new Flyerbase({
      url: "https://api.test/",
      token: async () => `tok-${++tokNum}`,
      fetch,
    });

    // 1. File uses its own type and preserves arbitrary binary bytes.
    const bin1 = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x00, 0xff, 0x7f, 0x80, ...randomBytes(8)]);
    const f1 = new File([bin1], "pic.png", { type: "image/png" });
    const r1 = await db.bucket(bucket).object("users/alice/pic.png").upload(f1);
    assert.equal(calls[0].method, "PUT");
    assert.equal(calls[0].url, `https://api.test/v1/buckets/${bucket}/objects/users/alice/pic.png`);
    assert.equal(calls[0].headers.get("authorization"), "Bearer tok-1");
    assert.equal(calls[0].headers.get("content-type"), "image/png");
    assert.deepEqual(calls[0].body, bin1);
    assert.equal(r1.name, "users/alice/pic.png");
    assert.equal(r1.size, bin1.byteLength);
    assert.equal(r1.contentType, "image/png");

    // 2. Explicit contentType overrides File's own type.
    const r2 = await db.bucket(bucket).object("users/alice/pic.webp").upload(f1, { contentType: "image/webp" });
    assert.equal(calls[1].headers.get("authorization"), "Bearer tok-2");
    assert.equal(calls[1].headers.get("content-type"), "image/webp");
    assert.deepEqual(calls[1].body, bin1);
    assert.equal(r2.contentType, "image/webp");

    // 3. Blob with type uses its type; Blob without type defaults to application/octet-stream.
    const bin3 = randomBytes(12);
    const bTyped = new Blob([bin3], { type: "text/plain" });
    const r3 = await db.bucket(bucket).object("notes/a.txt").upload(bTyped);
    assert.equal(calls[2].headers.get("content-type"), "text/plain");
    assert.deepEqual(calls[2].body, new Uint8Array(bin3));
    assert.equal(r3.contentType, "text/plain");

    const bUntyped = new Blob([bin3]);
    const r4 = await db.bucket(bucket).object("notes/raw.bin").upload(bUntyped);
    assert.equal(calls[3].headers.get("content-type"), "application/octet-stream");
    assert.deepEqual(calls[3].body, new Uint8Array(bin3));
    assert.equal(r4.contentType, "application/octet-stream");

    // 4. Uint8Array subarray (non-zero byteOffset) sends only its slice and defaults to application/octet-stream.
    const backing = new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8]);
    const slice = backing.subarray(2, 6);
    const r5 = await db.bucket(bucket).object("bin/slice.dat").upload(slice);
    assert.equal(calls[4].headers.get("content-type"), "application/octet-stream");
    assert.deepEqual(calls[4].body, new Uint8Array([3, 4, 5, 6]));
    assert.equal(r5.size, 4);

    // 5. Uint8Array with explicit contentType and ArrayBuffer without type.
    const r6 = await db.bucket(bucket).object("bin/doc.pdf").upload(slice, { contentType: "application/pdf" });
    assert.equal(calls[5].headers.get("content-type"), "application/pdf");
    assert.equal(r6.contentType, "application/pdf");

    const ab = new Uint8Array([9, 8, 7]).buffer;
    const r7 = await db.bucket(bucket).object("bin/buf.dat").upload(ab);
    assert.equal(calls[6].headers.get("content-type"), "application/octet-stream");
    assert.deepEqual(calls[6].body, new Uint8Array([9, 8, 7]));
    assert.equal(r7.size, 3);

    // 6. Zero-byte upload succeeds with size 0 and application/octet-stream.
    const r8 = await db.bucket(bucket).object("bin/empty").upload(new Uint8Array(0));
    assert.equal(calls[7].headers.get("content-type"), "application/octet-stream");
    assert.equal(calls[7].body.byteLength, 0);
    assert.equal(r8.size, 0);

    // 7. Anonymous client (no token) sends no Authorization header.
    const anon = new Flyerbase({ url: "https://api.test", fetch });
    await anon.bucket(bucket).object("public/hi.txt").upload(new Uint8Array([65, 66]));
    assert.equal(calls[8].headers.get("authorization"), null);

    // Explicit metadata wins for a typed Blob as well as a File.
    const typed = await db.bucket(bucket).object("notes/typed").upload(bTyped, { contentType: "text/markdown" });
    assert.equal(calls[9].headers.get("content-type"), "text/markdown");
    assert.deepEqual(calls[9].body, new Uint8Array(bin3));
    assert.equal(typed.contentType, "text/markdown");

    // Check both ends of a nonzero-offset view spanning several buffers.
    const large = new Uint8Array(randomBytes(131072 + randomBytes(1)[0])).subarray(9, -13);
    const expected = large.slice();
    const result = await db.bucket(bucket).object("bin/large").upload(large);
    assert.equal(result.size, expected.byteLength);
    assert.deepEqual(calls[10].body, expected);
  });

  test("url and delete call the Storage API and return the answer", async () => {
    const bucket = randTag("bkt");
    const name = `users/${randTag("u")}/photo.jpg`;
    const wantUrl = `https://signed.test/${randTag("sig")}?token=abc`;
    const wantExp = "2026-12-28T21:30:00Z";
    const wantSize = 100 + (randomBytes(1)[0] % 500);

    const { calls, fetch } = storageHarness((req) => {
      if (req.method === "GET") {
        return jsonResponse({ url: wantUrl, expiresAt: wantExp });
      }
      if (req.method === "DELETE") {
        return jsonResponse({ bucket, name, size: wantSize, contentType: "image/jpeg", eventId: "ev-del", sequence: 9 });
      }
      return jsonResponse({ error: "unexpected" }, 500);
    });

    const db = new Flyerbase({ url: "https://api.test", token: "static-tok", fetch });
    const obj = db.bucket(bucket).object(name);

    const signed = await obj.url();
    assert.equal(calls[0].method, "GET");
    assert.equal(calls[0].url, `https://api.test/v1/buckets/${bucket}/objects/${name}?alt=url`);
    assert.equal(calls[0].headers.get("authorization"), "Bearer static-tok");
    assert.equal(calls[0].body.byteLength, 0);
    assert.equal(signed.url, wantUrl);
    assert.equal(signed.expiresAt, wantExp);

    const deleted = await obj.delete();
    assert.equal(calls[1].method, "DELETE");
    assert.equal(calls[1].url, `https://api.test/v1/buckets/${bucket}/objects/${name}`);
    assert.equal(calls[1].headers.get("authorization"), "Bearer static-tok");
    assert.equal(deleted.name, name);
    assert.equal(deleted.size, wantSize);
    assert.equal(deleted.contentType, "image/jpeg");
  });

  test("list returns one page and resumes with pageSize and pageToken", async () => {
    const bucket = randTag("bkt");
    const folder = `users/${randTag("alice")}`;
    const tok1 = randTag("pt") + "+/&=?%";
    const pageSize = 3 + randomBytes(1)[0] % 30;
    const { calls, fetch } = storageHarness((req) => {
      const u = new URL(req.url);
      assert.equal(req.method, "GET");
      assert.equal(u.pathname, `/v1/buckets/${bucket}/objects`);
      const pt = u.searchParams.get("pageToken");
      const fld = u.searchParams.get("folder") ?? "";
      if (fld === "") {
        return jsonResponse({ files: [], folders: ["users"] });
      }
      if (!pt) {
        return jsonResponse({
          files: [{ name: `${folder}/a.jpg`, size: 10, contentType: "image/jpeg" }],
          folders: [`${folder}/sub`],
          nextPageToken: tok1,
        });
      }
      assert.equal(pt, tok1);
      return jsonResponse({
        files: [{ name: `${folder}/b.png`, size: 20, contentType: "image/png" }],
        folders: [],
      });
    });

    const db = new Flyerbase({ url: "https://api.test", token: "list-tok", fetch });
    const b = db.bucket(bucket);

    const p1 = await b.list(folder, { pageSize });
    const u1 = new URL(calls[0].url);
    assert.equal(u1.searchParams.get("folder"), folder);
    assert.equal(u1.searchParams.get("pageSize"), String(pageSize));
    assert.equal(u1.searchParams.get("pageToken"), null);
    assert.equal(calls[0].headers.get("authorization"), "Bearer list-tok");
    assert.deepEqual(p1.files, [{ name: `${folder}/a.jpg`, size: 10, contentType: "image/jpeg" }]);
    assert.deepEqual(p1.folders, [`${folder}/sub`]);
    assert.equal(p1.nextPageToken, tok1);

    const p2 = await b.list(folder, { pageSize, pageToken: p1.nextPageToken });
    const u2 = new URL(calls[1].url);
    assert.equal(u2.searchParams.get("folder"), folder);
    assert.equal(u2.searchParams.get("pageSize"), String(pageSize));
    assert.equal(u2.searchParams.get("pageToken"), tok1);
    assert.deepEqual(p2.files, [{ name: `${folder}/b.png`, size: 20, contentType: "image/png" }]);
    assert.deepEqual(p2.folders, []);
    assert.ok(!p2.nextPageToken);

    // Calling list with no options and for root folder works without sending pageSize or pageToken.
    const root = await b.list("");
    const u3 = new URL(calls[2].url);
    assert.equal(u3.searchParams.get("folder") ?? "", "");
    assert.equal(u3.searchParams.get("pageSize"), null);
    assert.equal(u3.searchParams.get("pageToken"), null);
    assert.deepEqual(root.files, []);
    assert.deepEqual(root.folders, ["users"]);
  });

  test("listAll follows short and empty intermediate pages until nextPageToken ends", async () => {
    const bucket = randTag("bkt");
    const folder = `team/${randTag("dir")}`;
    const pages = [
      {
        files: [{ name: `${folder}/1.txt`, size: 1, contentType: "text/plain" }],
        folders: [`${folder}/f1`],
        nextPageToken: "tok-1",
      },
      {
        files: [],
        folders: [],
        nextPageToken: "tok-2",
      },
      {
        files: [],
        folders: [`${folder}/f2`, `${folder}/f3`],
        nextPageToken: "tok-3",
      },
      {
        files: [
          { name: `${folder}/2.txt`, size: 2, contentType: "text/plain" },
          { name: `${folder}/3.txt`, size: 3, contentType: "text/plain" },
        ],
        folders: [],
      },
    ];
    // Leave the final page intact, inserting several more empty pages before it.
    const extra = 1 + randomBytes(1)[0] % 5;
    for (let i = 0; i < extra; i++) {
      pages.splice(pages.length - 1, 0, { files: [], folders: [], nextPageToken: randTag("page") });
    }
    const seenTokens: (string | null)[] = [];
    const { calls, fetch } = storageHarness((req, attempt) => {
      const u = new URL(req.url);
      assert.equal(u.pathname, `/v1/buckets/${bucket}/objects`);
      assert.equal(u.searchParams.get("folder"), folder);
      seenTokens.push(u.searchParams.get("pageToken"));
      return jsonResponse(pages[attempt - 1]);
    });

    const db = new Flyerbase({ url: "https://api.test", token: "tok", fetch });
    const all = await db.bucket(bucket).listAll(folder);

    assert.equal(calls.length, pages.length);
    assert.deepEqual(seenTokens, [null, ...pages.slice(0, -1).map((page) => page.nextPageToken)]);
    assert.deepEqual(all.files, [
      { name: `${folder}/1.txt`, size: 1, contentType: "text/plain" },
      { name: `${folder}/2.txt`, size: 2, contentType: "text/plain" },
      { name: `${folder}/3.txt`, size: 3, contentType: "text/plain" },
    ]);
    assert.deepEqual(all.folders, [`${folder}/f1`, `${folder}/f2`, `${folder}/f3`]);
  });

  test("listAll rejects when any page fails instead of returning a partial list", async () => {
    const bucket = randTag("bkt");

    // Case A: page 2 fails with HTTP 403.
    const h1 = storageHarness((_req, attempt) => {
      if (attempt === 1) {
        return jsonResponse({
          files: [{ name: "a/1.txt", size: 1, contentType: "text/plain" }],
          folders: [],
          nextPageToken: "page-2",
        });
      }
      return jsonResponse({ error: "forbidden on page 2" }, 403);
    });
    const db1 = new Flyerbase({ url: "https://api.test", token: "tok", fetch: h1.fetch });
    await assert.rejects(
      () => db1.bucket(bucket).listAll("a"),
      (err: unknown) => err instanceof FlyerbaseError && err.status === 403,
    );
    assert.equal(h1.calls.length, 2);

    // Case B: page 2 fails with a network error (never retried, never returns page 1).
    const h2 = storageHarness((_req, attempt) => {
      if (attempt === 1) {
        return jsonResponse({
          files: [{ name: "a/1.txt", size: 1, contentType: "text/plain" }],
          folders: [],
          nextPageToken: "page-2",
        });
      }
      throw new TypeError("fetch failed");
    });
    const db2 = new Flyerbase({ url: "https://api.test", token: "tok", fetch: h2.fetch });
    await assert.rejects(() => db2.bucket(bucket).listAll("a"), TypeError);
    assert.equal(h2.calls.length, 2);
  });

  test("special characters in bucket, object, and folder names are encoded while slashes part folders", async () => {
    const bucket = "my uploads %ä";
    const objName = " users/ä ö/100% done?v1.txt ";
    const folderName = "users/ä ö/100%?a=1&b=2";
    const prefix = "/gateway/" + randTag("v");
    const wantListPath = prefix + "/v1/buckets/" + encodeURIComponent(bucket) + "/objects";
    const wantObjectPath = wantListPath + "/" + objName.split("/").map(encodeURIComponent).join("/");

    const { calls, fetch } = storageHarness((req) => {
      const u = new URL(req.url);
      if (req.method === "PUT") {
        return jsonResponse({ bucket, name: objName, size: req.body.byteLength, contentType: "text/plain" }, 201);
      }
      if (req.method === "GET" && u.searchParams.get("alt") === "url") {
        return jsonResponse({ url: "https://signed.test/ok", expiresAt: "2026-12-28T20:00:00Z" });
      }
      if (req.method === "DELETE") {
        return jsonResponse({ bucket, name: objName, size: 3, contentType: "text/plain" });
      }
      return jsonResponse({ files: [], folders: [] });
    });

    const db = new Flyerbase({ url: "https://api.test" + prefix + "/", token: "tok", fetch });
    const obj = db.bucket(bucket).object(objName);

    await obj.upload(new Uint8Array([1, 2, 3]), { contentType: "text/plain" });
    await obj.url();
    await obj.delete();
    await db.bucket(bucket).list(folderName);
    await db.bucket(bucket).listAll(folderName);

    // Check raw pathname so '?' and '%' are truly percent-encoded and '/' is preserved between segments.
    const uPut = new URL(calls[0].url);
    assert.equal(uPut.pathname, wantObjectPath);
    assert.equal(uPut.search, "");

    const uGet = new URL(calls[1].url);
    assert.equal(uGet.pathname, wantObjectPath);
    assert.equal(uGet.searchParams.get("alt"), "url");
    assert.equal([...uGet.searchParams.keys()].length, 1);

    const uDel = new URL(calls[2].url);
    assert.equal(uDel.pathname, wantObjectPath);
    assert.equal(uDel.search, "");

    for (const c of [calls[3], calls[4]]) {
      const u = new URL(c.url);
      assert.equal(u.pathname, wantListPath);
      assert.equal(u.searchParams.get("folder"), folderName);
    }
  });

  test("empty bucket or object name fails before sending any request", async () => {
    const { calls, fetch } = storageHarness(() => jsonResponse({ error: "should not be called" }, 500));
    const db = new Flyerbase({ url: "https://api.test", token: "tok", fetch });

    await assert.rejects(async () => {
      await db.bucket("").object("a.txt").upload(new Uint8Array([1]));
    });
    await assert.rejects(async () => {
      await db.bucket("").object("a.txt").url();
    });
    await assert.rejects(async () => {
      await db.bucket("").object("a.txt").delete();
    });
    await assert.rejects(async () => {
      await db.bucket("").list("users");
    });
    await assert.rejects(async () => {
      await db.bucket("").listAll("users");
    });

    for (const badName of ["", "/", "///"]) {
      await assert.rejects(async () => {
        await db.bucket("uploads").object(badName).upload(new Uint8Array([1]));
      });
      await assert.rejects(async () => {
        await db.bucket("uploads").object(badName).url();
      });
      await assert.rejects(async () => {
        await db.bucket("uploads").object(badName).delete();
      });
    }

    assert.equal(calls.length, 0, "empty bucket or object names must not send any HTTP request");
  });

  test("HTTP errors become FlyerbaseError with status for both JSON and non-JSON responses", async () => {
    const cases: { status: number; body: string; contentType?: string; wantMsg?: string }[] = [
      { status: 401, body: JSON.stringify({ error: "invalid token" }), contentType: "application/json", wantMsg: "invalid token" },
      { status: 403, body: JSON.stringify({ error: "permission denied" }), contentType: "application/json", wantMsg: "permission denied" },
      { status: 404, body: JSON.stringify({ error: "object not found" }), contentType: "application/json", wantMsg: "object not found" },
      { status: 413, body: JSON.stringify({ error: "file too large" }), contentType: "application/json", wantMsg: "file too large" },
      { status: 413, body: "413 Request Entity Too Large", contentType: "text/plain" },
      { status: 502, body: "<html><body>502 Bad Gateway</body></html>", contentType: "text/html" },
      { status: 403, body: "" },
    ];

    for (const tc of cases) {
      const { fetch } = storageHarness(() =>
        new Response(tc.body, {
          status: tc.status,
          statusText: `Status ${tc.status}`,
          headers: tc.contentType ? { "Content-Type": tc.contentType } : undefined,
        }),
      );
      const db = new Flyerbase({ url: "https://api.test", token: "tok", fetch });
      const checkErr = (err: unknown) => {
        assert.ok(err instanceof FlyerbaseError, `expected FlyerbaseError for status ${tc.status}, got ${String(err)}`);
        assert.equal(err.status, tc.status);
        if (tc.wantMsg) assert.ok(err.message.includes(tc.wantMsg), `message ${err.message} did not include ${tc.wantMsg}`);
        else assert.ok(err.message.length > 0);
        return true;
      };

      await assert.rejects(() => db.bucket("uploads").object("a.bin").upload(new Uint8Array([1])), checkErr);
      await assert.rejects(() => db.bucket("uploads").object("a.bin").url(), checkErr);
      await assert.rejects(() => db.bucket("uploads").object("a.bin").delete(), checkErr);
      await assert.rejects(() => db.bucket("uploads").list("users"), checkErr);
    }
  });

  test("files are never cached offline and failed calls are never retried", async () => {
    const cache = memoryCache();
    let mode: "ok" | "offline" | "503" | "504" = "ok";

    const { calls, fetch } = storageHarness((req) => {
      if (mode === "offline") throw new TypeError("fetch failed");
      if (mode === "503") return jsonResponse({ error: "unavailable" }, 503);
      if (mode === "504") return jsonResponse({ error: "timeout", outcome: "unknown" }, 504);
      if (req.method === "PUT") return jsonResponse({ name: "a.txt", size: 1, contentType: "text/plain" }, 201);
      if (req.method === "GET" && new URL(req.url).searchParams.get("alt") === "url") {
        return jsonResponse({ url: "https://signed.test/a", expiresAt: "2026-12-28T20:00:00Z" });
      }
      return jsonResponse({ files: [{ name: "a.txt", size: 1, contentType: "text/plain" }], folders: [] });
    });

    const db = new Flyerbase({ url: "https://api.test", token: "tok", fetch, cache, offlineWrites: true });
    const obj = db.bucket("uploads").object("a.txt");

    // Warm with successful calls first so we can verify nothing is served from cache offline.
    await obj.upload(new Uint8Array([1]), { contentType: "text/plain" });
    await obj.url();
    await db.bucket("uploads").listAll("");

    mode = "offline";
    for (const op of [
      () => obj.upload(new Uint8Array([2]), { contentType: "text/plain" }),
      () => obj.delete(),
      () => obj.url(),
      () => db.bucket("uploads").list(""),
      () => db.bucket("uploads").listAll(""),
    ]) {
      const before = calls.length;
      await assert.rejects(op, TypeError);
      assert.equal(calls.length - before, 1, "failed storage call must not be retried");
    }
    assert.deepEqual(await cache.pending(), [], "storage writes must never be queued for offline replay");

    for (const statusMode of ["503", "504"] as const) {
      mode = statusMode;
      const wantStatus = Number(statusMode);
      for (const op of [
        () => obj.upload(new Uint8Array([2])),
        () => obj.delete(),
        () => obj.url(),
        () => db.bucket("uploads").list(""),
      ]) {
        const before = calls.length;
        await assert.rejects(op, (err: unknown) => err instanceof FlyerbaseError && err.status === wantStatus);
        assert.equal(calls.length - before, 1, `HTTP ${wantStatus} must not be retried`);
      }
    }
  });

  test("README documents browser file storage with an example", () => {
    const p1 = new URL("../README.md", import.meta.url);
    const p2 = new URL("../../README.md", import.meta.url);
    const readme = readFileSync(existsSync(p1) ? p1 : p2, "utf8");
    assert.match(readme, /\.bucket\(/, "README should show bucket(...)");
    assert.match(readme, /\.object\(/, "README should show object(...)");
    assert.match(readme, /\.upload\(/, "README should show upload(...)");
    assert.match(readme, /\.url\(|\.listAll\(|\.list\(|\.delete\(/, "README should show url/list/delete");
  });
});
