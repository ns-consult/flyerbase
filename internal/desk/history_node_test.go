package desk

import (
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// The history of a task's tests has the code of each test in TypeScript, by its suite and name.
func TestTestsOfNode(t *testing.T) {
	const body = `apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata: {name: slug}
spec:
  problem: p1
  brief:
    objective: A title becomes part of an address.
    doneWhen: [{id: words, text: Dashes join its words.}]
  allowedPaths: ["web/src/**"]
  tests:
    runner: node
    files:
    - path: web/test/slug.test.ts
      source: testdata/slug.test.ts
      sha256: "0000000000000000000000000000000000000000000000000000000000000000"
    mustPass:
    - package: ./web
      tests: [slug/joins words, alone]
`
	const code = `import { describe, test } from "node:test";
describe("slug", () => {
  test("joins words", () => { one(); });
});
test("alone", () => { two(); });
`
	got, err := testsOf(dataapi.Doc{Data: map[string]any{"body": body, "files": map[string]any{"testdata/slug.test.ts": code}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, has := range map[string]string{"./web slug/joins words": "one", "./web alone": "two"} {
		if !strings.Contains(got.tests[name], has) || strings.Contains(got.tests[name], "import") {
			t.Errorf("%s: %q", name, got.tests[name])
		}
	}
}
