package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// rulesCompare asks two rulesets everything that can be asked about the people
// and documents of a file, and prints where the answers differ.
func rulesCompare(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules compare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	file := fs.String("entities", "", "JSON array of entities ({type,id,properties,parents})")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	failOnYes := fs.Bool("fail-on-yes", false, "fail if anybody may do something that they may not do with the old rules")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || *file == "" {
		fs.Usage()
		return errors.New("want -entities FILE, and then the old DIR and the new DIR")
	}
	loader, err := entitiesFile(*file)
	if err != nil {
		return err
	}
	var sides [2]*rulesAsker
	now := time.Now() // the same for both, or a rule about the time could differ from itself
	for i := range sides {
		rs, err := rules.LoadDir(fs.Arg(i))
		if err != nil {
			return fmt.Errorf("%s: %w", fs.Arg(i), err)
		}
		sides[i] = &rulesAsker{rs: rs, file: *file, loader: loader, now: now}
	}
	c, asked := compareRules(sides[0], sides[1])
	if asked == 0 {
		return fmt.Errorf("there is nothing to ask: %s has nobody who can do an action of %s with a document in it", *file, fs.Arg(1))
	}
	out := c.lines()
	if *asJSON {
		if out, err = c.json(); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(stdout, out); err != nil {
		return err
	}
	if *failOnYes && c.newYes > 0 {
		return fmt.Errorf("somebody may do something new with the rules in %s: %d in all", fs.Arg(1), c.newYes)
	}
	return nil
}

// comparedQuestion is WHO, ACTION and WHAT.
type comparedQuestion struct {
	Who    string `json:"who"`
	Action string `json:"action"`
	What   string `json:"what"`
}

func (q comparedQuestion) compare(r comparedQuestion) int {
	return cmp.Or(strings.Compare(q.Who, r.Who), strings.Compare(q.Action, r.Action), strings.Compare(q.What, r.What))
}

func (q comparedQuestion) String() string {
	return comparedWord(q.Who) + " " + comparedWord(q.Action) + " " + comparedWord(q.What)
}

// rulesComparison is what comes out, as -json prints it.
type rulesComparison struct {
	Answers    int                `json:"answers"` // how many questions both answer
	Differ     []comparedAnswer   `json:"differ"`
	Actions    []comparedAction   `json:"actions"`
	OnlyOne    []comparedOne      `json:"onlyOne"`
	Unanswered comparedUnanswered `json:"unanswered"`

	newYes int // how often the new rules say yes and the old ones don't
}

// comparedAnswer is a question that both answer, but not alike.
type comparedAnswer struct {
	comparedQuestion
	Now string   `json:"now"`
	By  []string `json:"by"`

	why string // Now and By in the words of rules ask
}

// comparedAction is an action that only one has.
type comparedAction struct {
	Action string `json:"action"`
	Only   string `json:"only"`
	*comparedCounts
}

// comparedCounts are the answers about a new action.
type comparedCounts struct {
	Answers int `json:"answers"`
	Yes     int `json:"yes"`
}

// comparedOne is a question that only one answers.
type comparedOne struct {
	comparedQuestion
	Only   string `json:"only"`
	Answer string `json:"answer"`
}

type comparedUnanswered struct {
	Questions int            `json:"questions"`
	First     *comparedFirst `json:"first,omitempty"`
}

type comparedFirst struct {
	comparedQuestion
	Why string `json:"why"`
}

// compareRules asks both, and says how many questions there were.
func compareRules(before, after *rulesAsker) (*rulesComparison, int) {
	c := &rulesComparison{Differ: []comparedAnswer{}, Actions: []comparedAction{}, OnlyOne: []comparedOne{}}
	had, has := askableActions(before.rs), askableActions(after.rs)
	added := map[string]*comparedCounts{}
	questions := map[comparedQuestion]bool{}
	for name, now := range has {
		old := had[name]
		if old == nil {
			added[name] = &comparedCounts{}
			c.Actions = append(c.Actions, comparedAction{Action: name, Only: "new", comparedCounts: added[name]})
		}
		for _, to := range []*resolved.AppliesTo{old, now} {
			if to == nil {
				continue
			}
			whats := entitiesOf(after.loader, to.Resources)
			for _, who := range entitiesOf(after.loader, to.Principals) {
				for _, what := range whats {
					questions[comparedQuestion{who, name, what}] = true
				}
			}
		}
	}
	for name := range had {
		if has[name] == nil {
			c.Actions = append(c.Actions, comparedAction{Action: name, Only: "old"})
		}
	}
	slices.SortFunc(c.Actions, func(a, b comparedAction) int { return strings.Compare(a.Action, b.Action) })

	for _, q := range slices.SortedFunc(maps.Keys(questions), comparedQuestion.compare) {
		is, err := after.ask(q.Who, q.Action, q.What, askedChange{}, askedFile{})
		counts := added[q.Action]
		var was rules.Decision
		none := counts != nil // whether the old rules have no answer
		if !none {
			var failed error
			was, failed = before.ask(q.Who, q.Action, q.What, askedChange{}, askedFile{})
			none = failed != nil
		}
		if err == nil && is.Allow && (none || !was.Allow) {
			c.newYes++
		}
		switch {
		case err != nil && none:
			if c.Unanswered.Questions++; c.Unanswered.First == nil {
				c.Unanswered.First = &comparedFirst{q, strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(err.Error())}
			}
		case err != nil:
			c.OnlyOne = append(c.OnlyOne, comparedOne{q, "old", yesOrNo(was)})
		case counts != nil:
			if counts.Answers++; is.Allow {
				counts.Yes++
			}
		case none:
			c.OnlyOne = append(c.OnlyOne, comparedOne{q, "new", yesOrNo(is)})
		default:
			if c.Answers++; was.Allow != is.Allow {
				_, why, _ := strings.Cut(inWords(is), ": ")
				c.Differ = append(c.Differ, comparedAnswer{comparedQuestion: q, Now: yesOrNo(is), By: append([]string{}, is.Reasons...), why: why})
			}
		}
	}
	return c, len(questions)
}

// askableActions are the actions of a ruleset by their names, but for those that
// are only groups of others.
func askableActions(rs *rules.RuleSet) map[string]*resolved.AppliesTo {
	actions := map[string]*resolved.AppliesTo{}
	for uid, a := range rs.Schema.Actions {
		if uid.Type == "Action" && a.AppliesTo != nil {
			actions[string(uid.ID)] = a.AppliesTo
		}
	}
	return actions
}

// entitiesOf is everything in the file that has one of the types, as TYPE::ID.
func entitiesOf(file rules.MapLoader, of []types.EntityType) (names []string) {
	for uid := range file {
		if slices.Contains(of, uid.Type) {
			names = append(names, string(uid.Type)+"::"+string(uid.ID))
		}
	}
	return names
}

func yesOrNo(d rules.Decision) string {
	if d.Allow {
		return "yes"
	}
	return "no"
}

// lines is the comparison for people.
func (c *rulesComparison) lines() string {
	var b strings.Builder
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(&b, format+"\n", args...) }
	for _, d := range c.Differ {
		line("now %s: %s   # %s", d.Now, d.comparedQuestion, d.why)
	}
	for _, a := range c.Actions {
		if a.comparedCounts == nil {
			line("only the old rules have the action %s", jsonWord(a.Action))
		} else {
			line("only the new rules have the action %s: %d of %d answers are yes", jsonWord(a.Action), a.Yes, a.Answers)
		}
	}
	for _, o := range c.OnlyOne {
		line("only the %s rules answer: %s: %s", o.Only, o.comparedQuestion, o.Answer)
	}
	if len(c.Differ) == 0 {
		line("none of %d answers differ", c.Answers)
	} else {
		line("%d of %d answers differ", len(c.Differ), c.Answers)
	}
	if first := c.Unanswered.First; first != nil {
		line("without an answer in either: %d, the first is %s: %s", c.Unanswered.Questions, first.comparedQuestion, printable(first.Why))
	}
	return b.String()
}

// json is the comparison for programs.
func (c *rulesComparison) json() (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", err
	}
	// Everything that can't be printed is within a string.
	return printable(strings.TrimSuffix(b.String(), "\n")) + "\n", nil
}

// comparedWord writes a word as a file for rules test has it.
func comparedWord(s string) string {
	odd := func(r rune) bool { return r == ' ' || r == '"' || !unicode.IsPrint(r) }
	if s == "" || s[0] == '#' || strings.ContainsFunc(s, odd) {
		return jsonWord(s)
	}
	return s
}

// jsonWord is s as a JSON string that can be printed.
func jsonWord(s string) string {
	return `"` + printable(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)) + `"`
}

// printable writes each character that can't be printed as JSON does, with \u.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			_, _ = fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		default:
			_, _ = fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}
