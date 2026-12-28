package problems

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNodeTestsIn(t *testing.T) {
	const src = `// test("in a comment", () => {});
import { describe, test } from "node:test";
/* test("in another", () => {}) */
const text = 'test("in a string", () => {})', re = /test\("in a regexp[/"]/g;
const tpl = ` + "`test(\"in a template\") ${ [1].map((x) => { return `${x}` }).join() } test(\"still\")`" + `;
const half = 4 / 2 / 1;

test("plain", () => { t.test("a subtest", () => {}); })
test('it\'s quoted', { skip: !process.env.X }, async () => {});
test.skip("skipped", () => {});
await test("awaited", async () => {});
test(` + "`a template`" + `, () => {});
test(` + "`with ${half}`" + `, () => {});
test("made " + "up", () => {});
for (const x of [1]) { test("in a loop", () => {}); }
describe("GET /v1", { concurrency: 1 }, () => {
  before(() => {});
  test("answers", () => { if (1) { test("no") } });
  describe("deep", function () { it("er", () => {}) });
});
describe("empty", () => {});
obj.test("a method", () => {});
`
	tests, rest := nodeTestsIn([]byte(src))
	var got []string
	for _, x := range tests {
		got = append(got, x.name)
	}
	want := []string{"plain", "it's quoted", "skipped", "awaited", "a template", "GET ∕v1", "GET ∕v1/answers", "GET ∕v1/deep", "GET ∕v1/deep/er", "empty"}
	if !slices.Equal(got, want) {
		t.Errorf("have %q\nwant %q", got, want)
	}
	if !strings.Contains(rest, "in a loop") || strings.Contains(rest, "answers") || strings.Contains(rest, "comment") {
		t.Errorf("the rest: %s", rest)
	}
}

// Layout and comments make no other test of one, and anything else does.
func TestNodeDeclarationsCompare(t *testing.T) {
	was := nodeDeclarations([]byte("test(\"a\", () => {\n  equal(1, 2); // why\n});\n"))
	for src, same := range map[string]bool{
		"test('a', () => { equal(1, 2,); })":   true,
		"test(\"a\", () => { equal(1, 3); });": false,
		"test(\"b\", () => { equal(1, 2); });": false,
	} {
		if got := nodeDeclarations([]byte(src))["a"] == was["a"]; got != same {
			t.Errorf("%s: same %v, want %v", src, got, same)
		}
	}
}

// The repository's own test files: every test with a fixed name at the start of a line.
func TestNodeTestsInThisRepository(t *testing.T) {
	files, _ := filepath.Glob("../../sdk/web*/test/*.test.ts")
	more, _ := filepath.Glob("../../migrate/firebase-bridge/test/*.test.ts")
	files = append(files, more...)
	if len(files) < 10 {
		t.Fatalf("only %q", files)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		for l := range strings.Lines(string(src)) {
			for _, start := range []string{`test("`, `  test("`, `describe("`} {
				if strings.HasPrefix(l, start) {
					want++
				}
			}
		}
		if tests, _ := nodeTestsIn(src); len(tests) != want {
			t.Errorf("%s: %d tests, want %d: %v", f, len(tests), want, tests)
		}
	}
}

func TestIsNodeName(t *testing.T) {
	for name, ok := range map[string]bool{
		"keeps documents": true, "suite/keeps documents": true, "GET ∕v1": true, "": false, " a": false, "a\nb": false, "a//b": false, "a/": false,
		"a\u200bb": false, strings.Repeat("x", 301): false,
	} {
		if isNodeName(name) != ok {
			t.Errorf("%q: want %v", name, ok)
		}
	}
}
