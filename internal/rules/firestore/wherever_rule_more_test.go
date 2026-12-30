package firestore

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// whereverName makes up a collection's name for this run.
func whereverName(shape string) string {
	const letters = "bcdfghjklmnpqrstvwxz"
	b := make([]byte, 7)
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return fmt.Sprintf(shape, b)
}

// whereverUnder is a collection's path below n documents, whose collections
// and ids are made up, and the path of the document right above it.
func whereverUnder(n int, coll string) (path, above string) {
	var segs []string
	for i := range n {
		segs = append(segs, fmt.Sprintf("%c%d", 'a'+rand.IntN(26), i), fmt.Sprintf("%x", rand.IntN(4096)))
	}
	above = strings.Join(segs, "/")
	return strings.TrimPrefix(above+"/"+coll, "/"), above
}

var whereverActions = []string{"get", "create", "update", "delete"}

// whereverMay asks for one action on a document whose old and new fields are
// doc. A path that no match covers is a no.
func whereverMay(t *testing.T, res *Result, eng *rules.Engine, uid, action, path string, doc map[string]any) bool {
	t.Helper()
	who, op := guest, Op{Path: path, UID: uid}
	if uid != "" {
		who = user(uid, nil)
	}
	var mask []string
	if action != "create" {
		op.Old = doc
	}
	if action == "create" || action == "update" {
		op.Next = doc
	}
	if action == "update" {
		mask = []string{"v"}
	}
	ok, err := whereverEval(t, res, eng, who, action, op, mask)
	if err != nil && !errors.Is(err, ErrNoMatch) {
		t.Fatalf("%s %s: %v", action, path, err)
	}
	return ok && err == nil
}

// whereverMayList tells how a query on one collection is planned, with "" for
// one that no match covers.
func whereverMayList(t *testing.T, res *Result, eng *rules.Engine, uid, coll string) rules.PlanOutcome {
	t.Helper()
	who := guest
	if uid != "" {
		who = user(uid, nil)
	}
	plan, err := whereverPlanList(t, res, eng, who, coll, Op{UID: uid})
	if errors.Is(err, ErrNoMatch) {
		return rules.PlanDenyAll
	}
	if err != nil {
		t.Fatalf("list %s: %v", coll, err)
	}
	return plan.Outcome
}

// Any name, at any depth, for everything that can be done with a document.
func TestWhereverRuleAnyNameAnyDepth(t *testing.T) {
	const body = `allow read, delete: if resource.data.open == true;
      allow create, update: if request.resource.data.open == true;`
	for _, form := range []struct{ name, rule string }{
		{"%s", "match /{rest=**}/%s/{id} {\n" + body + "\n}"},
		{"%sLines", "match /{rest=**} {\n  match /%s/{id} {\n" + body + "\n  }\n}"},
		{"%s_2-old", "match /{rest=**}/%s/{id} {\n" + body + "\n}"},
	} {
		coll := whereverName(form.name)
		res, eng := whereverTranslate(t, fmt.Sprintf(form.rule, coll))
		for _, n := range []int{0, 1, 2, 3, 4, 5, 6, 8, 11, 24, 99} {
			in, above := whereverUnder(n, coll)
			for _, action := range whereverActions {
				if !whereverMay(t, res, eng, "", action, in+"/x1", map[string]any{"open": true}) {
					t.Errorf("%s below %d documents: %s of an open document is refused", coll, n, action)
				}
				if whereverMay(t, res, eng, "", action, in+"/x1", map[string]any{"open": false}) {
					t.Errorf("%s below %d documents: %s of a closed document is allowed", coll, n, action)
				}
				for _, path := range []string{
					in + "x/x1", strings.TrimSuffix(in, coll) + "x" + coll + "/x1", strings.TrimSuffix(in, coll) + strings.ToUpper(coll) + "/x1",
					in + "/x1/notes/n1", in + "/x1/notes/" + coll, strings.TrimPrefix(above+"/other/", "/") + coll,
				} {
					if whereverMay(t, res, eng, "", action, path, map[string]any{"open": true}) {
						t.Errorf("%s of %s is allowed, though no rule covers it", action, path)
					}
				}
			}
			if got := whereverMayList(t, res, eng, "", in); got != rules.PlanConditional {
				t.Errorf("list %s: %q, want only the open ones", in, got)
			}
			if got := whereverMayList(t, res, eng, "", in+"/x1/notes"); got != rules.PlanDenyAll {
				t.Errorf("list %s/x1/notes: %q, want a refusal", in, got)
			}
		}
	}
}

// The wildcard's value is a path, and Firestore never takes a path for the text
// that looks like it, however long it is.
func TestWhereverRulePathIsNoText(t *testing.T) {
	coll := whereverName("%s")
	for _, n := range []int{0, 1, 3, 20} {
		in, above := whereverUnder(n, coll)
		res, eng := whereverTranslate(t, fmt.Sprintf(`
			match /{above=**}/%[1]s/{id} { allow read, write: if above == '%[2]s' || id == 'other' && '%[2]s' == above; }
			match /{above=**}/%[1]sNot/{id} { allow read, write: if above != '%[2]s' && id != 'no'; }
			match /{above=**}/%[1]sIs/{id} { allow get: if above is path && !(above is string); allow delete: if above is string; }
			match /{above=**}/%[1]sMe/{id} { allow get: if above == request.auth.uid || above == null; allow delete: if above != request.auth.uid; }
			match /{above=**}/%[1]sSelf/{id} { allow get: if above == above; allow delete: if above != above; }`, coll, above))
		for _, tc := range []struct {
			uid, action, path string
			want              bool
		}{
			{"", "get", in + "/yes", false},
			{"", "create", in + "/yes", false},
			{"", "update", in + "/other", false},
			{"", "delete", in + "/other", false},
			{"", "get", in + "Not/yes", true},
			{"", "create", in + "Not/yes", true},
			{"", "delete", in + "Not/yes", true},
			{"", "get", in + "Not/no", false},
			{"", "get", in + "Is/x", true},
			{"", "delete", in + "Is/x", false},
			{above, "get", in + "Me/x", false},
			{"al", "delete", in + "Me/x", true},
			{"", "delete", in + "Me/x", false}, // nobody is signed in: an error in Firestore
			{"", "get", in + "Self/x", true},
			{"", "delete", in + "Self/x", false},
		} {
			if got := whereverMay(t, res, eng, tc.uid, tc.action, tc.path, map[string]any{}); got != tc.want {
				t.Errorf("%s of %s as %q: allowed is %v, want %v", tc.action, tc.path, tc.uid, got, tc.want)
			}
		}
		if got := whereverMayList(t, res, eng, "", in); got != rules.PlanDenyAll {
			t.Errorf("list %s: %q, want a refusal", in, got)
		}
	}
}

// What a rule opens for one place stays in that place, though another rule
// covers the collections of that name everywhere.
func TestWhereverRuleOpensNoOther(t *testing.T) {
	coll, other := whereverName("%s"), whereverName("%s")
	fixed := fmt.Sprintf("match /%s/{topID} { allow read, write: if true; }\nmatch /teams/{team}/%s/{teamID} { allow read, write: if request.auth.uid == team; }", coll, coll)
	for _, wide := range []string{
		fmt.Sprintf("match /{p=**}/%s/{id} { allow read, write: if request.auth.uid == 'root'; }", coll),
		fmt.Sprintf("match /{p=**}/%s/{id} { allow read, write: if true; }", other),
	} {
		res, eng := whereverTranslate(t, fixed, wide)
		for _, action := range append([]string{"list"}, whereverActions...) {
			may := func(uid, in string) bool {
				if action == "list" {
					return whereverMayList(t, res, eng, uid, in) != rules.PlanDenyAll
				}
				return whereverMay(t, res, eng, uid, action, in+"/d", map[string]any{"v": 1})
			}
			if !may("ana", coll) || !may("ana", "teams/ana/"+coll) {
				t.Errorf("%s: the rules for one place don't hold there any more, beside %s", action, wide)
			}
			if in, _ := whereverUnder(3, other); strings.Contains(wide, other) && !may("ana", in) {
				t.Errorf("%s %s is refused", action, in)
			}
			for _, in := range []string{"teams/bo/" + coll, "orgs/ana/" + coll, "orgs/o1/teams/ana/" + coll, coll + "/x/" + coll, "teams/ana/more/x/" + coll} {
				if may("ana", in) {
					t.Errorf("%s in %s is allowed, though only %s and teams/ana/%s are open, beside %s", action, in, coll, coll, wide)
				}
				if !strings.Contains(wide, other) && !may("root", in) {
					t.Errorf("%s in %s is refused to root", action, in)
				}
			}
		}
	}
}

// whereverPattern is one match statement of a made-up ruleset.
type whereverPattern struct {
	rule string
	segs []string // "*" stands for one name, "**" for any number of them
}

func (p whereverPattern) covers(path []string) bool { return whereverCovers(p.segs, path) }

func whereverCovers(pat, path []string) bool {
	if len(pat) == 0 {
		return len(path) == 0
	}
	if pat[0] == "**" {
		for n := range len(path) + 1 {
			if whereverCovers(pat[1:], path[n:]) {
				return true
			}
		}
		return false
	}
	return len(path) > 0 && (pat[0] == "*" || pat[0] == path[0]) && whereverCovers(pat[1:], path[1:])
}

func whereverPatternOf(n int, segs ...string) whereverPattern {
	var b strings.Builder
	for i, s := range segs {
		switch s {
		case "*":
			fmt.Fprintf(&b, "/{one%dof%d}", i, n)
		case "**":
			fmt.Fprintf(&b, "/{all%dof%d=**}", i, n)
		default:
			b.WriteString("/" + s)
		}
	}
	return whereverPattern{segs: segs, rule: fmt.Sprintf("match %s { allow read, write: if request.auth.uid == 'u%d'; }", &b, n)}
}

// Every match that covers a document counts, whatever other matches there
// are: each rule here lets in one person, on just the documents it covers.
func TestWhereverRuleAllMatchesCount(t *testing.T) {
	base := whereverName("%s")
	a, b, c := base+"-log", base+"Log", whereverName("%s") // the first two are easily taken for one
	big := strings.ToUpper(c)
	colls := []string{a, b, c, big}
	kinds := [][]string{
		{"**", a, "*"},
		{"**", b, "*"},
		{"**", c, "*", a, "*"},
		{"**", a, "*", a, "*"},
		{"**", big, "*"},
		{big, "*", c, "*"},
		{a, "*"},
		{c, "*"},
		{c, "*", a, "*"},
		{c, "*", b, "*", a, "*"},
		{a, "*", c, "*"},
		{c, "**"},
		{a, "**"},
		{c, "*", b, "**"},
		{"**"},
	}
	for range 25 {
		var patterns []whereverPattern
		var lines []string
		for _, k := range append([]int{rand.IntN(4)}, rand.Perm(len(kinds))[:4]...) {
			p := whereverPatternOf(len(patterns), kinds[k]...)
			patterns = append(patterns, p)
			lines = append(lines, p.rule)
		}
		res, eng := whereverTranslate(t, lines...)
		for range 25 {
			var path []string
			for range 1 + rand.IntN(4) {
				coll := colls[rand.IntN(len(colls))]
				if rand.IntN(8) == 0 {
					coll = "elsewhere"
				}
				id := fmt.Sprintf("d%d", rand.IntN(100))
				if rand.IntN(4) == 0 {
					id = colls[rand.IntN(len(colls))]
				}
				path = append(path, coll, id)
			}
			action := append([]string{"list"}, whereverActions...)[rand.IntN(5)]
			for n, p := range patterns {
				uid, want := fmt.Sprintf("u%d", n), p.covers(path)
				var got bool
				if action == "list" {
					got = whereverMayList(t, res, eng, uid, strings.Join(path[:len(path)-1], "/")) == rules.PlanAllowAll
				} else {
					got = whereverMay(t, res, eng, uid, action, strings.Join(path, "/"), map[string]any{"v": 1})
				}
				if got != want {
					t.Fatalf("%s of %s for u%d: allowed is %v, want %v, with these rules:\n%s", action, strings.Join(path, "/"), n, got, want, strings.Join(lines, "\n"))
				}
			}
		}
	}
}

// A match for everything below one place, one for any collection at one depth
// and one for a single document count beside the leading wildcard too.
func TestWhereverRuleBesideWiderMatches(t *testing.T) {
	coll := whereverName("%s")
	res, eng := whereverTranslate(t,
		fmt.Sprintf("match /{p=**}/%s/{id} { allow read, write: if resource.data.open == true || request.resource.data.open == true; }", coll),
		"match /homes/{below=**} { allow read, write: if request.auth.uid == 'keeper'; }",
		"match /{one}/{two}/{three}/{four} { allow read, write: if request.auth.uid == 'level2' && one != 'closed'; }",
		"match /{q=**}/settings/public { allow get: if true; }",
	)
	in := "homes/h1/rooms/r1/" + coll
	for _, tc := range []struct {
		uid, coll string
		want      bool
	}{
		{"keeper", "homes/h1/" + coll, true},
		{"keeper", in, true},
		{"keeper", "homes/h1/rooms", true},
		{"keeper", "sheds/h1/" + coll, false},
		{"keeper", "sheds/homes/rooms/homes/" + coll, false},
		{"keeper", coll, false},
		{"level2", "sheds/h1/" + coll, true},
		{"level2", "homes/h1/" + coll, true},
		{"level2", "closed/h1/" + coll, false},
		{"level2", "sheds/h1/tools", true},
		{"level2", in, false},
		{"level2", coll, false},
	} {
		for _, action := range whereverActions {
			if got := whereverMay(t, res, eng, tc.uid, action, tc.coll+"/d1", map[string]any{"open": false}); got != tc.want {
				t.Errorf("%s of %s/d1 for %s: allowed is %v, want %v", action, tc.coll, tc.uid, got, tc.want)
			}
		}
		if got := whereverMayList(t, res, eng, tc.uid, tc.coll) == rules.PlanAllowAll; got != tc.want {
			t.Errorf("list %s for %s: all are allowed is %v, want %v", tc.coll, tc.uid, got, tc.want)
		}
	}
	for _, in := range []string{"", "sheds/h1/", "a/1/b/2/c/3/"} {
		if !whereverMay(t, res, eng, "", "get", in+"settings/public", map[string]any{}) || whereverMay(t, res, eng, "", "get", in+"settings/private", map[string]any{}) {
			t.Errorf("of the settings in %q only public may be read", in)
		}
	}
}

// Rules that were imported before stay as they were until they are imported
// again: they open the top-level collection and nothing deeper.
func TestWhereverRuleOldImport(t *testing.T) {
	// The import is new, so the test sees more than what is there today.
	if res, eng := whereverTranslate(t, "match /{path=**}/items/{item} { allow read, write; }"); !whereverMay(t, res, eng, "", "get", "a/1/items/x", map[string]any{}) {
		t.Error("a new import doesn't cover a/1/items/x")
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"paths.json": `{"version": 1, "source": "old.rules",
  "types": [
    {"name": "Items", "template": "items/{item}", "collection": "items"},
    {"name": "Partners", "template": "partners/{p}", "collection": "partners"}
  ],
  "matches": ["partners/{p}", "{path=**}/items/{item}"]}`,
		"policies.cedar": `@id("fs-L4-Items")
permit (
  principal,
  action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"],
  resource is Items
);
@id("fs-L5-Partners")
permit (principal, action in [Action::"get"], resource is Partners);
`,
		"schema.cedarschema": `entity Collection;
entity User = { "uid"?: String, "token"?: {} };
entity Guest;
entity Agent = { "onBehalfOf"?: String };
entity Workload;
type Items__Data = { "__keys__"?: Set<String> };
entity Items in [Collection] = { "__keys__"?: Set<String>, "__next__"?: Items__Data };
type Partners__Data = { "__keys__"?: Set<String> };
entity Partners in [Collection] = { "__keys__"?: Set<String>, "__next__"?: Partners__Data };
type FirestoreContext = { "now": datetime, "updateMask"?: Set<String>, "limit"?: Long, "search"?: Bool };
action get, list, create, update, delete appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [Items, Partners],
  context: FirestoreContext,
};
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, eng := &Result{Manifest: m}, rules.New(rs)
	for _, action := range whereverActions {
		if !whereverMay(t, res, eng, "ana", action, "items/x", map[string]any{"v": 1}) {
			t.Errorf("%s of items/x is refused by the old import", action)
		}
		for _, path := range []string{"partners/gold/items/x", "a/1/b/2/items/x", "items/x/notes/n"} {
			if whereverMay(t, res, eng, "ana", action, path, map[string]any{"v": 1}) {
				t.Errorf("%s of %s is allowed by an old import, which never opened it", action, path)
			}
		}
	}
	if got := whereverMayList(t, res, eng, "ana", "items"); got != rules.PlanAllowAll {
		t.Errorf("list items: %q with the old import", got)
	}
	if got := whereverMayList(t, res, eng, "ana", "partners/gold/items"); got != rules.PlanDenyAll {
		t.Errorf("list partners/gold/items: %q with the old import", got)
	}
}

func TestWhereverRuleDocs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "rules-firestore.md"))
	if err != nil {
		t.Fatal(err)
	}
	wild := regexp.MustCompile(`\{\w+=\*\*\}/`)
	again := regexp.MustCompile(`(?i)\bimport.*\bagain\b|\bagain\b.*\bimport|\bre-?import|\bnew import`)
	for _, p := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n") {
		if p = strings.Join(strings.Fields(p), " "); wild.MatchString(p) && again.MatchString(p) {
			return
		}
	}
	t.Error("no paragraph of docs/rules-firestore.md says that rules with a match such as /{path=**}/items/{item} have to be imported again")
}
