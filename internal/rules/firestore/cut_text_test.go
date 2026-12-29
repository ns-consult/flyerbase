package firestore

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const cutTextHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

// cutTextImport imports a rules file with these lines under /databases/{database}/documents, the first of which is
// line 4, and loads what comes out.
func cutTextImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := cutTextHead + strings.Join(lines, "\n") + "\n  }\n}\n"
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

// cutTextMay asks if alice may get a document that has these fields.
func cutTextMay(t *testing.T, res *Result, eng *rules.Engine, path string, doc map[string]any) bool {
	t.Helper()
	r, rctx, err := res.Manifest.Request(Op{Path: path, Old: doc, UID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{Subject: user("alice", map[string]any{}), Action: "get", Resource: r, Context: rctx})
	if err != nil {
		t.Fatalf("get of %s: %v", path, err)
	}
	return d.Allow
}

// A range can stand wherever a value can, in every way to write it.
func TestCutTextReads(t *testing.T) {
	for _, c := range []struct {
		cond string
		want bool // of items/abcd, which has the fields code (ab-12) and l (a list)
	}{
		{"id[0:2] == 'ab'", true},
		{"id[1:3] == 'bc'", true},
		{"id[1:] == 'bcd'", true},
		{"id[:3] == 'abc'", true},
		{"id[:] == 'abcd'", true},
		{"id[ 0 : 2 ] == 'ab'", true},
		{"id [\n0\n:\n2\n] == 'ab'", true},
		{"id[/* from : */ 0 /*]*/ : // to ]\n 2] == 'ab'", true},
		{"id[ : ] != 'ab'", true},
		{"(id)[0:2] == ('ab')", true},
		{"(id[0:2]) == 'ab'", true},
		{"resource.id[2:4] == \"cd\"", true},
		{"resource.data.code[0:2] == 'ab' && id[0:1] == 'a'", true},
		{"resource.data['code'][3:5] == '12'", true},
		{"resource.data[\"code\"][3:5] != '12'", false},
		{"id[0:2] == 'ab' ? resource.data.code[0:1] == 'b' : true", false},
		{"id[0:2] == 'xy' ? false : resource.data.code[0:1] == 'a'", true},
		{"id[0:2] in ['x'] || id[0:2] == 'ab'", true},
	} {
		res, eng := cutTextImport(t, "match /items/{id} { allow get: if "+c.cond+"; }")
		if got := cutTextMay(t, res, eng, "items/abcd", map[string]any{"code": "ab-12", "l": []any{"a", "b"}}); got != c.want {
			t.Errorf("if %s: %v, want %v\n%s", c.cond, got, c.want, res.Report.Markdown())
		}
	}

	// These can be read. Whether they are translated is another matter.
	for _, cond := range []string{
		"exists(/databases/$(database)/documents/items/$(id[0:2]))",
		"get(/databases/$(database)/documents/items/$(id[0:2])/more/$(id[2:])).data.x == 1",
		"id[0:2][0:1] == 'a'",
		"id[true ? 0 : 1 : 2] == 'ab'",
		"id[0 : true ? 1 : 2] == 'ab'",
		"id[(true ? 0 : 1):id.size()] == 'ab'",
		"id[0+1:2*1] == 'ab'",
		"id[resource.data.m['a']:2] == 'ab'",
		"[id[0:1], id[1:2]] == ['a', 'b']",
		"{'a': id[0:1], 'b': id[1:]}.a == 'a'",
		"id.split('-')[0][0:1] == 'a'",
		"id[0:2].size() == 2",
		"-1 < 0 && !id[0:1].matches('a')",
	} {
		if _, err := Parse(cutTextHead + "match /items/{id} { allow get: if " + cond + "; }\n}}"); err != nil {
			t.Errorf("if %s: %v, want it read", cond, err)
		}
	}
	// What was read as an index is still one, also with a colon of its own in it.
	for _, cond := range []string{"resource.data.m[true ? 'a' : 'b'] == 1", "resource.data.m[{'a': 1}.a] == 1", "id[0] == 'a'"} {
		res, err := Translate(cutTextHead+"match /items/{id} { allow get: if "+cond+"; }\n}}", DefaultOptions())
		if err != nil || len(res.Report.Issues) != 1 || res.Report.Issues[0].Severity != SevUntranslated || res.Report.Issues[0].Line != 4 {
			t.Errorf("if %s: %v, %+v, want it reported as not translated", cond, err, res)
		}
	}

	for _, rng := range []string{"[0:2:1]", "[0:2:]", "[:2:]", "[::]", "[]", "[0:2", "[0:2)", "[0,2]", "[0 2]", "[0:2 3]", "[0::2]", "[:", "[0:2]]"} {
		before := rand.IntN(4)
		src := cutTextHead + strings.Repeat("// a line\n", before) + "match /items/{id} { allow get: if id" + rng + " == 'ab'; }\nmatch /more/{id} { allow get: if true; }\n}}"
		_, err := Translate(src, DefaultOptions())
		var se *SyntaxError
		if !errors.As(err, &se) || se.Line != 4+before {
			t.Errorf("id%s in line %d: %v, want an error with that line", rng, 4+before, err)
		}
	}
	// One that ends nowhere, or in another line.
	_, err := Translate(cutTextHead+"match /items/{id} { allow get: if id[0:\n2\n:1] == 'ab'; }\n}}", DefaultOptions())
	var se *SyntaxError
	if !errors.As(err, &se) || se.Line != 6 {
		t.Errorf("a second colon in line 6: %v, want an error with that line", err)
	}
}

// Every other use of a range is reported with its line, counts as false, and leaves the other rules alone.
func TestCutTextReports(t *testing.T) {
	conds := []string{
		"id[0:2] in ['ab', 'xy']",
		"!(id[0:2] in ['xy'])",
		"'a' in id[0:2]",
		"id[0:2] is string",
		"id[0:2].size() == 2",
		"id[0:2].matches('ab')",
		"!id[0:2].matches('x')",
		"id[0:2] != null",
		"!(id[0:2] == null)",
		"id[0:2] != 7",
		"id[0:2] + 'c' == 'abc'",
		"id[0:2] < 'b'",
		"id[0:3][0:2] == 'ab'",
		"id[0:3][0:2] != 'xy'",
		"[id[0:2]] == ['ab']",
		"[id[0:2]] != ['xy']",
		"id[0:id.size()] == 'abcd'",
		"id[0:id.size()] != 'x'",
		"id[resource.data.n:2] != 'x'",
		"id[1-1:2] == 'ab'",
		"id[0:2.0] != 'x'",
		"id[0:2.5] != 'x'",
		"id['0':2] != 'x'",
		"id[0:null] != 'x'",
		"resource.data.l[0:1] == ['a']",
		"resource.data.l[0:1] != ['b']",
		"resource.data[0:1] != 'b'",
		"request.auth[0:1] != 'b'",
		"exists(/databases/$(database)/documents/items/$(id[0:2]))",
		"!exists(/databases/$(database)/documents/items/$(id[0:2]))",
		"get(/databases/$(database)/documents/items/$(id)).data.code[0:2] == 'ab'",
		"get(/databases/$(database)/documents/items/$(id)).data.code[0:2] != 'xy'",
		"id[0:2]",
		"!id[0:2]",
	}
	lines, at := []string{}, map[string]int{}
	for i, cond := range conds {
		lines = append(lines, strings.Repeat("\n", rand.IntN(3))+fmt.Sprintf("match /c%d/{id} {", i))
		line := func() int { return 4 + strings.Count(strings.Join(lines, "\n"), "\n") }
		lines = append(lines, "  allow get: if "+cond+";")
		at[cond] = line()
		lines = append(lines, fmt.Sprintf("}\nmatch /or%d/{id} {\n  allow get: if resource.data.code == 'yes' ||\n    %s;\n}\nmatch /not%d/{id} {\n  allow get: if !(%s);\n}", i, cond, i, cond))
	}
	lines = append(lines, "match /good/{id} { allow get: if id[0:2] == 'ab'; }", "match /plain/{id} { allow get: if resource.data.code == 'yes'; }")
	res, eng := cutTextImport(t, lines...)
	doc := map[string]any{"code": "ab-12", "l": []any{"a", "b"}, "n": 0}
	reported := map[int]bool{}
	for _, is := range res.Report.Issues {
		if is.Severity == SevUntranslated && is.Msg != "" {
			reported[is.Line] = true
		} else {
			t.Errorf("an issue that isn't about what wasn't translated: %+v", is)
		}
	}
	for i, cond := range conds {
		// The rule itself, the one with a || before it, and the one with a ! around it.
		for what, line := range map[string]int{"": at[cond], "after a ||": at[cond] + 4, "after a !": at[cond] + 7} {
			if !reported[line] {
				t.Errorf("if %s %s: nothing is reported for line %d", cond, what, line)
			}
			delete(reported, line)
		}
		for _, c := range []string{"c", "or", "not"} {
			if cutTextMay(t, res, eng, fmt.Sprintf("%s%d/abcd", c, i), doc) {
				t.Errorf("if %s (%s%d): it is allowed, though it wasn't translated", cond, c, i)
			}
		}
		if !cutTextMay(t, res, eng, fmt.Sprintf("or%d/abcd", i), map[string]any{"code": "yes"}) {
			t.Errorf("resource.data.code == 'yes' || %s: the first half doesn't count", cond)
		}
	}
	if len(reported) > 0 {
		t.Errorf("other lines are reported too: %v", reported)
	}
	r := res.Report
	if n := len(conds); r.Allows != 3*n+2 || r.Translated != 2 || r.Partial != n || r.Dropped != 2*n {
		t.Errorf("the report counts %d rules, %d translated, %d in part and %d dropped, want %d, 2, %d and %d", r.Allows, r.Translated, r.Partial, r.Dropped, 3*n+2, n, 2*n)
	}
	for path, want := range map[string]bool{"good/abcd": true, "good/xbcd": false, "plain/abcd": false} {
		if got := cutTextMay(t, res, eng, path, doc); got != want {
			t.Errorf("get of %s: %v, want %v", path, got, want)
		}
	}
	if !cutTextMay(t, res, eng, "plain/x", map[string]any{"code": "yes"}) {
		t.Error("the last rule of the file isn't there")
	}

	// These may be translated, if the answers are Firestore's then.
	for _, c := range []struct {
		cond string
		want map[string]bool
	}{
		{"id[0:5] == request.auth.uid", map[string]bool{"alicex": true, "bobxxx": false, "bob": false}},
		{"id[0:5] != request.auth.uid", map[string]bool{"alicex": false, "bobxxx": true, "bob": false}},
		{"request.auth.uid != id[0:5]", map[string]bool{"alicex": false, "bobxxx": true, "bob": false}},
		{"id[0:2] == id[2:4]", map[string]bool{"abab": true, "abba": false, "aba": false}},
		{"id[0:2] != id[2:4]", map[string]bool{"abab": false, "abba": true, "aba": false}},
		{"id[-1:2] != 'x'", map[string]bool{"abab": false}},
		{"id[0:-1] != 'x'", map[string]bool{"abab": false}},
		{"'abc'[0:2] == 'ab'", map[string]bool{"x": true}},
		{"'abc'[0:4] != 'ab'", map[string]bool{"x": false}},
	} {
		res, eng := cutTextImport(t, "match /items/{id} { allow get: if "+c.cond+"; }")
		for id, want := range c.want {
			if got := cutTextMay(t, res, eng, "items/"+id, map[string]any{}); got != want && (got || len(res.Report.Issues) == 0) {
				t.Errorf("if %s: get of %s is allowed: %v, want %v as in Firestore, or no and a report\n%s", c.cond, id, got, want, res.Report.Markdown())
			}
		}
	}

	// A wildcard with =** is a path and no text, and a field can't be a text and a number.
	res, eng = cutTextImport(t, "match /a/{rest=**} { allow get: if rest[0:2] == 'ab'; }", "match /b/{id} { allow get: if resource.data.v[0:1] == '7' || resource.data.v > 5; }")
	var at2 []int
	for _, is := range res.Report.Issues {
		at2 = append(at2, is.Line)
	}
	if slices.Sort(at2); !slices.Equal(slices.Compact(at2), []int{4, 5}) || cutTextMay(t, res, eng, "a/abcd", doc) || cutTextMay(t, res, eng, "a/ab/c/d", doc) {
		t.Errorf("a range of a path, and one of what is also a number: %+v, want both reported and nothing allowed", res.Report.Issues)
	}
}

func TestCutTextDocs(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	_, maps, ok := strings.Cut(page, "\n## How Firestore maps to Cedar\n")
	maps, _, _ = strings.Cut(maps, "\n## ")
	if !ok || !strings.Contains(maps, "`id[0:2] == 'aa'`") {
		t.Error("docs/rules-firestore.md, under How Firestore maps to Cedar, doesn't show `id[0:2] == 'aa'`")
	}
	_, not, _ := strings.Cut(page, "\n## Not translated\n")
	not, _, _ = strings.Cut(not, "\n## ")
	if !strings.Contains(not, "range") {
		t.Error("docs/rules-firestore.md, under Not translated, says nothing of the other uses of a range")
	}
}
