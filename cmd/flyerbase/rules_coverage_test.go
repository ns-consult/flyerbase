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
)

const rulesCoverageSchema = `
entity User;
entity Post = { size: Long, open: Bool };
type Asked = { now: datetime };
action get, delete appliesTo { principal: [User], resource: [Post], context: Asked };
`

// rulesCoveragePolicy is a policy about some people, one action and some posts.
type rulesCoveragePolicy struct {
	name          string // as rules ask names it
	forbid        bool
	people, posts []string
	action        string
}

func (p rulesCoveragePolicy) about(who, action, what string) bool {
	return slices.Contains(p.people, who) && p.action == action && slices.Contains(p.posts, what)
}

func (p rulesCoveragePolicy) cedar() string {
	var people, posts []string
	for _, id := range p.people {
		people = append(people, "principal == User::"+rulesCoverageCedar(id))
	}
	for _, id := range p.posts {
		posts = append(posts, "resource == Post::"+rulesCoverageCedar(id))
	}
	return fmt.Sprintf("%s (principal, action == Action::%q, resource) when { (%s) && (%s) };\n", map[bool]string{true: "forbid", false: "permit"}[p.forbid],
		p.action, strings.Join(people, " || "), strings.Join(posts, " || "))
}

// rulesCoverageWorld is a ruleset, a file with people and posts, and one with questions.
type rulesCoverageWorld struct {
	t                   *testing.T
	dir, data, file     string
	people, posts       []string
	policies            []rulesCoveragePolicy
	line, asked, failed int
	touched             map[string]bool
	questions, reported strings.Builder
}

func newRulesCoverageWorld(t *testing.T) *rulesCoverageWorld {
	t.Helper()
	w := &rulesCoverageWorld{t: t, dir: t.TempDir(), data: filepath.Join(t.TempDir(), rulesQuestionsWord("data")+".json"),
		file: filepath.Join(t.TempDir(), rulesQuestionsWord("q ")+".questions"), touched: map[string]bool{}}
	var refs []map[string]any
	ids := rulesQuestionsIDs() // some need quotes
	for i := range 6 {
		w.people, w.posts = append(w.people, ids[i]), append(w.posts, ids[6+i])
		refs = append(refs, map[string]any{"type": "User", "id": w.people[i]},
			map[string]any{"type": "Post", "id": w.posts[i], "properties": map[string]any{"size": i, "open": i%2 == 0}})
	}
	all, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	w.write(w.data, string(all))
	w.write(filepath.Join(w.dir, "schema.cedarschema"), rulesCoverageSchema)
	return w
}

func (w *rulesCoverageWorld) write(path, content string) {
	w.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// some makes up policies, in a few files. Some have a name, which can look like anything, and some have none.
func (w *rulesCoverageWorld) some(n int) {
	w.t.Helper()
	files, count := make([]strings.Builder, 1+rand.IntN(3)), map[int]int{}
	begin, last := rulesQuestionsWord("rules"), ""
	for i := range n {
		at := rand.IntN(len(files))
		p := rulesCoveragePolicy{forbid: rand.IntN(3) == 0, action: []string{"get", "delete"}[rand.IntN(2)],
			people: w.people[rand.IntN(3):][:1+rand.IntN(3)], posts: w.posts[rand.IntN(3):][:1+rand.IntN(3)]}
		id := ""
		switch i % 4 {
		case 1: // it has the name that Cedar gives it
			p.name = fmt.Sprintf("%s%d:policy%d", begin, at, count[at])
		case 3: // it begins like the one before it
			p.name = last + "x"
		default:
			p.name = rulesQuestionsWord("p") + rulesQuestionsOdd[rand.IntN(len(rulesQuestionsOdd))] + rulesQuestionsWord("")
		}
		if i%4 != 1 {
			last, id = p.name, "@id("+rulesCoverageCedar(p.name)+") "
		}
		count[at]++
		files[at].WriteString(id + p.cedar())
		w.policies = append(w.policies, p)
	}
	for i := range files {
		w.write(filepath.Join(w.dir, fmt.Sprintf("%s%d.cedar", begin, i)), files[i].String())
	}
}

// rulesCoverageCedar writes a text as Cedar has it.
func rulesCoverageCedar(s string) string {
	var b strings.Builder
	for _, r := range s {
		fmt.Fprintf(&b, `\u{%x}`, r)
	}
	return `"` + b.String() + `"`
}

// decide is the answer to a question, and the names of the policies that it comes from.
func (w *rulesCoverageWorld) decide(who, action, what string) (yes bool, by []string) {
	var permits, forbids []string
	for _, p := range w.policies {
		switch {
		case !p.about(who, action, what):
		case p.forbid:
			forbids = append(forbids, p.name)
		default:
			permits = append(permits, p.name)
		}
	}
	if len(forbids) > 0 {
		return false, forbids
	}
	return len(permits) > 0, permits
}

// ask adds a question to the file, with the answer that is right or with the other one.
func (w *rulesCoverageWorld) ask(who, action, what string, right bool) {
	w.t.Helper()
	yes, by := w.decide(who, action, what)
	var stdout, stderr bytes.Buffer
	if err := rulesCmd([]string{"ask", "-entities", w.data, w.dir, "User::" + who, action, "Post::" + what}, &stdout, &stderr); err != nil {
		w.t.Fatal(err)
	}
	expected := map[bool]string{true: "yes", false: "no"}[yes == right]
	question := fmt.Sprintf("%s %s %s %s", expected, rulesQuestionsWritten("User::"+who), rulesQuestionsWritten(action), rulesQuestionsWritten("Post::"+what))
	if right {
		for _, name := range by {
			w.touched[name] = true
		}
		w.good(question)
		return
	}
	w.bad(question, fmt.Sprintf("expected %s, got %s", expected, strings.TrimSpace(stdout.String())))
}

func (w *rulesCoverageWorld) good(question string) {
	w.asked++
	w.other(question)
}

// other adds a line that needn't be a question.
func (w *rulesCoverageWorld) other(text string) {
	w.line++
	w.questions.WriteString(strings.Repeat(" ", rand.IntN(3)) + text + strings.Repeat("\t", rand.IntN(2)) + "\n")
}

// odd adds a line that asks nothing about a question that could be asked. Some are fine and some aren't.
func (w *rulesCoverageWorld) odd(who, action, what string) {
	u, p := rulesQuestionsWritten("User::"+who), rulesQuestionsWritten("Post::"+what)
	const words = "not a question: it has %d words, not yes or no, WHO, ACTION and WHAT. One with a space in it goes in double quotes"
	for i, n := range rand.Perm(7) {
		switch n {
		case 0:
			w.other("")
		case 1:
			w.other("# yes " + u + " " + action + " " + p)
		case 2:
			w.bad("maybe "+u+" "+action+" "+p, "not a question: it doesn't begin with yes or no")
		case 3:
			w.bad("yes "+u+" "+action, fmt.Sprintf(words, 3))
		case 4:
			w.bad("no "+u+" "+action+" "+p+" "+p+" # five", fmt.Sprintf(words, 5))
		case 5:
			w.bad(`yes "User::`+rulesQuestionsWord("")+" "+action, "not a question: a double quote has no other at the end of its word")
		}
		if i > 3 {
			return
		}
	}
}

// bad adds a question that doesn't come out as expected, and what is said about it.
func (w *rulesCoverageWorld) bad(question, said string) {
	w.good(question)
	w.failed++
	fmt.Fprintf(&w.reported, "%s:%d: %s\n  %s\n", w.file, w.line, question, said)
}

// report is what the command prints without -coverage, and with it.
func (w *rulesCoverageWorld) report() (without, with string) {
	without = fmt.Sprintf("%s%d of %d as expected\n", w.reported.String(), w.asked-w.failed, w.asked)
	var missed []string
	for _, p := range w.policies {
		if !w.touched[p.name] {
			missed = append(missed, p.name)
		}
	}
	slices.Sort(missed)
	with = without + fmt.Sprintf("%d of %d policies decided an answer", len(w.policies)-len(missed), len(w.policies))
	if len(missed) > 0 {
		with += ", not these:"
	}
	for _, name := range missed {
		with += "\n  " + strconv.Quote(name)
	}
	return without, with + "\n"
}

// run asks the questions, with these flags too.
func (w *rulesCoverageWorld) run(flags ...string) (stdout, stderr string, err error) {
	w.t.Helper()
	file := w.questions.String()
	if rand.IntN(3) == 0 { // as an editor on Windows writes it
		file = "\ufeff" + strings.ReplaceAll(file, "\n", "\r\n")
	}
	w.write(w.file, file)
	args := append([]string{"-entities", w.data}, flags...)
	if rand.IntN(2) == 0 {
		args = append(slices.Clone(flags), "-entities", w.data)
	}
	var out, errs bytes.Buffer
	err = rulesCmd(slices.Concat([]string{"test"}, args, []string{w.dir, w.file}), &out, &errs)
	return out.String(), errs.String(), err
}

// want wants this to be printed, and an error or none.
func (w *rulesCoverageWorld) want(printed string, fails bool, flags ...string) {
	w.t.Helper()
	stdout, stderr, err := w.run(flags...)
	if stdout != printed {
		w.t.Errorf("with %q it prints\n%.3000s\nwant\n%.3000s", flags, stdout, printed)
	}
	if (err != nil) != fails || stderr != "" {
		w.t.Errorf("with %q, want an error: %v, and got: %v\n%s", flags, fails, err, stderr)
	}
}

// Every policy that decided no answer is named, of any ruleset, and the others are counted.
func TestRulesCoverageAnyRuleset(t *testing.T) {
	for i := range 10 {
		w := newRulesCoverageWorld(t)
		w.some(1 + rand.IntN(4) + 4*i)
		for j := range 1 + rand.IntN(4*(i+1)) {
			w.ask(w.people[rand.IntN(6)], []string{"get", "delete"}[rand.IntN(2)], w.posts[rand.IntN(6)], i%2 == 0 || j%3 > 0)
			if i%2 > 0 && j%4 == 0 {
				w.odd(w.people[rand.IntN(6)], []string{"get", "delete"}[rand.IntN(2)], w.posts[rand.IntN(6)])
			}
		}
		without, with := w.report()
		w.want(with, w.failed > 0, []string{"-coverage", "--coverage", "-coverage=true"}[i%3])
		w.want(without, w.failed > 0)
		w.want(without, w.failed > 0, "-coverage=false")
		w.want(with, w.failed > 0, "-coverage", "-min-coverage", "0")
		// All questions, each with the right answer.
		w.questions.Reset()
		w.reported.Reset()
		w.line, w.asked, w.failed = 0, 0, 0
		clear(w.touched)
		for _, who := range w.people {
			for _, what := range w.posts {
				w.ask(who, "get", what, true)
				w.ask(who, "delete", what, true)
			}
		}
		without, with = w.report()
		w.want(with, false, "-coverage")
		w.want(without, false)
	}
}

// Only an answer that was the expected one counts, a yes or a no, and it counts for all policies that it comes from.
func TestRulesCoverageCounts(t *testing.T) {
	for range 3 {
		w := newRulesCoverageWorld(t)
		about := func(who, what int, forbid bool) (name string) {
			p := rulesCoveragePolicy{name: rulesQuestionsWord("p"), forbid: forbid, people: w.people[who:][:1], posts: w.posts[what:][:1], action: "get"}
			w.policies = append(w.policies, p)
			return p.name
		}
		both, too, shut, shutToo, under := about(0, 0, false), about(0, 0, false), about(1, 1, true), about(1, 1, true), about(1, 1, false)
		wrongYes, wrongNo, twice := about(2, 2, false), about(3, 3, true), about(4, 4, false)
		about(5, 5, false) // nobody asks
		var policies strings.Builder
		for _, p := range w.policies {
			policies.WriteString("@id(\"" + p.name + "\") " + p.cedar())
		}
		// A forbid that can't be worked out forbids, and a permit that can't doesn't permit.
		broken, silent := rulesQuestionsWord("p"), rulesQuestionsWord("p")
		const add = `(principal, action == Action::"delete", resource) when { resource.size + 9223372036854775807 > 0 };`
		fmt.Fprintf(&policies, "@id(%q) forbid %s\n@id(%q) permit %s\n", broken, add, silent, add)
		w.policies = append(w.policies, rulesCoveragePolicy{name: broken}, rulesCoveragePolicy{name: silent})
		w.write(filepath.Join(w.dir, "policies.cedar"), policies.String())

		u, p := func(i int) string { return rulesQuestionsWritten("User::" + w.people[i]) }, func(i int) string { return rulesQuestionsWritten("Post::" + w.posts[i]) }
		check := func(touched ...string) {
			t.Helper()
			w.touched = map[string]bool{}
			for _, name := range touched {
				w.touched[name] = true
			}
			without, with := w.report()
			w.want(with, w.failed > 0, "-coverage")
			w.want(without, w.failed > 0)
		}
		w.good("no " + u(0) + " get " + p(1)) // no policy says so
		check()
		w.good("yes " + u(0) + " get " + p(0))
		check(both, too)
		w.good("no " + u(1) + " get " + p(1) + " # and what " + under + " allows is of no use")
		check(both, too, shut, shutToo)
		w.good("no " + u(3) + " delete " + p(3))
		check(both, too, shut, shutToo, broken)
		w.bad("no "+u(2)+" get "+p(2), fmt.Sprintf(`expected no, got yes: "%s" allows it`, wrongYes))
		w.bad("yes "+u(3)+" get "+p(3), fmt.Sprintf(`expected yes, got no: "%s" forbids it`, wrongNo))
		check(both, too, shut, shutToo, broken)
		who := rulesQuestionsWord("nobody")
		w.bad("no User::"+who+" get "+p(4), fmt.Sprintf(`expected no, got no answer: %s has no "User::%s"`, w.data, who))
		check(both, too, shut, shutToo, broken)
		w.odd(w.people[4], "get", w.posts[4]) // a line that isn't a question touches nothing
		check(both, too, shut, shutToo, broken)
		// The same question, with the wrong answer before and after the right one.
		w.bad("no "+u(4)+" get "+p(4), fmt.Sprintf(`expected no, got yes: "%s" allows it`, twice))
		w.good("yes " + u(4) + " get " + p(4))
		w.bad("no "+u(4)+" get "+p(4), fmt.Sprintf(`expected no, got yes: "%s" allows it`, twice))
		check(both, too, shut, shutToo, broken, twice)
	}
}

// A name can have anything in it, also what stands between two names. The order is the one of the names, not of how
// they are printed.
func TestRulesCoverageNames(t *testing.T) {
	for range 2 {
		w := newRulesCoverageWorld(t)
		b := rulesQuestionsWord("p")
		names := []string{b}
		for _, end := range []string{
			" and " + b, `" and "` + b, " allows it", `" allows it`, ` and "`, " all", "!", "\x01", "\t", "\n", "\x7f", `"`, `\`, "#", ",", "10", "2", "Z", "a", "_",
			"é", "É", "z", "\u2028", "\ufeff", "🎷", ":policy1", "",
		} {
			names = append(names, b+rulesQuestionsWord("-")+end, b+end+"x")
		}
		var policies strings.Builder
		for i, at := range rand.Perm(len(names)) { // two or more for each question
			p := rulesCoveragePolicy{name: names[at], people: w.people[i%6:][:1], posts: w.posts[i/6%4:][:1], action: "get", forbid: i/6%4 == 3}
			w.policies = append(w.policies, p)
			policies.WriteString("@id(" + rulesCoverageCedar(p.name) + ") " + p.cedar())
		}
		w.write(filepath.Join(w.dir, "policies.cedar"), policies.String())
		w.ask(w.people[0], "get", w.posts[5], true) // no policy is about it
		for _, i := range append([]int{-1}, rand.Perm(24)...) {
			if i >= 0 {
				w.ask(w.people[i%6], "get", w.posts[i/6], true)
			}
			if i < 0 || i%3 == 0 {
				_, with := w.report()
				w.want(with, false, "-coverage")
			}
		}
		without, with := w.report()
		w.want(with, false, "-coverage", "-min-coverage", "100")
		w.want(without, false, "-min-coverage", "100")
	}
}

// rulesCoverageOf has this many policies, and questions that come out as expected and touch some of them, each more
// than once. Some of the policies forbid something, and some have no name of their own.
func rulesCoverageOf(t *testing.T, all, touched int) *rulesCoverageWorld {
	t.Helper()
	w := newRulesCoverageWorld(t)
	var policies strings.Builder
	for i := range all {
		p := rulesCoveragePolicy{name: rulesQuestionsWord("p"), action: "get", people: w.people[:2], posts: w.posts[:1]}
		id := "@id(\"" + p.name + "\") "
		if i%4 == 1 {
			p.name, id = fmt.Sprintf("policies:policy%d", i), ""
		}
		switch {
		case i >= touched:
			p.posts = w.posts[1:2]
		case i%3 == 2:
			p.forbid, p.posts = true, w.posts[2:3]
		}
		w.policies = append(w.policies, p)
		policies.WriteString(id + p.cedar())
	}
	w.write(filepath.Join(w.dir, "policies.cedar"), policies.String())
	for i := range 4 + rand.IntN(3) {
		w.ask(w.people[i%2], "get", w.posts[0], true)
		w.ask(w.people[i%2], "get", w.posts[2], true)
	}
	w.ask(w.people[3], "get", w.posts[1], true)
	return w
}

// -min-coverage wants this percentage of the policies, and prints nothing else.
func TestRulesCoverageMin(t *testing.T) {
	for _, c := range []struct {
		all, touched  int
		enough, short []string
	}{
		{1, 0, []string{"0"}, []string{"1", "0.5", "100"}},
		{1, 1, []string{"0", "80", "100"}, nil},
		{2, 1, []string{"49", "50", "50.0"}, []string{"51", "50.5", "100"}},
		{3, 1, []string{"33", "33.3333"}, []string{"34", "33.5", "33.3334"}},
		{3, 2, []string{"66", "66.6", "66.65", "66.666666"}, []string{"67", "66.7", "66.67", "66.666667"}},
		{4, 3, []string{"74.9", "75"}, []string{"76", "75.1"}},
		{5, 4, []string{"80", "7.9e1"}, []string{"81", "100"}},
		{7, 5, []string{"71"}, []string{"72", "71.5"}},
		{16, 15, []string{"93.7", "93.75"}, []string{"94", "93.76", "93.751"}},
		{25, 7, []string{"28"}, []string{"29", "28.5"}},
		{50, 29, []string{"58", "9"}, []string{"59"}},
		{80, 51, []string{"63.7", "63.75"}, []string{"63.76", "64"}},
		{125, 11, []string{"8.8"}, []string{"8.81", "9"}},
		{200, 199, []string{"99", "99.5"}, []string{"99.6", "100"}},
		{200, 1, []string{"0", "0.5"}, []string{"1", "0.6"}},
	} {
		w := rulesCoverageOf(t, c.all, c.touched)
		without, with := w.report()
		for i, least := range slices.Concat(c.enough, c.short) {
			fails := i >= len(c.enough)
			w.want(without, fails, []string{"-min-coverage", "--min-coverage"}[i%2], least)
			w.want(with, fails, "-coverage", "-min-coverage="+least)
		}
		if len(c.short) == 0 {
			continue
		}
		// The error says what is missing.
		if _, _, err := w.run("-min-coverage", c.short[0]); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d of %d policies", c.touched, c.all)) || !strings.Contains(err.Error(), c.short[0]) {
			t.Errorf("want an error that says %d of %d policies and %s, and got %v", c.touched, c.all, c.short[0], err)
		}
	}
	// A failed question is an error, whatever the coverage is.
	n := 1 + rand.IntN(3)
	w := rulesCoverageOf(t, n, n)
	w.ask(w.people[0], "get", w.posts[0], false)
	without, with := w.report()
	w.want(without, true, "-min-coverage", "0")
	w.want(with, true, "-coverage", "-min-coverage", "0")
	w.want(without, true, "-min-coverage", "100")
	// Where there is no policy, none is missed.
	w = rulesCoverageOf(t, 0, 0)
	w.want(fmt.Sprintf("%d of %[1]d as expected\n", w.asked), false, "-min-coverage", "100")
	w.want(fmt.Sprintf("%d of %[1]d as expected\n0 of 0 policies decided an answer\n", w.asked), false, "-coverage")
}

// Anything but 0 to 100 is refused, and what was an error before is one still.
func TestRulesCoverageRefuses(t *testing.T) {
	w := rulesCoverageOf(t, 2, 2)
	_, with := w.report()
	w.want(with, false, "-coverage", "-min-coverage", "100")
	refused := func(why string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if err := rulesCmd(args, &stdout, &stderr); err == nil || stdout.Len() > 0 {
			t.Errorf("want an error for %s and nothing on the standard output, not %v and %q", why, err, stdout.String())
		}
	}
	for _, least := range []string{"-1", "-0.1", "100.1", "101", "1000", "", " ", "x", "80%", "80 ", "8,5", "1/2", "NaN", "nan", "Inf", "-inf", "yes"} {
		refused("-min-coverage "+least, "test", "-entities", w.data, "-min-coverage", least, w.dir, w.file)
		refused("-min-coverage="+least, "test", "-coverage", "-min-coverage="+least, "-entities", w.data, w.dir, w.file)
	}
	empty, none := filepath.Join(t.TempDir(), "empty"), filepath.Join(t.TempDir(), "none")
	w.write(empty, "# nothing\n")
	for _, flags := range [][]string{{"-coverage"}, {"-min-coverage", "0"}, {"-coverage", "-min-coverage", "50"}} {
		test := func(args ...string) []string { return slices.Concat([]string{"test"}, flags, args) }
		refused("no question", test("-entities", w.data, w.dir, empty)...)
		refused("no file", test("-entities", w.data, w.dir, none)...)
		refused("no ruleset", test("-entities", w.data, none, w.file)...)
		refused("no entities", test(w.dir, w.file)...)
		refused("no such entities", test("-entities", none, w.dir, w.file)...)
		refused("no questions", test("-entities", w.data, w.dir)...)
		refused("one more", test("-entities", w.data, w.dir, w.file, w.file)...)
	}
	refused("rules ask -coverage", "ask", "-coverage", "-entities", w.data, w.dir, "User::"+w.people[0], "get", "Post::"+w.posts[0])
	refused("rules check -coverage", "check", "-coverage", w.dir)
}

// The help and the docs name both flags, and the docs show what is printed.
func TestRulesCoverageDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	docs := string(raw)
	for _, name := range []string{"coverage", "min-coverage"} {
		flag := regexp.MustCompile(`(?m)rules test\b.*[^\w-]-` + name + `\b`)
		for _, args := range [][]string{{"-h"}, {"test", "-h"}} {
			var stdout, stderr bytes.Buffer
			_ = rulesCmd(args, &stdout, &stderr)
			if !flag.MatchString(stderr.String()) {
				t.Errorf("flyerbase rules %s doesn't have -%s for rules test:\n%s", strings.Join(args, " "), name, stderr.String())
			}
		}
		if !regexp.MustCompile(`[^\w-]-` + name + `\b`).MatchString(docs) {
			t.Errorf("docs/rules.md doesn't have -%s", name)
		}
	}
	if !regexp.MustCompile(`flyerbase rules test [^\n]*-coverage\b`).MatchString(docs) || !regexp.MustCompile(`(?m)^\d+ of \d+ policies decided an answer, not these:\n {2}"[^"\n]+"$`).MatchString(docs) {
		t.Error("docs/rules.md doesn't show flyerbase rules test with -coverage, or not what it prints")
	}
}

// TestRulesCoverageDemo shows a rule that no question touches.
func TestRulesCoverageDemo(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rules", 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"rules/schema.cedarschema": rulesCoverageSchema,
		"rules/policies.cedar": `@id("open-to-all") permit (principal, action == Action::"get", resource) when { resource.open };
@id("ana-may") permit (principal == User::"ana", action, resource);
@id("keep-big") forbid (principal, action == Action::"delete", resource) when { resource.size > 100 };
`,
		"data.json": `[{"type": "User", "id": "ana"}, {"type": "User", "id": "bob"},
  {"type": "Post", "id": "news", "properties": {"size": 3, "open": true}}, {"type": "Post", "id": "film", "properties": {"size": 900, "open": false}}]`,
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.WriteFile(name, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	show := func(questions, want string, exit int, flags ...string) {
		t.Helper()
		if err := os.WriteFile("posts.questions", []byte(questions), 0o644); err != nil {
			t.Fatal(err)
		}
		args := slices.Concat([]string{"test"}, flags, []string{"-entities", "data.json", "rules", "posts.questions"})
		stdout, stderr, got := rulesQuestionsProgram(t, args...)
		fmt.Printf("$ cat posts.questions\n%s$ flyerbase rules %s\n%s%s", questions, strings.Join(args, " "), stdout, stderr)
		if stdout != want || got != exit || (stderr != "") != (exit != 0) {
			t.Errorf("want the exit status %d and\n%s\nnot %d and\n%s%s", exit, want, got, stdout, stderr)
		}
	}
	const some = "yes User::bob get Post::news\nno  User::bob get Post::film\n"
	show(some, "2 of 2 as expected\n1 of 3 policies decided an answer, not these:\n  \"ana-may\"\n  \"keep-big\"\n", 1, "-coverage", "-min-coverage", "80")
	show(some+"yes User::ana get Post::film\nno  User::ana delete Post::film\n", "4 of 4 as expected\n3 of 3 policies decided an answer\n", 0, "-coverage", "-min-coverage", "80")
}
