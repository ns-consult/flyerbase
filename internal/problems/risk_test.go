package problems

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// What a hand-in changes in a risky area stands out for whoever approves it.
func TestTouches(t *testing.T) {
	t.Parallel()
	deps := func(passed bool, detail string) []Gate {
		return []Gate{{Name: GateScope, Passed: true, Detail: "a remark"}, {Name: GateDependencies, Passed: passed, Detail: detail}}
	}
	var charts []string
	for i := range maxTouched + 2 {
		charts = append(charts, fmt.Sprintf("deploy/charts/env/%02d.yaml", i))
	}
	for name, c := range map[string]struct {
		changed []string
		gates   []Gate
		want    []Touch
		where   string // of the first one
	}{
		"nothing":                  {},
		"harmless":                 {changed: []string{"internal/query/match.go", "internal/author/book.go", "web/index.html"}, gates: deps(true, "")},
		"sign-in":                  {changed: []string{"internal/siteauth/a.go"}, want: []Touch{{Area: "auth", Words: "sign-in and secrets", Files: []string{"internal/siteauth/a.go"}}}, where: "internal/siteauth/a.go"},
		"a new one":                {changed: []string{"db/migrations/0007.up.sql"}, want: []Touch{{Area: "database", Words: "the database's structure", Files: []string{"db/migrations/0007.up.sql"}}}, where: "db/migrations/0007.up.sql"},
		"the checker":              {changed: []string{"deploy/checker/Dockerfile"}, want: []Touch{{Area: "checks", Words: "how changes are checked and released", Files: []string{"deploy/checker/Dockerfile"}}}, where: "deploy/checker/Dockerfile"},
		"only its tests and texts": {changed: []string{"examples/rules/README.md", "examples/rules/testdata/a.cedar", "internal/auth/token_test.go"}},
		"several": {changed: []string{"deploy/identity/auth.yaml", "deploy/z.yaml", "examples/rules/a.cedar", "go.mod", "hack/run.sh", "main.go"}, gates: deps(true, "go.mod drops a"), want: []Touch{
			{Area: "auth", Words: "sign-in and secrets", Files: []string{"deploy/identity/auth.yaml"}}, {Area: "rules", Words: "access rules", Files: []string{"examples/rules/a.cedar"}},
			{Area: "scripts", Words: "scripts that builds and the CI run", Files: []string{"hack/run.sh"}}, {Area: "deploy", Words: "deployment", Files: []string{"deploy/z.yaml"}},
			{Area: "dependencies", Words: "dependencies", Files: []string{"go.mod"}, What: "go.mod drops a"}}, where: "deploy/identity/auth.yaml"},
		"a dependency": {changed: []string{"go.mod", "go.sum", "web/package-lock.json", "web/package.json"}, gates: deps(true, "go.mod adds a v1"), want: []Touch{
			{Area: "dependencies", Words: "dependencies", Files: []string{"go.mod", "go.sum", "web/package-lock.json", "web/package.json"}, What: "go.mod adds a v1"}}, where: "go.mod, go.sum, web/package-lock.json and 1 more"},
		"a dependency that it may not add": {changed: []string{"go.mod"}, gates: deps(false, "go.mod adds a v1, which the task doesn't allow"),
			want: []Touch{{Area: "dependencies", Words: "dependencies", Files: []string{"go.mod"}}}, where: "go.mod"},
		"many files": {changed: charts, want: []Touch{{Area: "deploy", Words: "deployment", Files: charts[:maxTouched], More: 2}},
			where: "deploy/charts/env/00.yaml, deploy/charts/env/01.yaml, deploy/charts/env/02.yaml and 19 more"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := Verdict{Gates: c.gates}
			for _, p := range c.changed {
				v.Patch.Changed = append(v.Patch.Changed, Change{Path: p, Status: "M"})
			}
			got := v.Touches()
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("it touches\n%+v\nwant\n%+v", got, c.want)
			}
			if len(got) > 0 && got[0].Where() != c.where {
				t.Errorf("that is at %q, want %q", got[0].Where(), c.where)
			}
		})
	}
}

// Each area has a name of its own and words that people read, and every pattern can match.
func TestRiskAreas(t *testing.T) {
	t.Parallel()
	var names, words []string
	for _, a := range riskAreas {
		names, words = append(names, a.name), append(words, a.words)
		for _, p := range a.paths {
			if err := checkPattern(p); err != nil || !a.has(example(p)) {
				t.Errorf("%s: %q, %v, doesn't match %s", a.name, p, err, example(p))
			}
		}
	}
	docs, err := os.ReadFile("../../docs/problems.md")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		if row := fmt.Sprintf("\n| `%s` | %s |", name, words[i]); !strings.Contains(string(docs), row) {
			t.Errorf("docs/problems.md has no row that begins with %q", row)
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(names)))) != len(names) || len(slices.Compact(slices.Sorted(slices.Values(words)))) != len(words) {
		t.Errorf("two have the same name: %q, %q", names, words)
	}
}
