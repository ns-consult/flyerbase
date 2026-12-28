import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { Flyerbase } from "../src/index.js";

// What a browser's fetch really sends: the WHATWG URL parser drops "." and
// ".." path segments (also as %2e), so the request can name another file.
function sentPath(raw: string): string {
  return new URL(raw).pathname;
}

function harness() {
  const sent: { method: string; path: string; search: string }[] = [];
  const fetchFn: typeof globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
    const u = new URL(raw);
    const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
    sent.push({ method, path: u.pathname, search: u.search });
    const body =
      u.searchParams.get("alt") === "url"
        ? { url: "https://files.test/signed", expiresAt: new Date(Date.now() + 60_000).toISOString() }
        : u.pathname.endsWith("/objects")
          ? { files: [], folders: [] }
          : { name: "x", bucket: "b", size: 1, contentType: "application/octet-stream" };
    return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
  };
  return { sent, fetch: fetchFn };
}

const PREFIX = "/proxy";

// Splits a sent path into the bucket and object name that a server sees.
function target(path: string): { bucket: string; object?: string } | undefined {
  if (!path.startsWith(PREFIX + "/v1/buckets/")) {
    return undefined;
  }
  const segs = path.slice((PREFIX + "/v1/buckets/").length).split("/");
  if (segs.length < 2 || segs[1] !== "objects") {
    return undefined;
  }
  const bucket = decodeURIComponent(segs[0]);
  if (segs.length === 2) {
    return { bucket };
  }
  return { bucket, object: segs.slice(2).map(decodeURIComponent).join("/") };
}

async function settle(p: () => Promise<unknown>): Promise<boolean> {
  try {
    await p();
    return true;
  } catch {
    return false;
  }
}

describe("look-after-files-dot-names", () => {
  test("dot segments in object and bucket names never reach another file", async () => {
    const { sent, fetch } = harness();
    const db = new Flyerbase({ url: "https://api.test" + PREFIX, token: "tok", fetch });

    const cases: { bucket: string; object: string }[] = [];
    for (const object of ["zzz/../w/keep", "..", ".", "../keep", "./keep", "a/./keep", "a/..", "a/b/../../keep", "w/keep/."]) {
      cases.push({ bucket: "uploads", object });
    }
    for (const bucket of ["..", "."]) {
      cases.push({ bucket, object: "w/keep" });
    }

    for (const c of cases) {
      const ops: [string, () => Promise<unknown>][] = [
        ["upload", () => db.bucket(c.bucket).object(c.object).upload(new Uint8Array([1]))],
        ["url", () => db.bucket(c.bucket).object(c.object).url()],
        ["delete", () => db.bucket(c.bucket).object(c.object).delete()],
      ];
      for (const [op, run] of ops) {
        const before = sent.length;
        await settle(run);
        for (const req of sent.slice(before)) {
          const t = target(req.path);
          assert.ok(
            t !== undefined && t.bucket === c.bucket && t.object === c.object,
            `${op} of bucket ${JSON.stringify(c.bucket)} object ${JSON.stringify(c.object)} sent ${req.method} ${req.path}, ` +
              `which names ${t ? `bucket ${JSON.stringify(t.bucket)} object ${JSON.stringify(t.object)}` : "no object of that bucket"}`,
          );
        }
      }
    }

    for (const bucket of ["..", "."]) {
      for (const [op, run] of [
        ["list", () => db.bucket(bucket).list("w")],
        ["listAll", () => db.bucket(bucket).listAll("w")],
      ] as [string, () => Promise<unknown>][]) {
        const before = sent.length;
        await settle(run);
        for (const req of sent.slice(before)) {
          const t = target(req.path);
          assert.ok(
            t !== undefined && t.bucket === bucket && t.object === undefined,
            `${op} of bucket ${JSON.stringify(bucket)} sent ${req.method} ${req.path}, which lists another bucket`,
          );
        }
      }
    }
  });

  test("ordinary names with dots still work", async () => {
    const { sent, fetch } = harness();
    const db = new Flyerbase({ url: "https://api.test" + PREFIX, token: "tok", fetch });

    for (const object of ["a..b", ".env", "...", "dir/.hidden", "x/.../y", "notes.v2..txt", "..a", "a.."]) {
      for (const [op, run] of [
        ["upload", () => db.bucket("uploads").object(object).upload(new Uint8Array([1]))],
        ["url", () => db.bucket("uploads").object(object).url()],
        ["delete", () => db.bucket("uploads").object(object).delete()],
      ] as [string, () => Promise<unknown>][]) {
        const before = sent.length;
        assert.ok(await settle(run), `${op} of ${JSON.stringify(object)} failed`);
        assert.equal(sent.length - before, 1, `${op} of ${JSON.stringify(object)} sent ${sent.length - before} requests`);
        const t = target(sentPath("https://api.test" + sent[before].path));
        assert.deepEqual(t, { bucket: "uploads", object }, `${op} of ${JSON.stringify(object)} sent ${sent[before].path}`);
      }
    }

    for (const bucket of ["my.bucket", "a..b"]) {
      const before = sent.length;
      assert.ok(await settle(() => db.bucket(bucket).list("w")), `list of bucket ${JSON.stringify(bucket)} failed`);
      assert.equal(sent.length - before, 1);
      assert.deepEqual(target(sent[before].path), { bucket });
    }
  });
});
