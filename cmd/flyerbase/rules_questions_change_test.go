package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// These tests go on from those of rules ask about a change, in rules_ask_change_test.go, and of rules test, in
// rules_questions_test.go, and use what is there to make up words, rulesets and files.

// changeQuestions is a file with questions, and what rules test has to print about it: what rules ask says of the same
// questions.
type changeQuestions struct {
	t                 *testing.T
	dir, data, file   string
	policies          []string // all of the ruleset's
	touched           map[string]bool
	line, all, failed int
	text, reported    strings.Builder
}

func newChangeQuestions(t *testing.T, dir, data string, policies []string) *changeQuestions {
	t.Helper()
	return &changeQuestions{t: t, dir: dir, data: data, policies: policies, touched: map[string]bool{},
		file: filepath.Join(t.TempDir(), rulesQuestionsWord("q ")+".questions")}
}

// ask is what flyerbase rules ask answers.
func (q *changeQuestions) ask(flags []string, who, action, what string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := rulesCmd(slices.Concat([]string{"ask", "-entities", q.data}, flags, []string{q.dir, who, action, what}), &stdout, &stderr)
	return strings.TrimSuffix(stdout.String(), "\n"), err
}

// other adds a line.
func (q *changeQuestions) other(text string) {
	q.line++
	q.text.WriteString(changeQuestionsBlank(0) + text + changeQuestionsBlank(0) + "\n")
}

// bad adds a line that fails, and what is said of it.
func (q *changeQuestions) bad(text, said string) {
	q.other(text)
	q.all++
	q.failed++
	fmt.Fprintf(&q.reported, "%s:%d: %s\n  %s\n", q.file, q.line, text, said)
}

// question adds one, whose change is with, and that rules ask knows by these flags. right is whether it expects the
// right answer.
func (q *changeQuestions) question(right bool, who, action, what, with string, flags ...string) (yes bool) {
	q.t.Helper()
	answer, err := q.ask(flags, who, action, what)
	yes = strings.HasPrefix(answer, "yes:")
	expected := map[bool]string{true: "yes", false: "no"}[yes == right]
	text := strings.Join([]string{expected, rulesQuestionsWritten(who), action, rulesQuestionsWritten(what)}, changeQuestionsBlank(1))
	if with != "" {
		text += changeQuestionsBlank(1) + "with" + changeQuestionsBlank(1) + with
	}
	if rand.IntN(3) == 0 {
		text += changeQuestionsBlank(1) + []string{"#", "# with title", `#{"a": 1}`, `# "`, "# }"}[rand.IntN(5)]
	}
	switch {
	case err != nil:
		q.bad(text, "expected "+expected+", got no answer: "+strings.Join(strings.Split(err.Error(), "\n"), " "))
	case !right:
		q.bad(text, "expected "+expected+", got "+answer)
	default:
		q.other(text)
		q.all++
		for _, p := range q.policies {
			if strings.Contains(answer, strconv.Quote(p)) {
				q.touched[p] = true
			}
		}
	}
	return yes
}

// check runs flyerbase rules test on the file, and wants what rules ask says, with -coverage and without.
func (q *changeQuestions) check() {
	q.t.Helper()
	text := q.text.String()
	if rand.IntN(3) == 0 { // as an editor on Windows writes it
		text = "\ufeff" + strings.ReplaceAll(text, "\n", "\r\n")
	}
	if err := os.WriteFile(q.file, []byte(text), 0o600); err != nil {
		q.t.Fatal(err)
	}
	want := fmt.Sprintf("%s%d of %d as expected\n", q.reported.String(), q.all-q.failed, q.all)
	var missed []string
	for _, p := range q.policies {
		if !q.touched[p] {
			missed = append(missed, p)
		}
	}
	slices.Sort(missed)
	covered := fmt.Sprintf("%d of %d policies decided an answer", len(q.policies)-len(missed), len(q.policies))
	if len(missed) > 0 {
		covered += ", not these:"
	}
	for _, p := range missed {
		covered += "\n  " + strconv.Quote(p)
	}
	for _, c := range []struct {
		flags []string
		want  string
	}{{nil, want}, {[]string{"-coverage"}, want + covered + "\n"}} {
		var stdout, stderr bytes.Buffer
		err := rulesCmd(slices.Concat([]string{"test", "-entities", q.data}, c.flags, []string{q.dir, q.file}), &stdout, &stderr)
		if stdout.String() != c.want {
			q.t.Errorf("flyerbase rules test %q of\n%.3000s\nprints\n%.3000s\nwant\n%.3000s", c.flags, text, stdout.String(), c.want)
		}
		if (err != nil) != (q.failed > 0) || stderr.Len() > 0 {
			q.t.Errorf("flyerbase rules test %q: %v, with %d failed questions\n%s", c.flags, err, q.failed, stderr.String())
		}
	}
}

// changeQuestionsBlank is what can stand between two words: at least this many spaces and tabs.
func changeQuestionsBlank(least int) string {
	return strings.Repeat(" ", least) + []string{"", "", "", " ", "\t", " \t "}[rand.IntN(6)]
}

// changeQuestionsFields is a list of fields, in any order, some twice, by a path to something in them or in backticks.
func changeQuestionsFields(fields []string) string {
	var paths []string
	for _, f := range fields {
		for range 1 + rand.IntN(5)/4 {
			path := f
			if strings.ContainsAny(f, "`\\. :é") || f[0] < 'A' || rand.IntN(6) == 0 {
				path = "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(f) + "`"
			}
			for range max(0, rand.IntN(6)-3) {
				path += "." + []string{askRulesWord("x"), "`" + askRulesWord("y.") + "`", "`" + askRulesWord("z #") + "`"}[rand.IntN(3)]
			}
			paths = append(paths, path)
		}
	}
	rand.Shuffle(len(paths), func(i, j int) { paths[i], paths[j] = paths[j], paths[i] })
	return strings.Join(paths, ",")
}

// changeQuestionsJSON is a value on one line, with spaces and tabs in it or without.
func changeQuestionsJSON(t *testing.T, v any) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(rand.IntN(2) == 0)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	one := strings.TrimSpace(b.String())
	if rand.IntN(2) == 0 {
		return one
	}
	var wide bytes.Buffer
	if err := json.Indent(&wide, []byte(one), "", "\t"); err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`\n\t*`).ReplaceAllStringFunc(wide.String(), func(string) string { return changeQuestionsBlank(0) })
}

// An update names its fields after with, and gets the answer that rules ask gives with -fields.
func TestRulesQuestionsUpdateFields(t *testing.T) {
	for kind := range 5 {
		w := newAskChangeWorld(t, kind)
		data := askRulesFile(t, w.refs)
		q := newChangeQuestions(t, w.dir, data, w.all)
		q.check0(t)
		n := 0
		for _, i := range rand.Perm(len(w.people)) {
			p := w.people[i]
			for _, note := range w.notices {
				some := slices.Clone(w.fields)
				rand.Shuffle(len(some), func(i, j int) { some[i], some[j] = some[j], some[i] })
				sets := [][]string{{w.state}, {w.text[0]}, w.text, {w.odd}, {w.odd, w.text[1]}, some[:1+rand.IntN(len(some))]}
				for _, fields := range sets {
					list := changeQuestionsFields(fields)
					right := kind%2 == 0 || rand.IntN(4) > 0
					yes := q.question(right, p.ref.arg(), "update", note.ref.arg(), rulesQuestionsWritten(list), "-fields", list)
					if want, _ := w.answer(p, note, fields); yes != want {
						t.Fatalf("rules ask says yes: %v, and it is %v, for the fields %q of %s", yes, want, fields, note.ref.arg())
					}
					if n++; n%40 == 0 {
						q.check()
					}
				}
				q.question(true, p.ref.arg(), "get", note.ref.arg(), "") // none of its business
				q.question(true, p.ref.arg(), "update", note.ref.arg()+"-none", w.state, "-fields", w.state)
			}
		}
		// Without the fields there is no answer, as today.
		q.question(true, w.people[0].ref.arg(), "update", w.notices[0].ref.arg(), "")
		q.check()
	}
}

// check0 wants an error for a file without a question.
func (q *changeQuestions) check0(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(q.file, []byte("# yes User::a update Post::b with title\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := rulesCmd([]string{"test", "-entities", q.data, q.dir, q.file}, &stdout, &stderr); err == nil || stdout.Len() > 0 {
		t.Errorf("a file with only a comment: %v, and it prints %q", err, stdout.String())
	}
}

// changeQuestionsWhy is why a line isn't a question, in whatever words.
var changeQuestionsWhy = regexp.MustCompile(`(?m)^  not a question: .*\S.*$`)

// A create has its document after with, up to the brace that closes it, and gets the answer that rules ask gives with
// -document.
func TestRulesQuestionsNewDocument(t *testing.T) {
	word := askRulesWord
	names := []string{word("mine-"), word("said-"), word("big "), word("shelf-"), word("tag-"), word("locked-")}
	odds := []string{"summer # party", "}", "{", `a "quoted" }`, `\`, `\"`, "with", " with title", "tab\there", "new\nline", "é 🎷", "\u2028", "<b>&", "// no", "]", "", "Summer", `\\" }`, "{ {", "[", ","}
	odd := odds[rand.IntN(len(odds))]
	policies := fmt.Sprintf(`@id(%q) permit (principal, action == Action::"create", resource) when { resource has owner && resource.owner == principal };
@id(%q) permit (principal, action == Action::"create", resource) when { resource has title && resource.title == %s };
@id(%q) permit (principal, action == Action::"create", resource) when { resource has size && resource.size == 9007199254740992 };
@id(%q) permit (principal, action, resource in Shelf::"top");
@id(%q) permit (principal, action, resource) when { resource has info && resource.info has tags && resource.info.tags.contains("%s") };
@id(%q) forbid (principal, action == Action::"create", resource) when { resource has locked && resource.locked };
`, names[0], names[1], rulesCoverageCedar(odd), names[2], names[3], names[4], "x # y } z", names[5])
	dir := askRulesDir(t, `
entity Person;
entity Shelf;
entity Doc in [Shelf] = { owner?: Person, title?: String, size?: Long, locked?: Bool, info?: { tags?: Set<String> } };
type Asked = { now: datetime };
action create, get appliesTo { principal: Person, resource: Doc, context: Asked };`, map[string]string{word("p"): policies})
	me, other := askRulesRef{Type: "Person", ID: "Ana-" + askRulesID()}, askRulesRef{Type: "Person", ID: askRulesID()}
	there := askRulesRef{Type: "Doc", ID: askRulesID(), Properties: map[string]any{"owner": me.ID, "locked": true}, Parents: []askRulesRef{{Type: "Shelf", ID: "top"}}}
	data := askRulesFile(t, []askRulesRef{me, other, there, {Type: "Shelf", ID: "top"}})
	for round := range 4 {
		q := newChangeQuestions(t, dir, data, names)
		for i, doc := range []map[string]any{
			{}, {"owner": me.ID}, {"owner": other.ID}, {"owner": me.ID, "locked": true}, {"owner": me.ID, "locked": false}, {"title": odd}, {"title": odd + "x"},
			{"title": odd, "owner": me.ID}, {"size": 9007199254740992}, {"size": 3}, {"info": map[string]any{"tags": []any{"a", "x # y } z", "{"}}}, {"info": map[string]any{"tags": []any{}}},
			{odd + " # {": map[string]any{"}": nil}, "owner": me.ID, "more": []any{[]any{}, map[string]any{}, 1.5e3, true}}, {"title": 7}, {"owner": 7}, {"size": "x"}, {"size": 1.5},
		} {
			what := "Doc::" + askRulesID()
			if i%5 == 3 || rand.IntN(5) == 0 {
				what = there.arg() // of the one in the file only the shelf counts
			}
			text := changeQuestionsJSON(t, doc)
			q.question(round == 0 || rand.IntN(4) > 0, me.arg(), "create", what, text, "-document", text)
			if round > 0 && rand.IntN(4) == 0 {
				q.question(true, me.arg(), "get", there.arg(), "")
			}
			if round == 0 {
				q.check()
			}
		}
		// Whatever a text or a name has in it, the document goes on after it, and ends where it ends.
		for i, o := range odds {
			text := changeQuestionsJSON(t, map[string]any{"a" + o: map[string]any{o: o}, "owner": []askRulesRef{me, other}[i%2].ID, "z": o})
			q.question(true, me.arg(), "create", "Doc::"+askRulesID(), text, "-document", text)
		}
		long := changeQuestionsJSON(t, map[string]any{"a": strings.Repeat("x # } ", 30_000), "owner": me.ID})
		q.question(true, me.arg(), "create", "Doc::"+askRulesID(), long, "-document", long)
		// Nobody that the data doesn't know gets an answer, also with a change.
		q.question(true, "Person::none-"+askRulesID(), "create", "Doc::"+askRulesID(), "{}", "-document", "{}")
		q.question(true, me.arg(), "create", "Nothing::"+askRulesID(), "{}", "-document", "{}")
		// Escapes are as JSON has them, and a document that isn't there needs one.
		escaped := `{"own\u0065r" : "`
		for _, r := range me.ID {
			escaped += fmt.Sprintf(`\u%04X`, r)
		}
		escaped += `"}`
		q.question(true, me.arg(), "create", "Doc::"+askRulesID(), escaped, "-document", escaped)
		q.question(true, me.arg(), "create", "Doc::"+askRulesID(), "")
		q.question(true, me.arg(), "create", there.arg(), "")
		q.check()
	}
}

// What isn't a question fails, touches no policy, and doesn't keep the others from being asked.
func TestRulesQuestionsWithNoChange(t *testing.T) {
	w := newAskChangeWorld(t, rand.IntN(5))
	data := askRulesFile(t, w.refs)
	boss := ""
	for _, p := range w.people {
		if p.boss {
			boss = rulesQuestionsWritten(p.ref.arg())
		}
	}
	note, mine := rulesQuestionsWritten(w.notices[1].ref.arg()), fmt.Sprintf(`{%q: %q}`, w.owner, "x")
	text := w.text[0]
	q := newChangeQuestions(t, w.dir, data, w.all)
	for _, line := range []string{
		"update N with", "update N with ", "update N with # " + text, `update N with ""`, "update N with ,", "update N with " + text + ",", "update N with ," + text, "update N with " + text + ",," + text,
		"update N with " + text + " " + text, "update N with " + text + ", " + text, "update N with a..b", "update N with a.", "update N with `a", "update N with `` ", "update N with " + text + " with " + text,
		"update N with " + mine, "update N with {}", `update N with "a b"`, `update N with "` + text, `update N with "` + text + `"x`, "update N " + text, "update N -fields " + text, "update N With " + text, "update N with: " + text, "update N with=" + text,
		"create N with", "create N with #", "create N with " + text, "create N with null", "create N with []", "create N with 7", `create N with "x"`, `create N with "{}"`, "create N with [{}]", "create N with {", "create N with {}}",
		"create N with {} {}", "create N with {},", "create N with {} x", "create N with {}#", "create N with {}x", `create N with {"a": 1,}`, `create N with {a: 1}`, `create N with {'a': 1}`, `create N with {"a": 1`, `create N with {"a": "x # }`,
		`create N with {"a": 1} with {"a": 1}`, `create N with {"a" 1}`, `create N with # {}`, "create N {}", "create N -document {}", `create N with {"a": "` + "\t" + `"}`,
		"get N with " + text, "get N with {}", "get N with", "list N with " + text, "delete N with " + text, "delete N with {}", "create N with title", "write N with " + text,
	} {
		for _, yes := range []string{"yes", "no"} {
			action, rest, _ := strings.Cut(line, " N")
			q.bad(strings.TrimSpace(yes+" "+boss+" "+action+" "+note+rest), "not a question: why")
			if rand.IntN(9) == 0 {
				q.question(true, w.people[0].ref.arg(), "update", w.notices[0].ref.arg(), w.state, "-fields", w.state)
			}
		}
	}
	q.sloppy(t)
}

// sloppy is check for a file in which some lines aren't questions: it doesn't matter how the command says why.
func (q *changeQuestions) sloppy(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(q.file, []byte(q.text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := rulesCmd([]string{"test", "-entities", q.data, "-coverage", q.dir, q.file}, &stdout, &stderr)
	want := fmt.Sprintf("%s%d of %d as expected\n%d of %d policies decided an answer", q.reported.String(), q.all-q.failed, q.all, len(q.touched), len(q.policies))
	got := changeQuestionsWhy.ReplaceAllString(stdout.String(), "  not a question: why")
	if err == nil || !strings.HasPrefix(got, want) {
		gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
		for i, l := range wantLines {
			if i >= len(gotLines) || !strings.HasPrefix(gotLines[i], l) {
				t.Fatalf("flyerbase rules test: %v, and line %d of what it prints is\n%q\nwant\n%q", err, i+1, slices.Concat(gotLines, make([]string, i+1))[i], l)
			}
		}
		t.Errorf("flyerbase rules test succeeds, with %d failed questions", q.failed)
	}
}

// Without with, all is as it was, also if the word is in a name.
func TestRulesQuestionsWithoutWith(t *testing.T) {
	who := []string{"with", "a with b", "bob"}
	refs := []askRulesRef{}
	for _, id := range who {
		refs = append(refs, askRulesRef{Type: "User", ID: id}, askRulesRef{Type: "Post", ID: id, Properties: map[string]any{"owner": id}})
	}
	names := []string{askRulesWord("own-"), askRulesWord("text-")}
	dir := askRulesDir(t, `
entity User;
entity Post = { owner: User };
type Asked = { now: datetime, updateMask?: Set<String> };
action with, create, update appliesTo { principal: User, resource: Post, context: Asked };`, map[string]string{"p": fmt.Sprintf(`
@id(%q) permit (principal, action in [Action::"with", Action::"create"], resource) when { resource.owner == principal };
@id(%q) permit (principal, action == Action::"update", resource) when { context has updateMask && context.updateMask.contains("with") };`, names[0], names[1])})
	q := newChangeQuestions(t, dir, askRulesFile(t, refs), names)
	for _, u := range who {
		for _, p := range who {
			q.question(true, "User::"+u, "with", "Post::"+p, "")
			q.question(true, "User::"+u, "create", "Post::"+p, "")
			q.question(true, "User::"+u, "update", "Post::"+p, "")
			q.question(true, "User::"+u, "update", "Post::"+p, "with", "-fields", "with")
			q.question(false, "User::"+u, "update", "Post::"+p, "other", "-fields", "other")
		}
	}
	q.question(true, "User::bob", "create", "Post::none", "")
	q.question(true, "with", "with", "with", "")
	q.check()
}

// Rules from Firestore hear of a change in another way, so there is no answer, as from rules ask.
func TestRulesQuestionsWithImportedRules(t *testing.T) {
	src, dir := filepath.Join(t.TempDir(), "their.rules"), filepath.Join(t.TempDir(), "ours")
	askRulesWrite(t, src, `rules_version = '2';
service cloud.firestore { match /databases/{database}/documents { match /posts/{id} { allow read, write; } } }`)
	var out bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", dir, src}, &out, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var policies []string
	for id := range rs.Policies.All() {
		policies = append(policies, string(id))
	}
	post := ""
	for typ := range rs.Schema.Entities {
		if strings.HasPrefix(strings.ToLower(string(typ)), "post") {
			post = string(typ)
		}
	}
	q := newChangeQuestions(t, dir, askRulesFile(t, []askRulesRef{{Type: "User", ID: "a"}, {Type: post, ID: "p", Properties: map[string]any{"title": "x"}}}), policies)
	q.question(true, "User::a", "get", post+"::p", "")
	q.question(true, "User::a", "update", post+"::p", "title", "-fields", "title")
	q.question(true, "User::a", "create", post+"::q", `{"title": "x"}`, "-document", `{"title": "x"}`)
	if q.failed != 2 {
		t.Errorf("%d of the two questions about a change have no answer", q.failed)
	}
	q.check()
}

// The docs show both kinds of question, and no longer say that there is no place for them.
func TestRulesQuestionsChangeDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	_, docs, ok := strings.Cut(string(raw), "\n### Test your rules from a file\n")
	docs, _, _ = strings.Cut(docs, "\n## ")
	if !ok || strings.Contains(strings.Join(strings.Fields(docs), " "), "has no place for the fields") {
		t.Error(`docs/rules.md has no "Test your rules from a file", or says there still that a question has no place for a change`)
	}
	for _, line := range []string{`(?m)^(?:yes|no) +\S+ +update +\S+ +with +[\w.,]+(?:\s|$)`, `(?m)^(?:yes|no) +\S+ +create +\S+ +with +\{.*\}(?:\s|$)`} {
		if !regexp.MustCompile(line).MatchString(docs) {
			t.Errorf("docs/rules.md, under \"Test your rules from a file\", has no line like %s", line)
		}
	}
}

// TestRulesQuestionsChangeDemo shows rules that look at what a change does.
func TestRulesQuestionsChangeDemo(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rules", 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"rules/schema.cedarschema": `entity User;
entity Post = { owner: User };
type Asked = { now: datetime, updateMask?: Set<String> };
action create, update appliesTo { principal: User, resource: Post, context: Asked };
`,
		"rules/policies.cedar": `@id("own-post") permit (principal, action == Action::"create", resource) when { resource.owner == principal };
@id("edit-title") permit (principal, action == Action::"update", resource) when { context has updateMask && ["title"].containsAll(context.updateMask) };
`,
		"data.json": `[{"type": "User", "id": "bob"}, {"type": "Post", "id": "news", "properties": {"owner": "alice"}}]`,
		"posts.questions": `yes User::bob update Post::news with title
no  User::bob update Post::news with title,owner   # not the owner
yes User::bob create Post::mine with {"owner": "bob"}
yes User::bob create Post::mine with {"owner": "alice"}
`,
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.WriteFile(name, []byte(files[name]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdout, stderr, exit := rulesQuestionsProgram(t, "test", "-entities", "data.json", "-coverage", "rules", "posts.questions")
	fmt.Printf("$ cat posts.questions\n%s$ flyerbase rules test -entities data.json -coverage rules posts.questions\n%s%s", files["posts.questions"], stdout, stderr)
	const want = `posts.questions:4: yes User::bob create Post::mine with {"owner": "alice"}
  expected yes, got no: no policy allows it
3 of 4 as expected
2 of 2 policies decided an answer
`
	if stdout != want || exit != 1 || stderr == "" {
		t.Errorf("want the exit status 1 and\n%s\nnot %d and\n%s%s", want, exit, stdout, stderr)
	}
}
