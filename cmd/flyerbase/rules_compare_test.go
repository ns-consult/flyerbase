package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
)

type rulesCompareQuestion struct{ who, action, what string }

func (q rulesCompareQuestion) order(r rulesCompareQuestion) int {
	return cmp.Or(cmp.Compare(q.who, r.who), cmp.Compare(q.action, r.action), cmp.Compare(q.what, r.what))
}

// rulesCompareAction is what a schema has of an action: the types that it is for. One without any is a group.
type rulesCompareAction struct{ principals, resources []string }

type rulesCompareRules struct {
	dir     string
	actions map[string]rulesCompareAction
}

// rulesCompareWorld is two rulesets, and a file with people and documents.
type rulesCompareWorld struct {
	t          *testing.T
	refs       []askRulesRef
	file       string
	older, now rulesCompareRules
}

// ask is what flyerbase rules ask says to a question: yes or no with what comes after it, or the error.
func (w *rulesCompareWorld) ask(r rulesCompareRules, q rulesCompareQuestion) (yes bool, why string, err error) {
	w.t.Helper()
	var stdout, stderr bytes.Buffer
	if err = rulesCmd([]string{"ask", "-entities", w.file, r.dir, q.who, q.action, q.what}, &stdout, &stderr); err != nil {
		return false, "", err
	}
	answer, why, _ := strings.Cut(strings.TrimSpace(stdout.String()), ": ")
	return answer == "yes", why, nil
}

// rulesCompareResult is what a comparison says, as the text and -json both have it.
type rulesCompareResult struct {
	differ, actions, onlyOne []string
	answers, unanswered      int
	first                    string
	// Only the text has the words that say why, and only -json the bare names.
	why []string
	by  [][]string
	new int // how many answers are a yes that weren't one
}

func (r *rulesCompareResult) lines() []string {
	return slices.Concat(r.differ, []string{"--"}, r.actions, []string{"--"}, r.onlyOne,
		[]string{fmt.Sprintf("%d of %d", len(r.differ), r.answers), fmt.Sprintf("neither: %d %s", r.unanswered, r.first)})
}

func rulesCompareSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// expected asks every question with rules ask, one by one.
func (w *rulesCompareWorld) expected() *rulesCompareResult {
	w.t.Helper()
	questions := map[rulesCompareQuestion]bool{}
	for action := range w.now.actions {
		for _, r := range []rulesCompareRules{w.older, w.now} {
			for _, who := range w.refs {
				for _, what := range w.refs {
					if a := r.actions[action]; w.now.has(action) && slices.Contains(a.principals, who.Type) && slices.Contains(a.resources, what.Type) {
						questions[rulesCompareQuestion{who.arg(), action, what.arg()}] = true
					}
				}
			}
		}
	}
	said, yes, all := map[bool]string{true: "yes", false: "no"}, map[string]int{}, map[string]int{}
	res := &rulesCompareResult{}
	for _, q := range slices.SortedFunc(maps.Keys(questions), rulesCompareQuestion.order) {
		text := fmt.Sprintf("%q", q)
		was, _, wasErr := w.ask(w.older, q)
		is, why, isErr := w.ask(w.now, q)
		if is && !was {
			res.new++
		}
		switch {
		case wasErr != nil && isErr != nil:
			if res.unanswered++; res.unanswered == 1 {
				res.first = text + " " + rulesCompareSpaces(isErr.Error())
			}
		case isErr != nil:
			res.onlyOne = append(res.onlyOne, "old "+text+" "+said[was])
		case !w.older.has(q.action):
			if all[q.action]++; is {
				yes[q.action]++
			}
		case wasErr != nil:
			res.onlyOne = append(res.onlyOne, "new "+text+" "+said[is])
		default:
			if res.answers++; is != was {
				res.differ, res.why = append(res.differ, said[is]+" "+text), append(res.why, why)
				res.by = append(res.by, regexp.MustCompile(`"(?:[^"\\]|\\.)*"`).FindAllString(why, -1))
			}
		}
	}
	names := maps.Clone(w.older.actions)
	maps.Copy(names, w.now.actions)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		switch {
		case w.older.has(name) && !w.now.has(name):
			res.actions = append(res.actions, fmt.Sprintf("old %q", name))
		case !w.older.has(name) && w.now.has(name):
			res.actions = append(res.actions, fmt.Sprintf("new %q %d of %d", name, yes[name], all[name]))
		}
	}
	return res
}

func (r rulesCompareRules) has(action string) bool { return len(r.actions[action].principals) > 0 }

// run compares, and gives what is printed and the error.
func (w *rulesCompareWorld) run(flags ...string) (string, error) {
	w.t.Helper()
	args := slices.Concat([]string{"compare"}, [][]string{{"-entities", w.file}, {"--entities=" + w.file}}[rand.IntN(2)], flags)
	if rand.IntN(2) == 0 {
		args = slices.Concat([]string{"compare"}, flags, []string{"-entities", w.file})
	}
	var stdout, stderr bytes.Buffer
	err := rulesCmd(append(args, w.older.dir, w.now.dir), &stdout, &stderr)
	if stderr.Len() > 0 {
		w.t.Errorf("flyerbase rules compare %q prints to the error output itself:\n%s", flags, stderr.String())
	}
	return stdout.String(), err
}

var (
	rulesComparePlain  = regexp.MustCompile(`^[A-Za-z0-9_:-]+$`)
	rulesCompareDiffer = regexp.MustCompile(`^now (yes|no): (.*)$`)
	rulesCompareAdded  = regexp.MustCompile(`^only the new rules have the action ("(?:[^"\\]|\\.)*"): (\d+) of (\d+) answers are yes$`)
	rulesCompareGone   = regexp.MustCompile(`^only the old rules have the action ("(?:[^"\\]|\\.)*")$`)
	rulesCompareOnly   = regexp.MustCompile(`^only the (new|old) rules answer: (.*)$`)
	rulesCompareCount  = regexp.MustCompile(`^(\d+|none) of (\d+) answers differ$`)
	rulesCompareNone   = regexp.MustCompile(`^without an answer in either: (\d+), the first is (.*)$`)
)

// question reads the three words at the beginning of a line, as a file with questions has them, and gives the rest.
func (w *rulesCompareWorld) question(line string, end string) (q rulesCompareQuestion, rest string) {
	w.t.Helper()
	rest = line
	for i, word := range []*string{&q.who, &q.action, &q.what} {
		if strings.HasPrefix(rest, `"`) {
			n := len(regexp.MustCompile(`^"(?:[^"\\]|\\.)*"`).FindString(rest))
			if n == 0 || json.Unmarshal([]byte(rest[:n]), word) != nil {
				w.t.Fatalf("a word is no JSON string, in %q", line)
			}
			if rulesComparePlain.MatchString(*word) {
				w.t.Errorf("%q needs no double quotes, in %q", *word, line)
			}
			rest = rest[n:]
		} else {
			n := strings.Index(rest+" ", " ")
			if i == 2 && end != "" {
				if n = strings.Index(rest, end); n < 0 {
					w.t.Fatalf("there is no %q after the question in %q", end, line)
				}
			}
			*word, rest = rest[:n], rest[n:]
			if strings.HasPrefix(*word, "#") || strings.ContainsAny(*word, " \t\"") {
				w.t.Errorf("%q would be another word in a file with questions, in %q", *word, line)
			}
		}
		if i < 2 {
			if !strings.HasPrefix(rest, " ") {
				w.t.Fatalf("want three words with a space in between: %q", line)
			}
			rest = rest[1:]
		}
	}
	return q, rest
}

// printable wants no character that nobody sees, or that a terminal obeys.
func (w *rulesCompareWorld) printable(printed string) {
	w.t.Helper()
	if i := strings.IndexFunc(printed, func(r rune) bool { return r != '\n' && !unicode.IsPrint(r) }); i >= 0 {
		w.t.Errorf("it prints a character that can't be printed: %q", printed[max(0, i-20):min(len(printed), i+20)])
	}
}

// read takes the printed lines apart.
func (w *rulesCompareWorld) read(printed string) *rulesCompareResult {
	w.t.Helper()
	w.printable(printed)
	if !strings.HasSuffix(printed, "\n") || strings.Contains(printed, "\n\n") {
		w.t.Errorf("want lines, and no empty ones:\n%s", printed)
	}
	res := &rulesCompareResult{}
	part := 0
	for _, line := range strings.Split(strings.TrimSuffix(printed, "\n"), "\n") {
		was := part
		if m := rulesCompareDiffer.FindStringSubmatch(line); m != nil {
			q, rest := w.question(m[2], "")
			why, ok := strings.CutPrefix(strings.TrimLeft(rest, " "), "# ")
			if !ok || !strings.HasPrefix(rest, " ") {
				w.t.Errorf("after the question comes what decides it, as a comment: %q", line)
			}
			res.differ, res.why = append(res.differ, m[1]+" "+fmt.Sprintf("%q", q)), append(res.why, why)
		} else if m := rulesCompareAdded.FindStringSubmatch(line); m != nil {
			res.actions, part = append(res.actions, fmt.Sprintf("new %q %s of %s", w.text(m[1]), m[2], m[3])), 1
		} else if m := rulesCompareGone.FindStringSubmatch(line); m != nil {
			res.actions, part = append(res.actions, fmt.Sprintf("old %q", w.text(m[1]))), 1
		} else if m := rulesCompareOnly.FindStringSubmatch(line); m != nil {
			end := strings.LastIndex(m[2], ": ")
			if end < 0 {
				w.t.Fatalf("there is no answer in %q", line)
			}
			q, rest := w.question(m[2][:end], "")
			if rest != "" {
				w.t.Errorf("want only the question and the answer: %q", line)
			}
			res.onlyOne, part = append(res.onlyOne, m[1]+" "+fmt.Sprintf("%q", q)+" "+m[2][end+2:]), 2
		} else if m := rulesCompareCount.FindStringSubmatch(line); m != nil {
			part = 3
			_, _ = fmt.Sscan(m[2], &res.answers)
			if want := map[bool]string{true: "none", false: fmt.Sprint(len(res.differ))}[len(res.differ) == 0]; m[1] != want || was == 3 {
				w.t.Errorf("%q after %d lines with an answer that differs", line, len(res.differ))
			}
		} else if m := rulesCompareNone.FindStringSubmatch(line); m != nil {
			part = 4
			_, _ = fmt.Sscan(m[1], &res.unanswered)
			q, rest := w.question(m[2], ": ")
			res.first = fmt.Sprintf("%q", q) + " " + rulesCompareSpaces(strings.TrimPrefix(rest, ": "))
		} else {
			w.t.Fatalf("what is this line? %q", line)
		}
		if part < was || (was == 0 && part == 4) {
			w.t.Errorf("%q comes too late:\n%s", line, printed)
		}
	}
	if part < 3 {
		w.t.Errorf("it doesn't say at the end how many differ:\n%s", printed)
	}
	return res
}

func (w *rulesCompareWorld) text(quoted string) (s string) {
	w.t.Helper()
	if err := json.Unmarshal([]byte(quoted), &s); err != nil {
		w.t.Errorf("%s is no JSON string: %v", quoted, err)
	}
	return s
}

// readJSON takes apart what -json prints.
func (w *rulesCompareWorld) readJSON(printed string) *rulesCompareResult {
	w.t.Helper()
	w.printable(strings.ReplaceAll(printed, "\t", " ")) // it may be indented
	if m := regexp.MustCompile(`"\w+"\s*:\s*null`).FindString(printed); m != "" {
		w.t.Errorf("what isn't there is left out, and isn't null: %s", m)
	}
	type question struct{ Who, Action, What string }
	var got struct {
		Answers *int
		Differ  []struct {
			question
			Now string
			By  []string
		}
		Actions []struct {
			Action, Only string
			Answers, Yes *int
		}
		OnlyOne []struct {
			question
			Only, Answer string
		}
		Unanswered *struct {
			Questions *int
			First     *struct {
				question
				Why string
			}
		}
	}
	// Each name as it is written, and none that nobody asked for.
	var plain map[string]json.RawMessage
	dec := json.NewDecoder(strings.NewReader(printed))
	if err := dec.Decode(&plain); err != nil || dec.More() {
		w.t.Fatalf("want one JSON object (%v):\n%s", err, printed)
	}
	if names := slices.Sorted(maps.Keys(plain)); !slices.Equal(names, []string{"actions", "answers", "differ", "onlyOne", "unanswered"}) {
		w.t.Errorf("the object has %q", names)
	}
	for _, name := range []string{"actions", "differ", "onlyOne"} {
		if !strings.HasPrefix(string(plain[name]), "[") {
			w.t.Errorf("%s is no list: %s", name, plain[name])
		}
	}
	// Go reads a name whatever its case is, and other languages don't.
	if m := regexp.MustCompile(`(?m)[{,]\s*"([A-Z]\w*|onlyone)":`).FindString(printed); m != "" {
		w.t.Errorf("there is a name that the item writes in another way: %s", m)
	}
	strict := json.NewDecoder(strings.NewReader(printed))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&got); err != nil || got.Answers == nil || got.Unanswered == nil || got.Unanswered.Questions == nil {
		w.t.Fatalf("this isn't what the item says of -json (%v):\n%s", err, printed)
	}
	text := func(q question) string { return fmt.Sprintf("%q", rulesCompareQuestion{q.Who, q.Action, q.What}) }
	res := &rulesCompareResult{answers: *got.Answers, unanswered: *got.Unanswered.Questions}
	for _, d := range got.Differ {
		if d.By == nil {
			w.t.Errorf("by is no list, for %q", d.question)
		}
		var by []string
		for _, name := range d.By {
			by = append(by, fmt.Sprintf("%q", name))
		}
		res.differ, res.by = append(res.differ, d.Now+" "+text(d.question)), append(res.by, by)
	}
	for _, a := range got.Actions {
		s := fmt.Sprintf("%s %q", a.Only, a.Action)
		if a.Answers != nil && a.Yes != nil {
			s += fmt.Sprintf(" %d of %d", *a.Yes, *a.Answers)
		} else if a.Answers != nil || a.Yes != nil {
			s += " with one number"
		}
		res.actions = append(res.actions, s)
	}
	for _, o := range got.OnlyOne {
		res.onlyOne = append(res.onlyOne, o.Only+" "+text(o.question)+" "+o.Answer)
	}
	if f := got.Unanswered.First; f != nil {
		if strings.ContainsAny(f.Why, "\r\n") {
			w.t.Errorf("why goes over more than one line: %q", f.Why)
		}
		res.first = text(f.question) + " " + rulesCompareSpaces(f.Why)
	}
	return res
}

// check compares in every way, and holds it against what rules ask says.
func (w *rulesCompareWorld) check() *rulesCompareResult {
	w.t.Helper()
	want := w.expected()
	same := func(how string, got *rulesCompareResult) {
		w.t.Helper()
		a, b := got.lines(), want.lines()
		for i := range max(len(a), len(b)) {
			x, y := "nothing", "nothing"
			if i < len(a) {
				x = a[i]
			}
			if i < len(b) {
				y = b[i]
			}
			if x != y {
				w.t.Errorf("%s: at %d there is\n  %s\nand from rules ask it would be\n  %s", how, i+1, x, y)
				return
			}
		}
	}
	printed, err := w.run()
	if err != nil {
		w.t.Fatalf("it fails: %v", err)
	}
	got := w.read(printed)
	same("the text", got)
	if !w.t.Failed() && !slices.Equal(got.why, want.why) {
		w.t.Errorf("the comments after the answers are\n%q\nand want\n%q", got.why, want.why)
	}
	asJSON, err := w.run("-json")
	if err != nil {
		w.t.Fatalf("with -json it fails: %v", err)
	}
	got = w.readJSON(asJSON)
	same("-json", got)
	if !w.t.Failed() && !slices.EqualFunc(got.by, want.by, slices.Equal) {
		w.t.Errorf("-json has the policies\n%q\nand want\n%q", got.by, want.by)
	}
	for _, flags := range [][]string{{"-fail-on-yes"}, {"-json", "-fail-on-yes"}} {
		again, err := w.run(flags...)
		if (err != nil) != (want.new > 0) {
			w.t.Errorf("with %q and %d answers that are a new yes, the error is %v", flags, want.new, err)
		}
		if before := map[int]string{1: printed, 2: asJSON}[len(flags)]; again != before {
			w.t.Errorf("with %q it prints\n%s\nand without -fail-on-yes\n%s", flags, again, before)
		}
	}
	return want
}

// rulesCompareCedar writes a name in a schema or a policy.
func rulesCompareCedar(typ, id string) string { return typ + "::" + rulesCoverageCedar(id) }

var rulesCompareOdd = append([]string{"\x1b[2J", "\u009b", "\x7f", "\u202e", "\U000e0041", "\u00a0"}, rulesQuestionsOdd...)

// newRulesCompareWorld makes up two rulesets that have some things in common, and people and documents. Nobody knows
// beforehand who may do what. The n-th has other odd characters in its names than the one before.
func newRulesCompareWorld(t *testing.T, n int) *rulesCompareWorld {
	w := &rulesCompareWorld{t: t}
	next := 12 * n
	id := func() string {
		next++
		odd := rulesCompareOdd[next%len(rulesCompareOdd)]
		if rand.IntN(4) == 0 {
			return odd + rulesQuestionsWord("")
		}
		return rulesQuestionsWord([]string{"A", "b", "C", "d"}[rand.IntN(4)])[:1+rand.IntN(7)] + odd + rulesQuestionsWord("")
	}
	word := rulesQuestionsWord
	// The types of people, of documents, and of what is both.
	person, post, both, team := word("U"), word("P"), word("B"), word("T")
	robot, page := person+"1", post+"0" // with a digit they come before the others, since a colon comes after it
	groups := []askRulesRef{{Type: team, ID: id()}, {Type: team, ID: id()}}
	for _, typ := range []string{person, person, person, robot, post, post, post, page, page, both} {
		r := askRulesRef{Type: typ, ID: id(), Properties: map[string]any{"size": rand.IntN(4), "title": word("")}}
		if rand.IntN(2) == 0 {
			r.Parents = []askRulesRef{{Type: team, ID: groups[rand.IntN(2)].ID}}
		}
		w.refs = append(w.refs, r)
	}
	// Of the pages, one fits where size is a number, and one where it is a text. One of the posts never does.
	w.refs[7].Properties["size"] = "big"
	w.refs[6].Properties["title"] = 7
	w.refs = append(w.refs, groups...)
	w.file = askRulesFile(t, append(slices.Clone(w.refs), w.refs[rand.IntN(len(w.refs))])) // one is there twice

	odd := []string{word("a b"), word("#"), word("é"), word(`q"`), word("Z"), word("a"), word("y")}
	rand.Shuffle(len(odd), func(i, j int) { odd[i], odd[j] = odd[j], odd[i] })
	// The one that most questions are about has a space in it, a # at its beginning, and a double quote in it, in turn.
	first := slices.IndexFunc(odd, func(s string) bool { return strings.HasPrefix(s, []string{"a b", "#", `q"`}[n%3]) })
	odd[0], odd[first] = odd[first], odd[0]
	common, moved, old, added, addedToo, grouped, ungrouped := odd[0], odd[1], odd[2], odd[3], odd[4], odd[5], odd[6]
	// Go writes these in a string in another way than JSON does.
	for i, name := range []*string{&old, &added, &ungrouped} {
		*name = word(*name + []string{"\x1b[2J", "\x7f", "\U000e0041"}[(n+i)%3])
	}
	all := rulesCompareAction{[]string{person, robot, both}, []string{post, page, both}}
	older := map[string]rulesCompareAction{
		common: all, moved: {[]string{person}, []string{post, page}}, "update": {[]string{person}, []string{post}},
		old: {[]string{person}, []string{post}}, grouped: {}, word("g"): {}, ungrouped: {[]string{person, robot}, []string{post}},
	}
	now := map[string]rulesCompareAction{
		common: all, moved: {[]string{person, robot}, []string{post, both}}, "update": {[]string{person}, []string{post}},
		added: {[]string{person, both}, []string{post, page}}, addedToo: {[]string{robot}, []string{both}}, grouped: {[]string{person}, []string{page}},
		word("h"): {}, ungrouped: {},
	}
	// Which of the two need the fields of an update: one of them, or both.
	needs := 1 + rand.IntN(3)
	shared := w.policies(common, 3)
	w.older = w.ruleset(older, "Long", needs&1 != 0, append(w.policies(common, 3), shared...))
	w.now = w.ruleset(now, "String", needs&2 != 0, append(w.policies(common, 3), shared...))
	return w
}

// policies makes up some about an action.
func (w *rulesCompareWorld) policies(action string, n int) (out []string) {
	for range n {
		who, what := w.refs[rand.IntN(4)], w.refs[4+rand.IntN(6)]
		scope := "principal == " + rulesCompareCedar(who.Type, who.ID)
		if rand.IntN(2) == 0 {
			scope = "principal"
		}
		on := "resource == " + rulesCompareCedar(what.Type, what.ID)
		if rand.IntN(3) == 0 {
			on = "resource in " + rulesCompareCedar(w.refs[10].Type, w.refs[10+rand.IntN(2)].ID)
		}
		out = append(out, fmt.Sprintf("@id(%s) %s (%s, action == %s, %s);\n", rulesCoverageCedar(rulesQuestionsWord("p")+[]string{"", " x", "'", `"`, "#"}[rand.IntN(5)]),
			[]string{"permit", "permit", "forbid"}[rand.IntN(3)], scope, rulesCompareCedar("Action", action), on))
	}
	return out
}

func (w *rulesCompareWorld) ruleset(actions map[string]rulesCompareAction, size string, needsFields bool, policies []string) rulesCompareRules {
	team := w.refs[len(w.refs)-1].Type
	var schema strings.Builder
	fmt.Fprintf(&schema, "entity %s;\n", team)
	seen := map[string]bool{team: true}
	for _, r := range w.refs {
		if seen[r.Type] {
			continue
		}
		seen[r.Type] = true
		shape := "size: Long, title: String"
		if r.Type == w.refs[7].Type { // the documents whose size is a number in the one and a text in the other
			shape = "size: " + size + ", title: String"
		}
		fmt.Fprintf(&schema, "entity %s in [%s] = { %s };\n", r.Type, team, shape)
	}
	for _, name := range slices.Sorted(maps.Keys(actions)) {
		fmt.Fprintf(&schema, "action %s", rulesCoverageCedar(name))
		if a := actions[name]; len(a.principals) > 0 {
			fmt.Fprintf(&schema, " appliesTo { principal: [%s], resource: [%s], context: { now: datetime, updateMask?: Set<String> } }",
				strings.Join(a.principals, ", "), strings.Join(a.resources, ", "))
			policies = append(policies, w.anybody(name, a)...)
		}
		schema.WriteString(";\n")
	}
	if needsFields {
		policies = append(policies, fmt.Sprintf(`@id("fields") permit (principal == %s, action == Action::"update", resource) when { context has updateMask && context.updateMask.contains("title") };`,
			rulesCompareCedar(w.refs[0].Type, w.refs[0].ID)))
	}
	rand.Shuffle(len(policies), func(i, j int) { policies[i], policies[j] = policies[j], policies[i] })
	return rulesCompareRules{askRulesDir(w.t, schema.String(), map[string]string{"p": strings.Join(policies, "\n")}), actions}
}

// anybody lets some do an action: all of one of its types.
func (w *rulesCompareWorld) anybody(action string, a rulesCompareAction) []string {
	return []string{fmt.Sprintf("@id(%s) permit (principal is %s, action == %s, resource is %s);\n", rulesCoverageCedar(rulesQuestionsWord("all")),
		a.principals[rand.IntN(len(a.principals))], rulesCompareCedar("Action", action), a.resources[rand.IntN(len(a.resources))])}
}

// logRules shows both rulesets.
func (w *rulesCompareWorld) logRules() {
	for _, r := range []rulesCompareRules{w.older, w.now} {
		names, _ := filepath.Glob(filepath.Join(r.dir, "*"))
		for _, name := range names {
			b, _ := os.ReadFile(name)
			w.t.Logf("%s:\n%s", name, b)
		}
	}
}

// Whatever is in the rulesets and the file, the comparison says what rules ask says to each question.
func TestRulesCompareAnyRulesets(t *testing.T) {
	kinds := map[string]bool{}
	for n := range 6 {
		w := newRulesCompareWorld(t, n)
		got := w.check()
		if t.Failed() {
			w.logRules()
			return
		}
		for _, line := range slices.Concat(got.differ, got.actions, got.onlyOne) {
			kinds[line[:3]] = true
		}
	}
	if !kinds["yes"] || !kinds["no "] || !kinds["new"] || !kinds["old"] {
		t.Errorf("there was only %v", slices.Sorted(maps.Keys(kinds)))
	}
}

// A small one, in which every name is known: alice wrote the news, and bob and carol didn't.
const (
	rulesCompareSchema = `
entity User;
entity Post = { owner: User, size: Long };
action get, delete appliesTo { principal: User, resource: Post, context: { now: datetime } };
`
	rulesCompareOwner = `@id("owner-may") permit (principal, action, resource) when { resource.owner == principal };
`
	rulesComparePublic = `@id("public-read") permit (principal, action == Action::"get", resource);
`
	rulesCompareAnyPage = `@id("any-page") permit (principal, action == Action::"publish", resource);
`
	rulesCompareUpdate = `
action update appliesTo { principal: User, resource: Post, context: { now: datetime, updateMask?: Set<String> } };
`
	rulesCompareTitle = `@id("edit-title") permit (principal, action == Action::"update", resource) when { context has updateMask && context.updateMask.contains("title") };
`
)

func rulesCompareUsers(ids ...string) (refs []askRulesRef) {
	for _, id := range ids {
		refs = append(refs, askRulesRef{Type: "User", ID: id})
	}
	return refs
}

func rulesComparePosts(size any, ids ...string) (refs []askRulesRef) {
	for _, id := range ids {
		refs = append(refs, askRulesRef{Type: "Post", ID: id, Properties: map[string]any{"owner": "alice", "size": size}})
	}
	return refs
}

func rulesCompareOf(t *testing.T, refs []askRulesRef, oldSchema, oldPolicies, newSchema, newPolicies string) *rulesCompareWorld {
	t.Helper()
	both := func(schema, policies string) rulesCompareRules {
		r := rulesCompareRules{askRulesDir(t, schema, map[string]string{"p": policies}), map[string]rulesCompareAction{}}
		for _, m := range regexp.MustCompile(`(?m)^action (.*) appliesTo \{ principal: (\w+), resource: (\w+)`).FindAllStringSubmatch(schema, -1) {
			for _, name := range strings.Split(m[1], ", ") {
				r.actions[name] = rulesCompareAction{[]string{m[2]}, []string{m[3]}}
			}
		}
		return r
	}
	return &rulesCompareWorld{t: t, refs: refs, file: askRulesFile(t, refs), older: both(oldSchema, oldPolicies), now: both(newSchema, newPolicies)}
}

// -fail-on-yes fails for each way in which somebody may do something new, and for nothing else.
func TestRulesCompareFailOnYes(t *testing.T) {
	refs := append(rulesCompareUsers("alice", "bob"), rulesComparePosts(1, "news")...)
	text := append(rulesCompareUsers("alice", "bob"), rulesComparePosts("big", "news")...)
	schema, asText := rulesCompareSchema, strings.Replace(rulesCompareSchema, "size: Long", "size: String", 1)
	publish := schema + "action publish appliesTo { principal: User, resource: Post, context: { now: datetime } };\n"
	forbidden := `@id("nobody") forbid (principal, action, resource);` + "\n"
	for _, c := range []struct {
		name                               string
		refs                               []askRulesRef
		oldSchema, older, newSchema, newer string
		yes                                bool
	}{
		{"nothing changes", refs, schema, rulesCompareOwner, schema, rulesCompareOwner, false},
		{"another policy says the same", refs, schema, rulesCompareOwner, schema, strings.Replace(rulesCompareOwner, "owner-may", "author", 1), false},
		{"a no becomes a yes", refs, schema, rulesCompareOwner, schema, rulesCompareOwner + rulesComparePublic, true},
		{"a yes becomes a no", refs, schema, rulesCompareOwner + rulesComparePublic, schema, rulesCompareOwner, false},
		{"a new action is a yes for somebody", refs, schema, rulesCompareOwner, publish, rulesCompareOwner, true},
		{"a new action is a yes for nobody", refs, schema, forbidden, publish, forbidden, false},
		{"a new action is for nothing in the file", refs, schema, rulesComparePublic, schema + "entity Page;\n" + strings.Replace(publish[len(schema):], "resource: Post", "resource: Page", 1), rulesComparePublic + rulesCompareAnyPage, false},
		{"an action is gone", refs, publish, rulesCompareOwner, schema, rulesCompareOwner, false},
		{"only the new rules can answer, and it is a yes", text, schema, rulesCompareOwner, asText, rulesCompareOwner, true},
		{"only the new rules can answer, and it is a no", text, schema, rulesCompareOwner, asText, forbidden, false},
		{"only the old rules can answer, and it was a yes", refs, schema, rulesCompareOwner, asText, rulesCompareOwner, false},
		{"only the old rules can answer, and it was a no", refs, schema, forbidden, asText, rulesCompareOwner, false},
		{"nobody can answer", refs, asText, rulesCompareOwner, asText, rulesCompareOwner, false},
		{"the fields of an update decide in both", refs, schema + rulesCompareUpdate, rulesCompareTitle, schema + rulesCompareUpdate, rulesCompareTitle, false},
		{"the fields of an update decide only in the new rules", refs, schema + rulesCompareUpdate, forbidden, schema + rulesCompareUpdate, rulesCompareTitle, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := rulesCompareOf(t, c.refs, c.oldSchema, c.older, c.newSchema, c.newer)
			if got := w.check(); (got.new > 0) != c.yes {
				t.Fatalf("this case isn't what its name says: %d", got.new)
			}
		})
	}
}

// What can't be compared is an error, and nothing is printed that looks like a result.
func TestRulesCompareRefuses(t *testing.T) {
	refs := append(rulesCompareUsers("alice", "bob"), rulesComparePosts(1, "news")...)
	w := rulesCompareOf(t, refs, rulesCompareSchema, rulesCompareOwner, rulesCompareSchema, rulesCompareOwner+rulesComparePublic)
	broken := askRulesDir(t, rulesCompareSchema, map[string]string{"p": `permit (principal, action, resource) when { resource.shade == 1 };`})
	onPages := "entity Page;\n" + `action publish appliesTo { principal: User, resource: Page, context: { now: datetime } };` + "\n"
	more := askRulesDir(t, rulesCompareSchema+onPages, map[string]string{"p": rulesComparePublic + rulesCompareAnyPage})
	other := askRulesDir(t, "entity User;\n"+onPages, map[string]string{"p": rulesCompareAnyPage})
	onlyPage := append(rulesCompareUsers("alice"), askRulesRef{Type: "Page", ID: "start"})
	missing := filepath.Join(t.TempDir(), askRulesWord("none"))
	noJSON := filepath.Join(t.TempDir(), askRulesWord("text"))
	askRulesWrite(t, noJSON, "[{")
	for _, c := range []struct {
		name string
		args []string
		says string
	}{
		{"no file", []string{w.older.dir, w.now.dir}, "-entities"},
		{"one ruleset", []string{"-entities", w.file, w.older.dir}, ""},
		{"three rulesets", []string{"-entities", w.file, w.older.dir, w.now.dir, w.now.dir}, ""},
		{"the old rules are missing", []string{"-entities", w.file, missing, w.now.dir}, missing},
		{"the new rules are missing", []string{"-entities", w.file, w.older.dir, missing}, missing},
		{"the old rules are broken", []string{"-entities", w.file, broken, w.now.dir}, "shade"},
		{"the new rules are broken", []string{"-entities", w.file, w.older.dir, broken}, "shade"},
		{"the file is missing", []string{"-entities", missing, w.older.dir, w.now.dir}, missing},
		{"the file is no JSON", []string{"-entities", noJSON, w.older.dir, w.now.dir}, noJSON},
		{"nobody in the file", []string{"-entities", askRulesFile(t, refs[2:]), w.older.dir, w.now.dir}, ""},
		{"no documents in the file", []string{"-entities", askRulesFile(t, refs[:2]), w.older.dir, w.now.dir}, ""},
		{"nobody in the file, and another action", []string{"-entities", askRulesFile(t, refs[2:]), w.older.dir, more}, ""},
		{"no documents in the file, and another action", []string{"-entities", askRulesFile(t, refs[:2]), w.older.dir, more}, ""},
		{"no documents in the file, and an action less", []string{"-entities", askRulesFile(t, refs[:2]), more, w.older.dir}, ""},
		{"nobody may be asked about but for an action that is gone", []string{"-entities", askRulesFile(t, onlyPage), other, w.older.dir}, ""},
		{"nothing in the file", []string{"-entities", askRulesFile(t, []askRulesRef{}), w.older.dir, w.now.dir}, ""},
	} {
		for _, flag := range []string{"", "-json"} {
			args := append([]string{"compare"}, c.args...)
			if flag != "" {
				args = slices.Insert(args, 1, flag)
			}
			var stdout, stderr bytes.Buffer
			err := rulesCmd(args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error()+stderr.String(), c.says) {
				t.Errorf("%s %s: the error is %v, and it should have %q", c.name, flag, err, c.says)
			}
			if stdout.Len() > 0 {
				t.Errorf("%s %s: it prints\n%s", c.name, flag, stdout.String())
			}
		}
	}
}

// The help names the command and its flags, and the docs show it with what it prints.
func TestRulesCompareDocs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	_ = rulesCmd([]string{"-h"}, &stdout, &stderr)
	var own, ownErr bytes.Buffer
	_ = rulesCmd([]string{"compare", "-h"}, &own, &ownErr)
	page, err := os.ReadFile("../../docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(page), "")
	for name, s := range map[string]string{"flyerbase rules -h": stdout.String() + stderr.String(), "flyerbase rules compare -h": own.String() + ownErr.String(), "docs/rules.md": shown} {
		for _, want := range []string{"flyerbase rules compare", "-entities", "-fail-on-yes", "-json"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s doesn't have %q", name, want)
			}
		}
	}
	command, printed := false, false
	for i, block := range strings.Split(shown, "```") {
		if i%2 == 1 {
			command = command || regexp.MustCompile(`(?m)^\s*(\$ )?flyerbase rules compare -entities \S+ \S+ \S+\s*$`).MatchString(block)
			printed = printed || regexp.MustCompile(`(?m)^now yes: \S+::.* # .+$`).MatchString(block) && regexp.MustCompile(`(?m)^\d+ of \d+ answers differ$`).MatchString(block)
		}
	}
	if !command || !printed {
		t.Errorf("docs/rules.md shows the command: %v, and what it prints: %v", command, printed)
	}
}

// TestRulesCompareDemo shows new rules that let everybody read, and a build that stops because of that.
func TestRulesCompareDemo(t *testing.T) {
	refs := append(rulesCompareUsers("alice", "bob", "carol"), rulesComparePosts(1, "news", "summer party")...)
	w := rulesCompareOf(t, refs, rulesCompareSchema, rulesCompareOwner, rulesCompareSchema,
		strings.Replace(rulesCompareOwner, "action,", `action == Action::"get",`, 1)+rulesComparePublic)
	run := func(flags ...string) (string, string, int) {
		out, errs, exit := rulesQuestionsProgram(t, slices.Concat([]string{"compare", "-entities", w.file}, flags, []string{w.older.dir, w.now.dir})...)
		fmt.Printf("$ flyerbase rules compare -entities data.json %sold/ new/\n%s%s(exit %d)\n", strings.Join(append(flags, ""), " "), out, errs, exit)
		return out, errs, exit
	}
	fmt.Println("The new rules let everybody read, and forgot that Alice may delete her own posts:")
	out, errs, exit := run()
	want := `now no: User::alice delete Post::news # no policy allows it
now no: User::alice delete "Post::summer party" # no policy allows it
now yes: User::bob get Post::news # "public-read" allows it
now yes: User::bob get "Post::summer party" # "public-read" allows it
now yes: User::carol get Post::news # "public-read" allows it
now yes: User::carol get "Post::summer party" # "public-read" allows it
6 of 12 answers differ
`
	if got := regexp.MustCompile(` +# `).ReplaceAllString(out, " # "); got != want || errs != "" || exit != 0 {
		t.Errorf("it prints\n%s%s and exits with %d, and want\n%s", got, errs, exit, want)
	}
	again, errs, exit := run("-fail-on-yes")
	if again != out || !strings.HasPrefix(errs, "flyerbase rules: ") || exit != 1 {
		t.Errorf("with -fail-on-yes it prints\n%s%s and exits with %d", again, errs, exit)
	}
	w.now = w.older
	fmt.Println("And with the old rules on both sides:")
	if out, errs, exit = run("-fail-on-yes"); out != "none of 12 answers differ\n" || errs != "" || exit != 0 {
		t.Errorf("it prints\n%s%s and exits with %d", out, errs, exit)
	}
}
