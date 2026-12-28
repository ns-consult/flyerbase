package firestore

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const madeIDsHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

// madeIDsImport imports a rules file with these lines under /databases/{database}/documents, the first of which is
// line 4, and loads what comes out.
func madeIDsImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := madeIDsHead + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("%v, with the rules\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("the imported rules don't load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	if res.Manifest, err = LoadManifest(dir); err != nil {
		t.Fatal(err)
	}
	return res, rules.New(rs)
}

// madeIDsMay asks if alice may do that with a document that has these fields before and after.
func madeIDsMay(t *testing.T, res *Result, eng *rules.Engine, action, path string, old, next map[string]any) bool {
	t.Helper()
	r, rctx, err := res.Manifest.Request(Op{Path: path, Old: old, Next: next, UID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{Subject: user("alice", map[string]any{}), Action: action, Resource: r, Context: rctx})
	if err != nil {
		t.Fatalf("%s of %s: %v", action, path, err)
	}
	return d.Allow
}

// Up to eight parts are joined, and every other way is reported with its line, counts as false and leaves the other
// rules alone.
func TestMadeIDsReports(t *testing.T) {
	doc := map[string]any{"code": "news", "key": "alice-news", "n": 7, "l": []any{"a"}}
	many := func(n int) string {
		return "request.auth.uid + '-' + request.resource.data.code" + strings.Repeat(" + 'x'", n-3)
	}
	const good = "request.auth.uid + '-' + request.resource.data.code"
	conds := []string{ // each is about items whose id is what would be joined
		"id == " + many(9),
		"id != 'y' + " + many(8),
		"id == (" + many(5) + ") + ('x' + 'x' + 'x' + 'x')",
		"request.resource.data.key == " + good,
		"request.resource.data.key != 'x' + " + good,
		"request.auth.uid == 'ali' + 'ce' + id",
		"request.auth.uid != 'x' + id",
		"'alice-news' == " + good,
		good + " != 'x'",
		good + " == " + good,
		"id + '-' == id + '-'",
		"id + '-' != request.auth.uid + 'x'",
		"id in ['a', " + good + "]",
		"(" + good + ") in ['alice-news']",
		"!((" + good + ") in ['x'])",
		"(" + good + ").size() == 10",
		"(" + good + ").matches('alice.*')",
		"(" + good + ") is string",
		good + " > 'a'",
		"id <= " + good,
		"id == request.auth.uid + '-' + string(request.resource.data.n)",
		"id != request.auth.uid + '-' + request.resource.data.code.lower()",
		"id != request.auth.uid + '-' + request.resource.data.get('code', 'x')",
		"id != request.auth.uid + '-' + request.resource.data.l[0]",
		"id != request.auth.uid + request.method",
		"id != request.auth.uid + '-' + 7",
		"id != 7 + '-' + request.auth.uid",
		"id != request.auth.uid + null",
		"id != request.auth.uid + true",
		"id != request.auth.uid + ['a']",
		"id != request.auth.uid + request.resource.data",
		"id != request.auth.uid + get(/databases/$(database)/documents/items/$(id)).data.code",
		"exists(/databases/$(database)/documents/items/$(" + good + "))",
		"!exists(/databases/$(database)/documents/items/$('x' + id))",
		"[" + good + "] == ['alice-news']",
	}
	lines, at := []string{}, map[string]int{}
	for i, cond := range conds {
		lines = append(lines, strings.Repeat("\n", rand.IntN(3))+fmt.Sprintf("match /c%d/{id} {", i))
		line := 4 + strings.Count(strings.Join(lines, "\n"), "\n") + 1
		at[cond] = line
		lines = append(lines, "  allow create: if "+cond+";",
			fmt.Sprintf("}\nmatch /or%d/{id} {\n  allow create: if request.resource.data.code == 'yes' ||\n    %s;\n}\nmatch /not%d/{id} {\n  allow create: if !(%s);\n}", i, cond, i, cond))
	}
	lines = append(lines, "match /good/{id} { allow create: if id == "+good+"; }",
		"match /eight/{id} { allow create: if id == "+many(8)+"; }",
		"match /groups/{id} { allow create: if id == (("+many(4)+") + ('x' + ('x' + 'x'))) + 'x'; }",
		"match /numbers/{id} { allow create: if request.resource.data.n == 3 + 4; }",
		"match /plain/{id} { allow create: if id == request.resource.data.code; }")
	res, eng := madeIDsImport(t, lines...)
	reported := map[int]bool{}
	for _, is := range res.Report.Issues {
		if is.Severity == SevUntranslated && is.Msg != "" {
			reported[is.Line] = true
		} else {
			t.Errorf("an issue that isn't about what wasn't translated: %+v", is)
		}
	}
	ids := []string{"alice-news", "alice-newsxxxxxx", "alice-7", "other"}
	for i, cond := range conds {
		for what, line := range map[string]int{"": at[cond], "after a ||": at[cond] + 4, "after a !": at[cond] + 7} {
			if !reported[line] {
				t.Errorf("if %s %s: nothing is reported for line %d", cond, what, line)
			}
			delete(reported, line)
		}
		for _, c := range []string{"c", "or", "not"} {
			for _, id := range ids {
				if madeIDsMay(t, res, eng, "create", fmt.Sprintf("%s%d/%s", c, i, id), nil, doc) {
					t.Errorf("if %s (%s%d): %s is allowed, though the rule wasn't translated", cond, c, i, id)
				}
			}
		}
		if !madeIDsMay(t, res, eng, "create", fmt.Sprintf("or%d/other", i), nil, map[string]any{"code": "yes"}) {
			t.Errorf("request.resource.data.code == 'yes' || %s: the first half doesn't count", cond)
		}
	}
	if len(reported) > 0 {
		t.Errorf("other lines are reported too: %v", reported)
	}
	r := res.Report
	if n := len(conds); r.Allows != 3*n+5 || r.Translated != 5 || r.Partial != n || r.Dropped != 2*n {
		t.Errorf("the report counts %d rules, %d translated, %d in part and %d dropped, want %d, 5, %d and %d", r.Allows, r.Translated, r.Partial, r.Dropped, 3*n+5, n, 2*n)
	}
	for path, want := range map[string]bool{
		"good/alice-news": true, "good/alice-blog": false, "eight/alice-newsxxxxx": true, "eight/alice-newsxxxx": false, "eight/alice-newsxxxxxx": false,
		"groups/alice-newsxxxxx": true, "groups/alice-newsxxxx": false, "numbers/a": true, "plain/news": true, "plain/alice-news": false,
	} {
		if got := madeIDsMay(t, res, eng, "create", path, nil, doc); got != want {
			t.Errorf("create of %s: %v, want %v", path, got, want)
		}
	}

	// These may be translated, if the answers are Firestore's then.
	for _, c := range []struct {
		cond string
		want map[string]bool
	}{
		{"id == 'x-' + resource.data.code", map[string]bool{"x-old": true, "x-news": false, "x-": false}},
		{"id != 'x-' + resource.data.code", map[string]bool{"x-old": false, "x-news": true}},
		{"id != 'x-' + resource.data.none", map[string]bool{"x-old": false, "x-": false}},
		{"id == true ? 'a' + request.auth.uid : 'b'", map[string]bool{"aalice": false, "b": false}},
	} {
		res, eng := madeIDsImport(t, "match /items/{id} { allow update: if "+c.cond+"; }")
		for id, want := range c.want {
			if got := madeIDsMay(t, res, eng, "update", "items/"+id, map[string]any{"code": "old"}, doc); got != want && (got || len(res.Report.Issues) == 0) {
				t.Errorf("if %s: update of %s is allowed: %v, want %v as in Firestore, or no and a report\n%s", c.cond, id, got, want, res.Report.Markdown())
			}
		}
	}

	// A wildcard with =** is a path and no text.
	res, eng = madeIDsImport(t, "match /a/{rest=**} { allow create: if rest == 'alice-' + request.resource.data.code; }",
		"match /b/{rest=**} { allow create: if rest != 'alice-' + request.resource.data.code; }",
		"match /c/{rest=**} { allow create: if resource == null || request.auth.uid == rest + ''; }")
	var lineNos []int
	for _, is := range res.Report.Issues {
		lineNos = append(lineNos, is.Line)
	}
	slices.Sort(lineNos)
	if lineNos = slices.Compact(lineNos); !slices.Equal(lineNos, []int{4, 5, 6}) {
		t.Errorf("a path compared with a joined text: %+v, want lines 4, 5 and 6 reported", res.Report.Issues)
	}
	for _, path := range []string{"a/alice-news", "b/x", "b/alice-news", "b/x/y/z"} {
		if madeIDsMay(t, res, eng, "create", path, nil, doc) {
			t.Errorf("%s is allowed by a rule that wasn't translated", path)
		}
	}
}

func TestMadeIDsDocs(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	_, maps, ok := strings.Cut(page, "\n## How Firestore maps to Cedar\n")
	maps, _, _ = strings.Cut(maps, "\n## ")
	if !ok || !strings.Contains(maps, "`id == request.auth.uid + '-' + request.resource.data.code`") {
		t.Error("docs/rules-firestore.md, under How Firestore maps to Cedar, doesn't show `id == request.auth.uid + '-' + request.resource.data.code`")
	}
	_, not, _ := strings.Cut(page, "\n## Not translated\n")
	not, _, _ = strings.Cut(not, "\n## ")
	if !strings.Contains(not, "eight parts") {
		t.Error("docs/rules-firestore.md, under Not translated, doesn't say that at most eight parts are joined")
	}
}
