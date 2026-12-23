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
  match: MatchCase[];
  /** NaN and the infinities, spelled as Flyerbase stores them. */
  matchDoubles: MatchCase[];
  compareDoubles: CompareCase[];
  compare: CompareCase[];
  /** Strings alike past what orders them in Flyerbase; Firestore keeps 1500 bytes. */
  compareLong: CompareCase[];
};
type MatchCase = Omit<QueryShape, "collection"> & {
    path?: string;
    data: Record<string, unknown>;
    types?: Record<string, string>;
    want: boolean;
  };
type CompareCase = Omit<QueryShape, "collection"> & {
    a: [string, Record<string, unknown>, Record<string, string>?];
    b: [string, Record<string, unknown>, Record<string, string>?];
    want: number | null;
  };

test("client-side matching agrees with the server's case table", () => {
  [...cases.match, ...cases.matchDoubles].forEach((c, i) =>
    assert.equal(matches({ collection: "c", ...c }, c.path ?? "c/doc", c.data, c.types), c.want, `match ${i}`),
  );
});

test("client-side ordering agrees with the server's case table", () => {
  [...cases.compare, ...cases.compareLong, ...cases.compareDoubles].forEach((c, i) =>
    assert.equal(compare({ collection: "c", ...c }, c.a[0], c.a[1], c.b[0], c.b[1], c.a[2], c.b[2]) ?? null, c.want, `compare ${i}`),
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

test("or, and and documentId build the Data API's filters", async () => {
  const { or, and, filter, documentId } = await import("../src/index.js");
  assert.deepEqual(or(filter("a", "==", 1), and(filter(documentId(), "in", ["x"]))), {
    or: [{ field: "a", op: "==", value: 1 }, { and: [{ field: "__name__", op: "in", value: ["x"] }] }],
  });
});
