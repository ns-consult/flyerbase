import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { compare, formatFieldPath, matches, parseFieldPath, type QueryShape } from "../src/match.js";
import { fieldPath } from "../src/index.js";

// The same table internal/query/match_cases_test.go runs against the server's Match and Compare.
const cases = JSON.parse(
  readFileSync(new URL("../../../../internal/query/testdata/match_cases.json", import.meta.url), "utf8"),
) as {
  fieldPaths: { in: string; segs?: string[]; canonical?: string; error?: boolean }[];
  match: (Omit<QueryShape, "collection"> & { data: Record<string, unknown>; want: boolean })[];
  compare: (Omit<QueryShape, "collection"> & {
    a: [string, Record<string, unknown>];
    b: [string, Record<string, unknown>];
    want: number | null;
  })[];
};

test("client-side matching agrees with the server's case table", () => {
  cases.match.forEach((c, i) => assert.equal(matches({ collection: "c", ...c }, c.data), c.want, `match ${i}`));
});

test("client-side ordering agrees with the server's case table", () => {
  cases.compare.forEach((c, i) =>
    assert.equal(compare({ collection: "c", ...c }, c.a[0], c.a[1], c.b[0], c.b[1]) ?? null, c.want, `compare ${i}`),
  );
});

test("field paths parse as the server parses them", () => {
  for (const c of cases.fieldPaths) {
    if (c.error) {
      assert.throws(() => parseFieldPath(c.in), Error, c.in);
      continue;
    }
    const segs = parseFieldPath(c.in);
    assert.deepEqual(segs, c.segs, c.in);
    assert.equal(formatFieldPath(segs), c.canonical, c.in);
  }
  assert.equal(fieldPath("address", "zip code"), "address.`zip code`");
});
