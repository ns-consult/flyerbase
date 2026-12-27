package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// One of these tests runs the program itself: this test binary, which is flyerbase when it is started with
// rulesQuestionsEnv.
const rulesQuestionsEnv = "FLYERBASE_TEST_RULES_QUESTIONS"

func init() {
	if os.Getenv(rulesQuestionsEnv) != "" {
		_ = os.Unsetenv(rulesQuestionsEnv)
		main()
		os.Exit(0)
	}
}

const (
	rulesQuestionsSchema = `
entity User in [Team] = { banned?: Bool };
entity Team;
entity Post = { owner: User, readers: Set<User>, locked: Bool };
type Asked = { now: datetime };
action get, delete appliesTo { principal: [User], resource: [Post], context: Asked };
action count appliesTo { principal: [User], resource: [Post], context: { now: datetime, limit: Long } };
`
	rulesQuestionsPolicies = `
@id("owner-may") permit (principal, action in [Action::"get", Action::"delete"], resource) when { resource.owner == principal };
@id("shared-with") permit (principal, action == Action::"get", resource) when { resource.readers.contains(principal) };
@id("staff") permit (principal in Team::"staff", action == Action::"get", resource);
@id("keep-locked") forbid (principal, action == Action::"delete", resource) when { resource.locked };
@id("no-banned") forbid (principal, action, resource) when { principal has banned && principal.banned };
`
)

// rulesQuestionsWord is another word at each call.
func rulesQuestionsWord(begin string) string { return fmt.Sprintf("%s%08x", begin, rand.Uint32()) }

// rulesQuestionsOdd is what is in the ids of people and documents.
var rulesQuestionsOdd = []string{
	"", "-", " ", "  ", "#", " #", "\t", "/", "::", "é", `"`, `\`, "'", "%s", ",", "yes ", "\n", "//", "<&>", "🎷", "\r", `\"`, `\n`, "\u2028",
}

// rulesQuestionsIDs are ids as people and documents have them. Together they have all of the odd characters.
func rulesQuestionsIDs() (ids []string) {
	for _, i := range rand.Perm(len(rulesQuestionsOdd)) {
		ids = append(ids, rulesQuestionsWord("")+rulesQuestionsOdd[i]+rulesQuestionsWord(""))
	}
	return ids
}

type rulesQuestionsRef struct {
	Type       string              `json:"type"`
	ID         string              `json:"id"`
	Properties map[string]any      `json:"properties,omitempty"`
	Parents    []rulesQuestionsRef `json:"parents,omitempty"`
}

func (r rulesQuestionsRef) arg() string { return r.Type + "::" + r.ID }

// rulesQuestionsWorld is a ruleset, and a file with people and posts.
type rulesQuestionsWorld struct {
	t             *testing.T
	dir, data     string
	people, posts []rulesQuestionsRef
}

func newRulesQuestionsWorld(t *testing.T, people, posts []rulesQuestionsRef) *rulesQuestionsWorld {
	t.Helper()
	w := &rulesQuestionsWorld{t: t, people: people, posts: posts}
	w.dir, w.data = t.TempDir(), filepath.Join(t.TempDir(), rulesQuestionsWord("data")+".json")
	w.write(filepath.Join(w.dir, "s.cedarschema"), rulesQuestionsSchema)
	w.write(filepath.Join(w.dir, "p.cedar"), rulesQuestionsPolicies)
	all, err := json.Marshal(append(slices.Concat(people, posts), rulesQuestionsRef{Type: "Team", ID: "staff"}))
	if err != nil {
		t.Fatal(err)
	}
	w.write(w.data, string(all))
	return w
}

// someRulesQuestionsWorld has some people and posts, of which nobody knows beforehand who may do what.
func someRulesQuestionsWorld(t *testing.T) *rulesQuestionsWorld {
	var people, posts []rulesQuestionsRef
	ids := rulesQuestionsIDs()
	half := len(ids) / 2
	for i, id := range ids[:half] {
		p := rulesQuestionsRef{Type: "User", ID: id, Properties: map[string]any{}}
		if i == 0 {
			p.Properties["banned"] = true
		}
		if i%3 == 1 {
			p.Parents = []rulesQuestionsRef{{Type: "Team", ID: "staff"}}
		}
		people = append(people, p)
	}
	for i, id := range ids[half:] {
		readers := []string{people[(i+2)%half].ID, people[(i+4)%half].ID}
		posts = append(posts, rulesQuestionsRef{Type: "Post", ID: id,
			Properties: map[string]any{"owner": people[i].ID, "readers": readers, "locked": i%2 == 0}})
	}
	return newRulesQuestionsWorld(t, people, posts)
}

func (w *rulesQuestionsWorld) write(path, content string) {
	w.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// file writes a file of questions.
func (w *rulesQuestionsWorld) file(content string) string {
	w.t.Helper()
	path := filepath.Join(w.t.TempDir(), rulesQuestionsWord("q")+".questions")
	w.write(path, content)
	return path
}

// ask is what flyerbase rules ask says to a question: its answer, or its error.
func (w *rulesQuestionsWorld) ask(who, action, what string) (answer string, err error) {
	w.t.Helper()
	var stdout, stderr bytes.Buffer
	err = rulesCmd([]string{"ask", "-entities", w.data, w.dir, who, action, what}, &stdout, &stderr)
	return strings.TrimSpace(stdout.String()), err
}

// run asks all questions of a file.
func (w *rulesQuestionsWorld) run(file string) (printed string, err error) {
	w.t.Helper()
	var stdout, stderr bytes.Buffer
	err = rulesCmd([]string{"test", "-entities", w.data, w.dir, file}, &stdout, &stderr)
	if stderr.Len() > 0 {
		w.t.Errorf("flyerbase rules test prints to the error output itself:\n%s", stderr.String())
	}
	return stdout.String(), err
}

// rulesQuestionsPlain are words that need no quotes.
var rulesQuestionsPlain = regexp.MustCompile(`^[^\s"#][^\s]*$`)

// rulesQuestionsWritten writes a word as it can stand in a file, in quotes if it needs them, and sometimes if not.
func rulesQuestionsWritten(word string) string {
	style := rand.IntN(5)
	if rulesQuestionsPlain.MatchString(word) && style > 0 {
		return word
	}
	if style == 1 { // each character by its number, some with two of them
		var b strings.Builder
		for _, u := range utf16.Encode([]rune(word)) {
			fmt.Fprintf(&b, `\u%04x`, u)
		}
		return `"` + b.String() + `"`
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(rand.IntN(2) == 0)
	_ = enc.Encode(word)
	if style == 2 {
		return strings.ReplaceAll(strings.TrimSpace(b.String()), "/", `\/`)
	}
	return strings.TrimSpace(b.String())
}

// rulesQuestionsBad is a question that doesn't come out as expected: its line, how that looks in the file, and
// what the line about it says.
type rulesQuestionsBad struct {
	line int
	text string
	said string
}

// want runs the command on a file, and wants these to be the ones that don't come out as expected.
func (w *rulesQuestionsWorld) want(file string, questions int, bad ...rulesQuestionsBad) {
	w.t.Helper()
	printed, err := w.run(file)
	if (err != nil) != (len(bad) > 0) {
		w.t.Errorf("%d of %d questions don't come out as expected, and the error is %v", len(bad), questions, err)
	}
	rest := printed
	for _, b := range bad {
		head := fmt.Sprintf("%s:%d: %s\n", file, b.line, b.text)
		after, ok := strings.CutPrefix(rest, head)
		if !ok {
			w.t.Fatalf("it prints\n%.1500s\nand there, want\n%.1500s", rest, head)
		}
		says, after, _ := strings.Cut(after, "\n")
		if b.said != "" && says != "  "+b.said || !strings.HasPrefix(says, "  ") || strings.TrimSpace(says) == "" {
			w.t.Errorf("of the question\n%.1500s\nit says\n%.1500s\nwant\n  %.1500s", head, says, b.said)
		}
		rest = after
	}
	if want := fmt.Sprintf("%d of %d as expected\n", questions-len(bad), questions); rest != want {
		w.t.Errorf("at the end it prints\n%.1500s\nwant\n%s", rest, want)
	}
}

// expected is what the command says to an answer other than the expected one, or to none. It is "" for the expected one.
func (w *rulesQuestionsWorld) expected(expected, who, action, what string) string {
	w.t.Helper()
	answer, err := w.ask(who, action, what)
	switch {
	case err != nil:
		return fmt.Sprintf("expected %s, got no answer: %v", expected, err)
	case strings.HasPrefix(answer, expected+":"):
		return ""
	}
	return fmt.Sprintf("expected %s, got %s", expected, answer)
}

// Every ruleset is asked as it is: with types, actions, policies and names of its own, teams in teams, values that the
// schema lists, groups of actions, and policies that look at one document after the other.
func TestRulesQuestionsAnyRuleset(t *testing.T) {
	for range 3 {
		kind, id := rulesQuestionsWord, rulesQuestionsWord
		user, team, robot, doc, folder, board := kind("U"), kind("T"), kind("R"), kind("D"), kind("F"), kind("B")
		read, change, use, group := kind("read"), kind("change"), kind("use"), kind("all")
		owner, in, lead, up, level := kind("owner"), kind("in"), kind("lead"), kind("up"), kind("level")
		sync, public := kind("sync "), kind("public")
		least := 2 + rand.IntN(5)
		names := strings.NewReplacer("$USER", user, "$TEAM", team, "$ROBOT", robot, "$DOC", doc, "$FOLDER", folder, "$BOARD", board,
			"$READ", read, "$CHANGE", change, "$USE", use, "$GROUP", group, "$OWNER", owner, "$IN", in, "$LEAD", lead, "$UP", up,
			"$LEVEL", level, "$SYNC", sync, "$PUBLIC", public, "$LEAST", fmt.Sprint(least))
		w := &rulesQuestionsWorld{t: t, dir: t.TempDir(), data: filepath.Join(t.TempDir(), rulesQuestionsWord("data")+".json")}
		w.write(filepath.Join(w.dir, "s.cedarschema"), names.Replace(`
entity $TEAM in [$TEAM];
entity $USER in [$TEAM] = { $LEVEL?: Long };
entity $ROBOT enum ["$SYNC", "other"];
entity $FOLDER = { $LEAD: $USER, $UP?: $FOLDER, $IN: $TEAM };
entity $DOC = { $OWNER: $USER, $IN: $FOLDER };
entity $BOARD enum ["$PUBLIC", "hidden"];
type Asked = { now: datetime };
action $GROUP;
action $READ, $CHANGE in [$GROUP] appliesTo { principal: [$USER, $ROBOT], resource: [$DOC], context: Asked };
action $USE appliesTo { principal: [$USER, $ROBOT], resource: [$BOARD], context: Asked };
`))
		policies := []string{
			`permit (principal is $USER, action, resource is $DOC) when { resource.$OWNER == principal };`,
			`permit (principal, action == Action::"$READ", resource is $DOC) when { resource.$IN.$LEAD == principal };`,
			`permit (principal, action == Action::"$READ", resource is $DOC) when { resource.$IN has $UP && resource.$IN.$UP.$LEAD == principal };`,
			`permit (principal, action in Action::"$GROUP", resource is $DOC) when { principal in resource.$IN.$IN };`,
			`permit (principal == $ROBOT::"$SYNC", action in [Action::"$READ", Action::"$USE"], resource);`,
			`permit (principal is $USER, action == Action::"$USE", resource == $BOARD::"$PUBLIC") when { context.now > datetime("2001-01-01") };`,
			`permit (principal is $USER, action == Action::"$USE", resource) when { principal has $LEVEL && principal.$LEVEL >= $LEAST };`,
			`forbid (principal is $USER, action == Action::"$CHANGE", resource) unless { principal has $LEVEL };`,
		}
		var files [2]strings.Builder
		ids := map[string]bool{}
		for i, p := range policies {
			id := rulesQuestionsWord("p")
			ids[id] = false
			fmt.Fprintf(&files[i%2], "@id(%q) %s\n", id, names.Replace(p))
		}
		w.write(filepath.Join(w.dir, "a.cedar"), files[0].String())
		w.write(filepath.Join(w.dir, "b.cedar"), files[1].String())

		top, middle, low := id("top"), id("middle"), id("low")
		people := []string{id("a"), id("b"), id("c"), id("d"), id("e")}
		upper, lower := id("upper"), id("lower")
		docs := []string{id("x"), id("y")}
		refs := []rulesQuestionsRef{
			{Type: team, ID: top},
			{Type: team, ID: middle, Parents: []rulesQuestionsRef{{Type: team, ID: top}}},
			{Type: team, ID: low, Parents: []rulesQuestionsRef{{Type: team, ID: middle}}},
			{Type: user, ID: people[0], Properties: map[string]any{level: least}},
			{Type: user, ID: people[1]},
			{Type: user, ID: people[2], Properties: map[string]any{level: least - 1}},
			{Type: user, ID: people[3], Properties: map[string]any{level: 0}, Parents: []rulesQuestionsRef{{Type: team, ID: low}}},
			{Type: user, ID: people[4], Parents: []rulesQuestionsRef{{Type: team, ID: middle}}},
			{Type: folder, ID: upper, Properties: map[string]any{lead: people[1], in: middle}},
			{Type: folder, ID: lower, Properties: map[string]any{lead: people[2], up: upper, in: top}},
			{Type: doc, ID: docs[0], Properties: map[string]any{owner: people[0], in: upper}},
			{Type: doc, ID: docs[1], Properties: map[string]any{owner: people[1], in: lower}},
		}
		rand.Shuffle(len(refs), func(i, j int) { refs[i], refs[j] = refs[j], refs[i] })
		all, err := json.Marshal(refs)
		if err != nil {
			t.Fatal(err)
		}
		w.write(w.data, string(all))

		who := []string{robot + "::" + sync, robot + "::other", robot + "::nobody"}
		for _, p := range people {
			who = append(who, user+"::"+p)
		}
		var questions strings.Builder
		var bad []rulesQuestionsBad
		n, yes, no := 0, 0, 0
		for _, q := range [][2]string{
			{read, doc + "::" + docs[0]}, {read, doc + "::" + docs[1]}, {change, doc + "::" + docs[0]}, {change, doc + "::" + docs[1]},
			{use, board + "::" + public}, {use, board + "::hidden"}, {use, board + "::nothing"},
		} {
			for _, p := range who {
				answer, err := w.ask(p, q[0], q[1])
				if unknown := strings.HasSuffix(p, "::nobody") || strings.HasSuffix(q[1], "::nothing"); unknown != (err != nil) {
					t.Fatalf("flyerbase rules ask %s %s %s: %q, %v", p, q[0], q[1], answer, err)
				}
				if strings.HasPrefix(answer, "yes:") {
					yes++
				} else if err == nil {
					no++
				}
				for id := range ids {
					ids[id] = ids[id] || strings.Contains(answer, id)
				}
				for _, expected := range []string{"yes", "no"} {
					n++
					text := fmt.Sprintf("%s %s %s %s", expected, rulesQuestionsWritten(p), q[0], rulesQuestionsWritten(q[1]))
					questions.WriteString(text + "\n")
					if said := w.expected(expected, p, q[0], q[1]); said != "" {
						bad = append(bad, rulesQuestionsBad{line: n, text: text, said: said})
					}
				}
			}
		}
		for id, decided := range ids {
			if !decided {
				t.Fatalf("the policy %s decides nothing here:\n%s%s", id, files[0].String(), files[1].String())
			}
		}
		if yes < 10 || no < 10 {
			t.Fatalf("%d answers are yes and %d no", yes, no)
		}
		w.want(w.file(questions.String()), n, bad...)
	}
}

// Every question gets the answer that flyerbase rules ask gives, whatever is expected.
func TestRulesQuestionsAnswers(t *testing.T) {
	w := someRulesQuestionsWorld(t)
	var right, wrong, all strings.Builder // as expected, some not, and none
	var bad, allBad []rulesQuestionsBad
	n, yes := 0, 0
	for _, p := range w.people {
		for _, post := range w.posts {
			for _, action := range []string{"get", "delete"} {
				answer, err := w.ask(p.arg(), action, post.arg())
				if err != nil {
					t.Fatal(err)
				}
				is, not := "yes", "no"
				if !strings.HasPrefix(answer, "yes") {
					is, not = not, is
				} else {
					yes++
				}
				n++
				q := fmt.Sprintf(" %s %s %s", rulesQuestionsWritten(p.arg()), action, rulesQuestionsWritten(post.arg()))
				right.WriteString(is + q + "\n")
				all.WriteString(not + q + "\n")
				allBad = append(allBad, rulesQuestionsBad{line: n, text: not + q, said: fmt.Sprintf("expected %s, got %s", not, answer)})
				if rand.IntN(3) > 0 {
					wrong.WriteString(is + q + "\n")
					continue
				}
				wrong.WriteString(not + q + "\n")
				bad = append(bad, allBad[len(allBad)-1])
			}
		}
	}
	if yes < 6 || n-yes < 6 {
		t.Fatalf("%d of %d answers are yes", yes, n)
	}
	w.want(w.file(right.String()), n)
	w.want(w.file(wrong.String()), n, bad...)
	w.want(w.file(all.String()), n, allBad...)
}

// rulesQuestionsFew are Bob, who may read a post, Carol, who may not, and Ann, whose it is.
func rulesQuestionsFew(t *testing.T) *rulesQuestionsWorld {
	return newRulesQuestionsWorld(t,
		[]rulesQuestionsRef{{Type: "User", ID: "ann"}, {Type: "User", ID: "bob"}, {Type: "User", ID: "carol"}, {Type: "User", ID: "al b"}},
		[]rulesQuestionsRef{
			{Type: "Post", ID: "shared", Properties: map[string]any{"owner": "ann", "readers": []string{"bob"}, "locked": true}},
			{Type: "Post", ID: "a#1", Properties: map[string]any{"owner": "ann", "readers": []string{"al b"}, "locked": false}},
			{Type: "Post", ID: "broken", Properties: map[string]any{"owner": "ann", "readers": "bob", "locked": false}},
		})
}

// The file can have empty lines and comments, and each line keeps its number.
func TestRulesQuestionsLines(t *testing.T) {
	w := rulesQuestionsFew(t)
	long := strings.Repeat("x", 3_000_000+rand.IntN(1000))
	lines := []string{
		"# who may read what",
		"",
		"yes User::bob get Post::shared",
		"   \t ",
		"\t  # yes User::carol get Post::shared",
		"#no User::bob get Post::shared",
		"  no \t User::carol   get\tPost::shared  \t",
		"yes User::ann delete Post::shared # it is locked",
		`no "User::al b" get Post::a#1`,
		"# " + long,
		"no User::bob get Post::shared #",
		`yes "User::ann" "delete" "Post::a\u00231"#`,
		`yes "User::ann" "delete" "Post::a\u00231" #"`,
		"yes User::bob get Post::shared",
		"yes User::bob get Post::shared",
		"no User::bob get Post::shared",
	}
	bad := []rulesQuestionsBad{{line: 12, text: lines[11]}}
	for line, q := range map[int][4]string{
		8:  {"yes", "User::ann", "delete", "Post::shared"},
		9:  {"no", "User::al b", "get", "Post::a#1"},
		11: {"no", "User::bob", "get", "Post::shared"},
		16: {"no", "User::bob", "get", "Post::shared"},
	} {
		answer, err := w.ask(q[1], q[2], q[3])
		if err != nil {
			t.Fatal(err)
		}
		bad = append(bad, rulesQuestionsBad{line: line, text: strings.TrimSpace(lines[line-1]), said: "expected " + q[0] + ", got " + answer})
	}
	slices.SortFunc(bad, func(a, b rulesQuestionsBad) int { return a.line - b.line })
	for _, end := range []string{"\n", "\r\n", ""} {
		sep := "\n"
		if end == "\r\n" {
			sep = end
		}
		w.want(w.file(strings.Join(lines, sep)+end), 10, bad...)
	}
}

// A line may be of any length, whatever makes it long.
func TestRulesQuestionsLongLines(t *testing.T) {
	w := rulesQuestionsFew(t)
	size := 3_000_000 + rand.IntN(1000)
	spaces, name := strings.Repeat(" ", size), strings.Repeat("n", size)
	lines := []string{
		"no User::carol get Post::shared",
		spaces + "yes User::bob get Post::shared",
		"yes User::bob" + spaces + "get Post::shared" + spaces,
		"yes User::bob get Post::shared # " + name,
		"no User::bob get Post::shared # " + name,
		"no User::" + name + " get Post::shared",
		`yes "User::` + name + `" get Post::shared`,
		"yes User::bob get Post::shared " + name,
		"no User::carol get Post::shared",
	}
	w.want(w.file(strings.Join(lines, "\n")), len(lines),
		rulesQuestionsBad{line: 5, text: lines[4], said: w.expected("no", "User::bob", "get", "Post::shared")},
		rulesQuestionsBad{line: 6, text: lines[5], said: w.expected("no", "User::"+name, "get", "Post::shared")},
		rulesQuestionsBad{line: 7, text: lines[6], said: w.expected("yes", "User::"+name, "get", "Post::shared")},
		rulesQuestionsBad{line: 8, text: lines[7]})
}

// A word in double quotes is a JSON string, whatever is in it, and nothing else is one.
func TestRulesQuestionsQuotes(t *testing.T) {
	odd := []string{"al b", "a/b", "🎷 jazz", "é", "tab\there", `quo"te`, `back\slash`, "a # b", "#", "# x", "new\nline", "<b>&", "ends\\"}
	var people []rulesQuestionsRef
	for _, id := range append(odd, "bob") {
		people = append(people, rulesQuestionsRef{Type: "User", ID: id})
	}
	w := newRulesQuestionsWorld(t, people, []rulesQuestionsRef{
		{Type: "Post", ID: "all", Properties: map[string]any{"owner": "bob", "readers": odd, "locked": false}},
		{Type: "Post", ID: "none", Properties: map[string]any{"owner": "bob", "readers": []string{}, "locked": false}},
	})
	var lines []string
	var bad []rulesQuestionsBad
	n := 0
	for word, id := range map[string]string{
		`"User::al b"`: "al b", `"User::al\u0020b"`: "al b", `"\u0055ser::al b"`: "al b",
		`"User::a\/b"`: "a/b", `"User::a/b"`: "a/b", `User::a/b`: "a/b", `"User::a\u002Fb"`: "a/b",
		`"User::\ud83c\udfb7 jazz"`: "🎷 jazz", `"User::\uD83C\uDFB7 jazz"`: "🎷 jazz", `"User::🎷 jazz"`: "🎷 jazz",
		`"User::\u00e9"`: "é", `"User::é"`: "é", `User::é`: "é",
		`"User::tab\there"`: "tab\there", `"User::tab\u0009here"`: "tab\there",
		`"User::quo\"te"`: `quo"te`, `"User::quo\u0022te"`: `quo"te`, `User::quo"te`: `quo"te`,
		`"User::back\\slash"`: `back\slash`, `User::back\slash`: `back\slash`, `"User::ends\\"`: "ends\\",
		`"User::a # b"`: "a # b", `"User::#"`: "#", `User::#`: "#", `"User::# x"`: "# x",
		`"User::new\nline"`: "new\nline", `"User::\u003cb\u003e\u0026"`: "<b>&", `"User::<b>&"`: "<b>&",
	} {
		for _, form := range []string{"%s %s get Post::%s", `"%s" %s "get" "Post::%s"`, "%s\t%s\tget\tPost::%s # as it is"} {
			lines = append(lines, fmt.Sprintf(form, "yes", word, "all"), fmt.Sprintf(form, "no", word, "none"), fmt.Sprintf(form, "yes", word, "none"))
			n += 3
			bad = append(bad, rulesQuestionsBad{line: n, text: lines[n-1], said: w.expected("yes", "User::"+id, "get", "Post::none")})
		}
	}
	for _, line := range []string{ // no questions
		`yes "User::a\x2fb" get Post::all`, `yes "User::a\057b" get Post::all`, `yes "User::\U0001F3B7 jazz" get Post::all`, `yes "User::quo\'te" get Post::all`,
		"yes \"User::tab\there\" get Post::all", `yes "User::a\u2fb" get Post::all`, `yes "User::a\ b" get Post::all`, `yes "User::ends\" get Post::all`,
		`"#" yes User::bob get Post::all`, `"#"`, `"# yes User::bob get Post::all"`, `"#yes" User::bob get Post::all`, `yes User::bob get "#" Post::all`,
		`yes User::bob get Post::all "#"`, `yes User::bob get "" Post::all`, `""`, `"" User::bob get Post::all`, `"yes User::bob get Post::all"`,
		`yes "User::bob"get Post::all`, `yes "User::bob"" get Post::all`,
	} {
		lines = append(lines, line)
		n++
		bad = append(bad, rulesQuestionsBad{line: n, text: line})
	}
	for line, q := range map[string][4]string{ // questions without an answer
		`yes User::bob get "#Post::all"`: {"yes", "User::bob", "get", "#Post::all"},
		`no "#" get Post::all`:           {"no", "#", "get", "Post::all"},
		`no User::bob "#get" Post::all`:  {"no", "User::bob", "#get", "Post::all"},
		`no "" get Post::all`:            {"no", "", "get", "Post::all"},
		`no 'User::bob' get Post::all`:   {"no", "'User::bob'", "get", "Post::all"},
	} {
		lines = append(lines, line)
		n++
		bad = append(bad, rulesQuestionsBad{line: n, text: line, said: w.expected(q[0], q[1], q[2], q[3])})
	}
	w.want(w.file(strings.Join(lines, "\n")+"\n"), n, bad...)
	for _, b := range bad { // each alone, since a line that isn't seen at all leaves no question
		if b.said == "" {
			w.want(w.file(b.text), 1, rulesQuestionsBad{line: 1, text: b.text})
		}
	}
}

// What can't be answered has failed, whatever was expected, and what comes after it is still asked.
func TestRulesQuestionsWithoutAnswer(t *testing.T) {
	w := rulesQuestionsFew(t)
	nobody := rulesQuestionsWord("Nobody")
	for _, q := range []struct{ who, action, what string }{
		{"User::" + nobody, "get", "Post::shared"},
		{"User::bob", "get", "Post::" + nobody},
		{"User::bob", nobody, "Post::shared"},
		{nobody + "::bob", "get", "Post::shared"},
		{"User::bob", "get", nobody + "::shared"},
		{nobody, "get", "Post::shared"},
		{"User::Bob", "get", "Post::shared"},
		{"User::bob", "Get", "Post::shared"},
		{"Post::shared", "get", "Post::shared"},                              // the action isn't for these
		{"User::bob", "count", "Post::shared"},                               // it needs to know more than the time
		{"User::bob", "get", "Post::broken"},                                 // its readers are no list
		{"User::" + nobody, "get", "Post::" + rulesQuestionsWord("nothing")}, // both
		{"User::" + nobody, nobody, nobody + "::" + nobody},
	} {
		if answer, err := w.ask(q.who, q.action, q.what); err == nil {
			t.Fatalf("flyerbase rules ask %s %s %s says %q", q.who, q.action, q.what, answer)
		}
		for _, expected := range []string{"yes", "no"} {
			line := fmt.Sprintf("%s %s %s %s", expected, q.who, q.action, q.what)
			w.want(w.file("no User::carol get Post::shared\n"+line+"\nyes User::bob get Post::shared\n"), 3,
				rulesQuestionsBad{line: 2, text: line, said: w.expected(expected, q.who, q.action, q.what)})
			w.want(w.file(line+"\n"), 1, rulesQuestionsBad{line: 1, text: line, said: w.expected(expected, q.who, q.action, q.what)})
		}
	}
	for _, line := range []string{
		"yes", "no", "User::bob get Post::shared", "yes User::bob get", "yes User::bob Post::shared", "no User::bob get Post::summer party",
		"maybe User::bob get Post::shared", "maybe User::carol get Post::shared", "yes, User::bob get Post::shared", "not User::carol get Post::shared",
		"yes: User::bob get Post::shared", "! User::bob get Post::shared", "yes User::bob get # Post::shared",
		`yes "User::bob get Post::shared`, `yes "User::bob" get "Post::shared\q"`, "yes yes User::bob get Post::shared", "yes User::bob get Post::shared Post::shared",
	} {
		w.want(w.file("no User::carol get Post::shared\n\n"+line+"\nyes User::bob get Post::shared\nno User::bob get Post::a#1"), 4,
			rulesQuestionsBad{line: 3, text: line})
		w.want(w.file(line), 1, rulesQuestionsBad{line: 1, text: line})
	}
}

// Without any question, or if a file can't be read, there is an error and nothing else.
func TestRulesQuestionsRefuses(t *testing.T) {
	w := rulesQuestionsFew(t)
	good := w.file("yes User::bob get Post::shared\n")
	w.want(good, 1)
	broken := t.TempDir()
	w.write(filepath.Join(broken, "s.cedarschema"), rulesQuestionsSchema)
	w.write(filepath.Join(broken, "p.cedar"), `@id("x") permit (principal, action, resource) when { resource.nothing };`)
	notJSON, missing := w.file("{"), filepath.Join(t.TempDir(), "missing")
	for what, args := range map[string][]string{
		"an empty file":            {"-entities", w.data, w.dir, w.file("")},
		"only empty lines":         {"-entities", w.data, w.dir, w.file("\n \n\t\r\n")},
		"only comments":            {"-entities", w.data, w.dir, w.file("# yes User::bob get Post::shared\n\n  #")},
		"no file with questions":   {"-entities", w.data, w.dir, missing},
		"a directory of questions": {"-entities", w.data, w.dir, t.TempDir()},
		"no ruleset":               {"-entities", w.data, missing, good},
		"a broken ruleset":         {"-entities", w.data, broken, good},
		"no data":                  {"-entities", missing, w.dir, good},
		"data that is no JSON":     {"-entities", notJSON, w.dir, good},
		"no -entities":             {w.dir, good},
		"no questions named":       {"-entities", w.data, w.dir},
		"nothing":                  {},
		"one too many":             {"-entities", w.data, w.dir, good, good},
		"a flag that isn't there":  {"-entities", w.data, "-entity", "x", w.dir, good},
	} {
		var stdout, stderr bytes.Buffer
		if err := rulesCmd(append([]string{"test"}, args...), &stdout, &stderr); err == nil || stdout.Len() > 0 {
			t.Errorf("with %s: the error %v, and it prints %q, want an error and nothing", what, err, stdout.String())
		}
	}
}

// rulesQuestionsProgram runs flyerbase rules as a program of its own.
func rulesQuestionsProgram(t *testing.T, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, append([]string{"rules"}, args...)...)
	cmd.Env = append(os.Environ(), rulesQuestionsEnv+"=1", "GORACE=atexit_sleep_ms=0")
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// TestRulesQuestionsDemo shows a build that goes on, and one that stops. It also looks at the help and the docs.
func TestRulesQuestionsDemo(t *testing.T) {
	w := rulesQuestionsFew(t)
	t.Chdir(filepath.Dir(w.data))
	w.write("posts.questions", "# who may read the shared post\nyes User::bob   get Post::shared\nno  User::carol get Post::shared\n")
	fmt.Print("$ cat posts.questions\n# who may read the shared post\nyes User::bob   get Post::shared\nno  User::carol get Post::shared\n")
	args := []string{"test", "-entities", filepath.Base(w.data), w.dir, "posts.questions"}
	out, errs, exit := rulesQuestionsProgram(t, args...)
	fmt.Printf("$ flyerbase rules test -entities data.json rules/ posts.questions\n%s%s", out, errs)
	if out != "2 of 2 as expected\n" || errs != "" || exit != 0 {
		t.Fatalf("it prints %q and %q, and exits with %d", out, errs, exit)
	}
	w.write("posts.questions", "# who may read the shared post\nno  User::bob   get Post::shared\nno  User::carl  get Post::shared\nno  User::carol get Post::shared\n")
	fmt.Println("Now somebody expects that Bob may not, and misspells Carol:")
	out, errs, exit = rulesQuestionsProgram(t, args...)
	fmt.Printf("$ flyerbase rules test -entities data.json rules/ posts.questions\n%s%s", strings.ReplaceAll(out, filepath.Base(w.data), "data.json"), errs)
	answer, _ := w.ask("User::bob", "get", "Post::shared")
	if !strings.HasPrefix(out, "posts.questions:2: no  User::bob   get Post::shared\n  expected no, got "+answer+"\nposts.questions:3: no  User::carl  get Post::shared\n  expected no, got no answer: ") ||
		!strings.HasSuffix(out, "\n1 of 3 as expected\n") || !strings.HasPrefix(errs, "flyerbase rules: ") || exit != 1 {
		t.Errorf("it prints\n%s%s and exits with %d", out, errs, exit)
	}

	if out, errs, _ := rulesQuestionsProgram(t, "-h"); !strings.Contains(out+errs, "flyerbase rules test ") {
		t.Errorf("flyerbase rules -h doesn't name the command:\n%s%s", out, errs)
	}
}

// The docs show the command, and a file with questions of both kinds.
func TestRulesQuestionsDocs(t *testing.T) {
	page, err := os.ReadFile("../../docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	shown, printed := false, false
	for i, block := range strings.Split(string(page), "```") {
		if i%2 == 1 {
			shown = shown || regexp.MustCompile(`(?m)^\s*(\$ )?flyerbase rules test -entities \S+ \S+ \S+\s*$`).MatchString(block)
			printed = printed || regexp.MustCompile(`(?m)^\S+:\d+: (yes|no) .*\n  expected (yes|no), got .+\n(.*\n)*\d+ of \d+ as expected$`).MatchString(block)
		}
	}
	if !shown {
		t.Error("docs/rules.md doesn't show flyerbase rules test -entities with a file, a directory and questions")
	}
	if !printed {
		t.Error("docs/rules.md doesn't show what the command prints about an answer that isn't the expected one")
	}
	for i, block := range strings.Split(string(page), "```") {
		if i%2 == 1 && regexp.MustCompile(`(?m)^\s*yes\s+\S+::.*\s\S+::`).MatchString(block) && regexp.MustCompile(`(?m)^\s*no\s+\S+::.*\s\S+::`).MatchString(block) {
			return
		}
	}
	t.Error("docs/rules.md has no example of a file with questions, of which one expects yes and one no")
}
