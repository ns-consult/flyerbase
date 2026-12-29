package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
	"time"
	"unicode"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// These tests make up files of flags, each with what flyerbase config check has to say of it.

// checkWord makes up a text that no other test, flag or variant has.
func checkWord() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, 5+rand.IntN(5))
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}

func checkOneOf[T any](of ...T) T { return of[rand.IntN(len(of))] }

// checkEnds is where a piece of targeting can end.
type checkEnds struct {
	texts   map[string]bool // outcomes: a text, "true" or "false"
	noRules map[string]bool // shared rules that aren't there, wherever they are named
	unsure  bool            // an outcome is worked out
}

func (e *checkEnds) add(o checkEnds, ends bool) {
	maps.Copy(e.noRules, o.noRules)
	if ends {
		maps.Copy(e.texts, o.texts)
		e.unsure = e.unsure || o.unsure
	}
}

// checkFile is a file of flags that is made up as it goes, and what is wrong with it.
type checkFile struct {
	flags, rules map[string]any
	other        map[string]any // the file's other fields
	made         map[string]checkEnds
	conditions   []string // the names of the shared rules that are conditions
	outcomes     []string // and of those that have outcomes
	want         map[string]*checkWanted
	refused      bool // if publish refuses it
}

// checkWanted is what has to be said of a flag, or of the file if it has no name.
type checkWanted struct {
	wrong  []checkLine
	unsure bool
}

// checkLine is one mistake.
type checkLine struct {
	quoted []string // all that is in double quotes in it, if that is known
	among  string   // or something that is
	has    string   // or what is somewhere in it
}

func newCheckFile() *checkFile {
	return &checkFile{flags: map[string]any{}, rules: map[string]any{}, other: map[string]any{}, made: map[string]checkEnds{}, want: map[string]*checkWanted{}}
}

func (f *checkFile) wrong(flag string, l checkLine) {
	if f.want[flag] == nil {
		f.want[flag] = &checkWanted{}
	}
	f.want[flag].wrong = append(f.want[flag].wrong, l)
}

// text makes up an outcome that is none of these variants.
func (f *checkFile) text(variants []string) string {
	near := checkOneOf(variants...)
	for _, s := range []string{checkOneOf(near+"s", near[:len(near)-1], strings.ToUpper(near), " "+near, near+" "), checkWord()} {
		if rand.IntN(2) == 0 && s != "" && !slices.Contains(variants, s) {
			return s
		}
	}
	return checkWord() + checkOneOf("", "", " ", `"`, "\\", "\n", "\x1b[31m", "\u0085", "é", "<&>", "'", ": ") + checkWord()
}

// condition is a piece whose outcome counts for nothing here. The texts in it may be variants or not.
func (f *checkFile) condition(variants []string, depth int) (any, checkEnds) {
	e := checkEnds{texts: map[string]bool{}, noRules: map[string]bool{}}
	text := checkOneOf(checkWord(), checkOneOf(variants...))
	about := map[string]any{"var": checkOneOf[any]("country", "flyerbase.uid", []any{"plan", checkWord()})}
	n := rand.IntN(16)
	if depth <= 0 {
		n = rand.IntN(8)
	}
	sub := func(outcome bool) any {
		var v any
		var in checkEnds
		if outcome {
			v, in = f.outcome(variants, depth-1)
		} else {
			v, in = f.condition(variants, depth-1)
		}
		e.add(in, false)
		return v
	}
	switch n {
	case 0:
		return map[string]any{"==": []any{about, text}}, e
	case 1:
		return map[string]any{"in": []any{about, []any{text, checkWord()}}}, e
	case 2:
		return map[string]any{checkOneOf("starts_with", "ends_with"): []any{about, text}}, e
	case 3:
		return map[string]any{"sem_ver": []any{about, ">=", "1.2.3"}}, e
	case 4:
		return about, e
	case 5:
		return checkOneOf[any](true, false, text), e
	case 6:
		return map[string]any{"!=": []any{text, about}}, e
	case 7:
		return map[string]any{">": []any{about, rand.IntN(100)}}, e
	case 8, 9:
		return map[string]any{checkOneOf("and", "or"): []any{sub(false), sub(false)}}, e
	case 10:
		return map[string]any{"!": []any{sub(false)}}, e
	case 11, 12: // the outcomes of what is compared are none of the flag's
		return map[string]any{"===": []any{sub(true), text}}, e
	case 13:
		if rand.IntN(3) == 0 {
			name := checkWord()
			e.noRules[name] = true
			return map[string]any{"$ref": name}, e
		}
	}
	if len(f.conditions) == 0 || rand.IntN(2) == 0 {
		name := checkWord()
		v, in := f.condition(variants, depth-1)
		if _, ok := v.(map[string]any); !ok {
			v = map[string]any{"!": []any{v}}
		}
		f.rules[name], f.made[name] = v, in
		f.conditions = append(f.conditions, name)
	}
	name := checkOneOf(f.conditions...)
	e.add(f.made[name], false)
	return map[string]any{"$ref": name}, e
}

// checkTypos is how many of a hundred outcomes are none of the variants.
const checkTypos = 6

// outcome is a piece that the targeting can end in.
func (f *checkFile) outcome(variants []string, depth int) (any, checkEnds) {
	e := checkEnds{texts: map[string]bool{}, noRules: map[string]bool{}}
	sub := func(outcome bool) any {
		var v any
		var in checkEnds
		if outcome {
			v, in = f.outcome(variants, depth-1)
		} else {
			v, in = f.condition(variants, depth-2)
		}
		e.add(in, outcome)
		return v
	}
	if n := rand.IntN(100); depth <= 0 || n < 25 {
		switch n := rand.IntN(100); {
		case n < checkTypos:
			s := f.text(variants)
			e.texts[s] = true
			return s, e
		case n < checkTypos+3:
			b := rand.IntN(2) == 0
			e.texts[fmt.Sprint(b)] = true
			return b, e
		case n < checkTypos+5:
			e.texts["null"] = true // a text, which isn't the same as null
			return "null", e
		case n < checkTypos+15:
			return nil, e
		case n < checkTypos+18:
			// It is worked out, so the texts in it are no outcomes.
			e.unsure = true
			return checkOneOf(
				func() any { return map[string]any{"var": checkOneOf[any]("variant", []any{"variant", checkWord()})} },
				func() any { return map[string]any{"cat": []any{checkWord(), map[string]any{"var": "n"}}} },
				func() any {
					in, ends := f.outcome(variants, 1)
					e.add(ends, false)
					return map[string]any{"cat": []any{in, checkWord()}}
				})(), e
		}
		s := checkOneOf(variants...)
		e.texts[s] = true
		if s == "true" || s == "false" {
			return checkOneOf[any](s, s == "true"), e
		}
		return s, e
	}
	switch rand.IntN(5) {
	case 0, 1:
		var args []any
		for range 1 + rand.IntN(3) {
			args = append(args, sub(false), sub(true))
		}
		if rand.IntN(4) > 0 {
			args = append(args, sub(true))
		}
		return map[string]any{"if": args}, e
	case 2, 3:
		var args []any
		switch rand.IntN(4) { // what the draw goes by
		case 0:
			args = append(args, checkWord())
		case 1:
			args = append(args, map[string]any{"cat": []any{checkWord(), map[string]any{"var": "targetingKey"}}})
		case 2:
			args = append(args, sub(false))
			if _, ok := args[0].(map[string]any); !ok {
				args[0] = map[string]any{"var": "email"}
			}
		}
		for range 1 + rand.IntN(4) {
			share := []any{sub(true)}
			if rand.IntN(4) > 0 {
				share = append(share, 1+rand.IntN(100))
			}
			args = append(args, share)
		}
		return map[string]any{"fractional": args}, e
	}
	if rand.IntN(12) == 0 {
		name := checkWord()
		e.noRules[name] = true
		return map[string]any{"$ref": name}, e
	}
	// A shared rule, one of this flag's own or one that another flag uses too, whose variants may be others.
	if len(f.outcomes) == 0 || rand.IntN(2) == 0 {
		name := checkWord()
		v, in := f.outcome(variants, depth-1)
		if _, ok := v.(map[string]any); !ok {
			c, cin := f.condition(variants, 0)
			in.add(cin, false)
			v = map[string]any{"if": []any{c, v}}
		}
		f.rules[name], f.made[name] = v, in
		f.outcomes = append(f.outcomes, name)
	}
	name := checkOneOf(f.outcomes...)
	e.add(f.made[name], true)
	return map[string]any{"$ref": name}, e
}

// name makes up the name of another flag.
func (f *checkFile) name() string {
	for {
		s := checkWord() + checkOneOf("", "", "-", "_", ".", "-2") + checkOneOf("", "x")
		if _, twice := f.flags[s]; !twice && s != "" {
			return s
		}
	}
}

// add makes up a flag, and with it what publish refuses if mistakes says so.
func (f *checkFile) add(mistakes bool) {
	name := f.name()
	variants := []string{}
	for _, s := range rand.Perm(9)[:1+rand.IntN(4)] {
		variants = append(variants, []string{"on", "off", "true", "false", "a b", "größer", "off-2", checkWord(), checkWord()}[s])
	}
	values := map[string]any{}
	for i, v := range variants {
		values[v] = checkOneOf[any](i, v, nil, false, []any{checkWord()}, map[string]any{checkWord(): 1.5})
	}
	flag := map[string]any{"state": checkOneOf("ENABLED", "ENABLED", "DISABLED"), "variants": values}
	if rand.IntN(4) > 0 {
		flag["defaultVariant"] = checkOneOf(variants...)
	}
	if rand.IntN(4) == 0 {
		flag["metadata"] = map[string]any{checkWord(): checkWord()}
	}
	wrong := func(l checkLine) { f.wrong(name, l); f.refused = true }
	if rand.IntN(5) > 0 {
		v, ends := f.outcome(variants, 1+rand.IntN(4))
		flag["targeting"] = v
		listed := slices.Sorted(slices.Values(variants))
		for _, s := range slices.Sorted(maps.Keys(ends.texts)) {
			if !slices.Contains(variants, s) {
				f.wrong(name, checkLine{quoted: append([]string{s}, listed...)})
			}
		}
		for _, s := range slices.Sorted(maps.Keys(ends.noRules)) {
			f.wrong(name, checkLine{quoted: []string{s}})
		}
		if ends.unsure {
			if f.want[name] == nil {
				f.want[name] = &checkWanted{}
			}
			f.want[name].unsure = true
		}
	} else if rand.IntN(2) == 0 {
		flag["targeting"] = checkOneOf[any](nil, map[string]any{})
	}
	if !mistakes {
		f.flags[name] = flag
		return
	}
	for range checkOneOf(1, 1, 2, 5) {
		switch rand.IntN(6) {
		case 0:
			s := checkOneOf("defaultVarient", "variant", "enabled") + checkWord()
			flag[s] = checkWord()
			wrong(checkLine{has: s})
		case 1:
			if flag["state"] == "ENABLED" || flag["state"] == "DISABLED" {
				if flag["state"] = checkOneOf[any]("enabled", "ON", "", nil, true, []any{"ENABLED"}); rand.IntN(4) == 0 {
					delete(flag, "state")
				}
				wrong(checkLine{has: "state"})
			}
		case 2:
			if _, ok := flag["metadata"].([]any); !ok {
				flag["metadata"] = []any{checkWord()}
				wrong(checkLine{has: "metadata"})
			}
		case 3, 4:
			s, _ := flag["defaultVariant"].(string)
			if _, there := flag["defaultVariant"]; !there || slices.Contains(variants, s) {
				s = f.text(variants)
				flag["defaultVariant"] = s
				wrong(checkLine{among: s})
			}
		case 5:
			if s, _ := flag["defaultVariant"].(string); slices.Contains(variants, s) {
				flag["defaultVariant"] = checkOneOf[any](1, true, []any{s})
				wrong(checkLine{has: "defaultVariant"})
			}
		}
	}
	if rand.IntN(6) == 0 { // instead of all that
		f.want[name] = nil
		flag = map[string]any{"state": "ENABLED"}
		if v := rand.IntN(5); v < 4 {
			flag["variants"] = []any{map[string]any{}, nil, []any{"on"}, "on"}[v]
		}
		wrong(checkLine{has: "variant"})
	}
	if rand.IntN(8) == 0 {
		bad := checkOneOf("", "-", ".") + name + checkOneOf(" ", "/", "\x1b[2J", "\n", "ö", ": x", `"`, "\u009b")
		if w := f.want[name]; w != nil {
			f.want[bad] = w
			delete(f.want, name)
		}
		name = bad
		wrong(checkLine{})
	}
	f.flags[name] = flag
	if rand.IntN(12) == 0 {
		name = f.name()
		f.flags[name] = checkOneOf[any](7, "on", []any{flag}, true)
		wrong(checkLine{})
	}
}

// bytes writes the file.
func (f *checkFile) bytes(t *testing.T) []byte {
	t.Helper()
	doc := maps.Clone(f.other)
	if doc["flags"] == nil {
		doc["flags"] = f.flags
	}
	if len(f.rules) > 0 {
		doc["$evaluators"] = f.rules
	}
	raw, err := json.MarshalIndent(doc, "", checkOneOf("", "  ", "\t"))
	if err != nil {
		t.Fatal(err)
	}
	if rand.IntN(2) == 0 {
		var b bytes.Buffer
		if err := json.Compact(&b, raw); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	return append(raw, '\n')
}

// checkSaid is a line about a flag, or about the file if Flag is empty.
type checkSaid struct {
	Flag string `json:"flag"`
	Text string `json:"text"`
}

type checkReport struct {
	Flags    *int        `json:"flags"`
	Mistakes []checkSaid `json:"mistakes"`
	CantTell []checkSaid `json:"cantTell"`
}

var checkQuotedText = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// checkUnquote reads a text in double quotes, as JSON or as Go writes it.
func checkUnquote(s string) string {
	var v string
	if json.Unmarshal([]byte(s), &v) == nil {
		return v
	}
	v, _ = strconv.Unquote(s)
	return v
}

// checkRun runs the command for a file, or for the standard input, with a server's address where none is.
func checkRun(t *testing.T, raw []byte, flags ...string) (string, error) {
	t.Helper()
	file, stdin := filepath.Join(t.TempDir(), "flags of "+checkWord()+".json"), "not this one"
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if rand.IntN(3) == 0 {
		file, stdin = "-", string(raw)
	}
	args := []string{"check", file}
	for _, a := range flags {
		args = slices.Insert(args, rand.IntN(len(args)+1), a)
	}
	var out bytes.Buffer
	err := configCmd(append([]string{"-nats", "nats://127.0.0.1:1"}, args...), strings.NewReader(stdin), &out)
	s := out.String()
	if i := strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && (r != '\t' || len(flags) == 0) }); i >= 0 {
		t.Errorf("config check %q prints a character that can't be printed: %q", flags, s[max(0, i-40):min(len(s), i+20)])
	}
	return s, err
}

// checkLines reads what the command prints about the flags, and whether that is in the order of their names.
func checkLines(t *testing.T, out string) (said []checkSaid, last string) {
	t.Helper()
	for l := range strings.Lines(out) {
		l = strings.TrimSuffix(l, "\n")
		if fine := regexp.MustCompile(`^[0-9]+ flags? `); fine.MatchString(l) {
			last += l + "\n"
			continue
		}
		if last != "" {
			t.Errorf("%q comes after %q", l, last)
		}
		name, text, ok := "", "", false
		if at := checkQuotedText.FindStringIndex(l); at != nil && at[0] == 0 {
			name = checkUnquote(l[:at[1]])
			text, ok = strings.CutPrefix(l[at[1]:], ": ")
		} else if name, text, ok = strings.Cut(l, ": "); name == "the file" {
			name = ""
		}
		if !ok || text == "" {
			t.Errorf("not a line about a flag: %q", l)
		}
		if n := len(said); n > 0 && said[n-1].Flag > name {
			t.Errorf("the line about %q comes after the one about %q", name, said[n-1].Flag)
		}
		said = append(said, checkSaid{name, text})
	}
	return said, last
}

// check looks at what the command says of the file.
func (f *checkFile) check(t *testing.T, raw []byte) {
	t.Helper()
	mistakes := 0
	for _, w := range f.want {
		if w != nil {
			mistakes += len(w.wrong)
		}
	}
	out, err := checkRun(t, raw)
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nconfig check of\n%.6000s\nprints\n%.6000s\nand ends with %v", fmt.Sprintf(format, args...), raw, out, err)
	}
	if (err != nil) != (mistakes > 0) {
		fail("there are %d mistakes", mistakes)
	}
	said, last := checkLines(t, out)
	switch {
	case mistakes > 0:
		if last != "" {
			fail("with mistakes it says that flags are fine")
		}
	case len(f.flags) == 1:
		if last != "1 flag is fine\n" {
			fail("want 1 flag is fine")
		}
	default:
		if last != fmt.Sprintf("%d flags are fine\n", len(f.flags)) {
			fail("want %d flags are fine", len(f.flags))
		}
	}
	by := map[string][]string{}
	for _, l := range said {
		by[l.Flag] = append(by[l.Flag], l.Text)
	}
	for name := range by {
		if f.want[name] == nil {
			fail("nothing is wrong with %q", name)
		}
	}
	for name, w := range f.want {
		if w == nil {
			continue
		}
		lines := by[name]
		n := len(lines)
		lines = slices.DeleteFunc(lines, func(l string) bool { return strings.Contains(l, "can't tell") })
		if (n-len(lines) == 1) != w.unsure || n-len(lines) > 1 {
			fail("%d lines for %q say that it can't tell: %v", n-len(lines), name, w.unsure)
		}
		if len(lines) != len(w.wrong) {
			fail("%d lines with a mistake of %q, want %d: %q", len(lines), name, len(w.wrong), w.wrong)
		}
		if !checkFits(w.wrong, lines) {
			fail("the lines for %q are\n%q\nwant one for each of\n%q", name, lines, w.wrong)
		}
	}
	f.checkJSON(t, raw, said, mistakes, fail)
}

func (f *checkFile) checkJSON(t *testing.T, raw []byte, said []checkSaid, mistakes int, fail func(string, ...any)) {
	t.Helper()
	out, err := checkRun(t, raw, "-json")
	var r checkReport
	dec := json.NewDecoder(strings.NewReader(out))
	if e := dec.Decode(&r); e != nil || dec.More() || (err != nil) != (mistakes > 0) {
		fail("-json prints %s and ends with %v (%v)", out, err, e)
	}
	if n := len(f.flags); r.Flags == nil || f.other["flags"] == nil && *r.Flags != n || r.Mistakes == nil || r.CantTell == nil {
		fail("-json has not all of flags (%d), mistakes and cantTell: %s", n, out)
	}
	if len(r.Mistakes) != mistakes || slices.ContainsFunc(r.Mistakes, checkSaid.unsure) || !slices.ContainsFunc(r.CantTell, checkSaid.unsure) && len(r.CantTell) > 0 {
		fail("-json has not the mistakes in mistakes and the others in cantTell: %s", out)
	}
	all := slices.Concat(r.Mistakes, r.CantTell)
	order := func(a, b checkSaid) int { return strings.Compare(a.Flag+"\x00"+a.Text, b.Flag+"\x00"+b.Text) }
	slices.SortFunc(all, order)
	slices.SortFunc(said, order)
	if !slices.Equal(all, said) {
		fail("-json doesn't say the same: %s", out)
	}
}

func (s checkSaid) unsure() bool { return strings.Contains(s.Text, "can't tell") }

// checkFits says whether each mistake has a line of its own.
func checkFits(wrong []checkLine, lines []string) bool {
	if len(wrong) == 0 {
		return true
	}
	for i, l := range lines {
		if wrong[0].is(l) && checkFits(wrong[1:], slices.Concat(lines[:i], lines[i+1:])) {
			return true
		}
	}
	return false
}

// is says whether this is the line of the mistake.
func (l checkLine) is(text string) bool {
	quoted := []string{}
	for _, q := range checkQuotedText.FindAllString(text, -1) {
		quoted = append(quoted, checkUnquote(q))
	}
	if l.quoted != nil {
		slices.Sort(quoted)
		return slices.Equal(slices.Compact(quoted), slices.Compact(slices.Sorted(slices.Values(l.quoted))))
	}
	return strings.Contains(text, l.has) && l.among == "" || l.among != "" && slices.Contains(quoted, l.among)
}

func TestConfigCheckTargeting(t *testing.T) {
	// An operation can compute an outcome without returning one of its
	// arguments. A missing shared rule in that operation still matters.
	for _, op := range []string{"or", "and", "==", "substr"} {
		f := newCheckFile()
		flag := checkWord()
		missing := checkWord() + "\x1b[2J\u009b"
		args := []any{map[string]any{"$ref": missing}, "not a literal outcome"}
		if op == "substr" {
			args[1] = 2
		}
		f.flags[flag] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}, "targeting": map[string]any{op: args}}
		f.wrong(flag, checkLine{quoted: []string{missing}})
		f.want[flag].unsure = true
		f.check(t, f.bytes(t))
	}
	// Two branches can use the same rule. The one typo at the end
	// must be counted once even when there are many routes to it.
	{
		f := newCheckFile()
		var target any = "off"
		for range 16 {
			name := checkWord()
			f.rules[name] = target
			ref := map[string]any{"$ref": name}
			target = map[string]any{"if": []any{map[string]any{"var": "country"}, ref, ref}}
		}
		f.flags["banner"] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}, "targeting": target}
		f.wrong("banner", checkLine{quoted: []string{"off", "on"}})
		f.check(t, f.bytes(t))
	}

	for range 250 {
		f := newCheckFile()
		for range 1 + rand.IntN(5) {
			f.add(false)
		}
		f.check(t, f.bytes(t))
	}
	// Many flags that share their rules are a matter of a moment.
	f := newCheckFile()
	for range 3000 {
		f.add(false)
	}
	raw, start := f.bytes(t), time.Now()
	f.check(t, raw)
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("3,000 flags take %v", d)
	}
}

// What publish refuses is a mistake, all of it, and nothing else is but outcomes that aren't variants and shared rules
// that aren't there. Those publish still takes.
func TestConfigCheckWhatPublishRefuses(t *testing.T) {
	for _, value := range []any{"x", 3, []any{}} {
		f := newCheckFile()
		f.other["$evaluators"] = value
		f.flags["banner"] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}}
		f.wrong("", checkLine{has: "$evaluators"})
		f.check(t, f.bytes(t))
	}
	for _, raw := range []string{`{}`, `{"flags":null}`} {
		f := newCheckFile()
		f.wrong("", checkLine{has: "flags"})
		f.check(t, []byte(raw))
	}
	for _, name := range []string{"", "-" + checkWord(), "." + checkWord()} {
		f := newCheckFile()
		f.flags[name] = map[string]any{"state": "DISABLED", "variants": map[string]any{"on": 1}}
		raw := f.bytes(t)
		out, err := checkRun(t, raw)
		if err == nil || !strings.HasPrefix(out, strconv.Quote(name)+": ") {
			t.Errorf("want a quoted invalid name %q, got %q (%v)", name, out, err)
		}
		f.wrong(name, checkLine{})
		f.check(t, raw)
	}
	for _, variants := range []any{nil, map[string]any{}, []any{"x"}} {
		f := newCheckFile()
		flag, extra := checkWord(), checkWord()
		body := map[string]any{"state": "BAD", "metadata": 123, extra: "unknown"}
		if variants != nil {
			body["variants"] = variants
		}
		f.flags[flag] = body
		for _, field := range []string{"state", "variant", "metadata", extra} {
			f.wrong(flag, checkLine{has: field})
		}
		f.check(t, f.bytes(t))
	}

	nc, _ := testenv.NATS(t)
	for i := range 160 {
		f := newCheckFile()
		for range 1 + rand.IntN(4) {
			f.add(rand.IntN(2) == 0)
		}
		file := func(l checkLine) { f.wrong("", l); f.refused = true }
		switch i % 10 {
		case 0:
			s := checkWord()
			f.other[s] = checkWord()
			file(checkLine{has: s})
		case 1:
			f.other["metadata"] = checkOneOf[any]("x", []any{1})
			file(checkLine{has: "metadata"})
		case 2:
			f.other["$schema"] = 4
			file(checkLine{has: "$schema"})
		case 3:
			f = newCheckFile()
			file = func(l checkLine) { f.wrong("", l); f.refused = true }
			f.other["flags"] = checkOneOf[any](map[string]any{}, []any{map[string]any{}}, "banner")
			file(checkLine{has: "flags"})
			if rand.IntN(2) == 0 {
				f.other["metadata"] = "x"
				file(checkLine{has: "metadata"})
			}
		case 4:
			f.other["$schema"], f.other["metadata"] = "https://flagd.dev/schema/v0/flags.json", map[string]any{checkWord(): 1}
		}
		raw := f.bytes(t)
		f.check(t, raw)
		var out bytes.Buffer
		err := configCmd([]string{"publish", "web", "-", "-dry-run", "-nats", nc.ConnectedUrl()}, bytes.NewReader(raw), &out)
		if (err != nil) != f.refused {
			t.Fatalf("publish -dry-run of\n%s\nends with %v", raw, err)
		}
	}
	typo := `{"flags": {"a": {"state": "ENABLED", "variants": {"on": 1}, "targeting": {"if": [{"$ref": "x"}, "onn"]}}}}`
	var out bytes.Buffer
	if err := configCmd([]string{"publish", "web", "-", "-nats", nc.ConnectedUrl()}, strings.NewReader(typo), &out); err != nil || !strings.Contains(out.String(), "published") {
		t.Errorf("publish of a flag whose targeting has a typo: %q, %v", out.String(), err)
	}
}

// A shared rule that leads back to itself is a mistake, and the command comes to an end.
func TestConfigCheckRulesInACircle(t *testing.T) {
	// A shared rule refers back to itself. The other branch
	// of the same expression also has a mistake. Check both formats.
	{
		f := newCheckFile()
		loop, flag := checkWord()+"\x1b[2J", checkWord()
		branches := []any{map[string]any{"var": "country"}, map[string]any{"$ref": loop}, "off"}
		f.rules[loop] = map[string]any{"if": branches}
		f.flags[flag] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}, "targeting": map[string]any{"$ref": loop}}
		f.wrong(flag, checkLine{quoted: []string{loop}})
		f.wrong(flag, checkLine{quoted: []string{"on", "off"}})
		f.check(t, f.bytes(t))
	}

	for _, size := range []int{1, 2, 3, 7} {
		for _, inCondition := range []bool{false, true} {
			f, names := newCheckFile(), []string{}
			for range size {
				names = append(names, checkWord())
			}
			for i, n := range names {
				next := map[string]any{"$ref": names[(i+1)%size]}
				if f.rules[n] = map[string]any{"if": []any{map[string]any{"var": "x"}, "on", next}}; inCondition {
					f.rules[n] = map[string]any{"if": []any{map[string]any{"!": []any{next}}, "on"}}
				}
			}
			flag, fine := checkWord(), checkWord()
			f.flags[flag] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}, "targeting": map[string]any{"$ref": names[0]}}
			f.flags[fine] = map[string]any{"state": "ENABLED", "variants": map[string]any{"on": 1}, "targeting": "on"}
			type result struct {
				out string
				err error
			}
			done := make(chan result, 1)
			raw := f.bytes(t)
			go func() {
				var out bytes.Buffer
				err := configCmd([]string{"check", "-"}, bytes.NewReader(raw), &out)
				done <- result{out.String(), err}
			}()
			select {
			case r := <-done:
				said, _ := checkLines(t, r.out)
				if len(said) == 0 || r.err == nil {
					t.Fatalf("config check of a circle of %d rules prints %q and ends with %v", size, r.out, r.err)
				}
				for _, l := range said {
					if l.Flag != flag || !slices.ContainsFunc(names, func(n string) bool { return checkLine{quoted: []string{n}}.is(l.Text) }) {
						t.Errorf("config check of a circle of %d rules prints %q", size, r.out)
					}
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("config check of a circle of %d rules doesn't end", size)
			}
		}
	}
}

// checkBrokenPipe is an output that nobody reads.
type checkBrokenPipe struct{}

func (checkBrokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestConfigCheckRefuses(t *testing.T) {
	good := `{"flags": {"a": {"state": "ENABLED", "variants": {"on": 1}, "targeting": "on"}}}`
	if out, err := checkRun(t, []byte(good)); err != nil || out != "1 flag is fine\n" {
		t.Fatalf("config check of a good file: %q, %v", out, err)
	}
	for _, raw := range []string{"", "{", good[:len(good)-1], `{"flags": {"a": }}`, "[]", `"flags"`, "7", "null", "true", "false", good + " trailing", good + good, "# flags\n" + good} {
		for _, flags := range [][]string{nil, {"-json"}} {
			if out, err := checkRun(t, []byte(raw), flags...); err == nil || strings.Contains(out, "fine") {
				t.Errorf("config check %q of %q: %q, %v", flags, raw, out, err)
			}
		}
	}
	file := filepath.Join(t.TempDir(), "flags.json")
	if err := os.WriteFile(file, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = quiet
	defer func() { os.Stderr = stderr; _ = quiet.Close() }()
	for _, args := range [][]string{{"check"}, {"check", file, file}, {"check", file, "-dry-run"}, {"check", file + "x"}, {"check", filepath.Dir(file)}} {
		var out bytes.Buffer
		if err := configCmd(args, strings.NewReader(good), &out); err == nil || out.Len() > 0 {
			t.Errorf("config %q: %q, %v", args, out.String(), err)
		}
	}
	for _, args := range [][]string{{"check", file}, {"check", file, "-json"}} {
		if err := configCmd(args, strings.NewReader(""), checkBrokenPipe{}); err == nil {
			t.Errorf("config %q succeeds though its output can't be written", args)
		}
	}
}

func TestConfigCheckDocs(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	_ = configCmd(nil, strings.NewReader(""), &bytes.Buffer{})
	os.Stderr = stderr
	_ = w.Close()
	var help bytes.Buffer
	if _, err := help.ReadFrom(r); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^ +check <file\|->`).MatchString(help.String()) {
		t.Errorf("the help of flyerbase config has no line for check <file|->:\n%s", help.String())
	}
	docs, err := os.ReadFile("../../docs/config.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"flyerbase config check ", "`fractional`", "can't tell", "`mistakes`", "`cantTell`"} {
		if !strings.Contains(string(docs), s) {
			t.Errorf("docs/config.md doesn't have %q", s)
		}
	}
}

func TestConfigCheckDemo(t *testing.T) {
	typo := `{"flags": {
  "banner": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
    "targeting": {"if": [{"==": [{"var": "country"}, "de"]}, "onn", "off"]}},
  "page-size": {"state": "ENABLED", "variants": {"few": 20, "many": 80}, "defaultVariant": "fw"}
}}`
	fine := strings.NewReplacer(`"onn"`, `"on"`, `"fw"`, `"few"`).Replace(typo)
	run := func(file string) (string, error) {
		var out bytes.Buffer
		err := configCmd([]string{"check", "-"}, strings.NewReader(file), &out)
		fmt.Printf("$ flyerbase config check flags.json\n%s", out.String())
		if err != nil {
			fmt.Println("(it ends with an error)")
		}
		return out.String(), err
	}
	fmt.Println("In flags.json the banner is meant for Germany, and its targeting says \"onn\" instead of \"on\".")
	fmt.Println("page-size has a default that isn't one of its variants.")
	stderr := os.Stderr
	if quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = quiet
		defer func() { os.Stderr = stderr; _ = quiet.Close() }()
	}
	out, err := run(typo)
	said, _ := checkLines(t, out)
	if err == nil || len(said) != 2 || said[0].Flag != "banner" || !(checkLine{quoted: []string{"onn", "on", "off"}}).is(said[0].Text) ||
		said[1].Flag != "page-size" || !(checkLine{among: "fw"}).is(said[1].Text) {
		t.Errorf("config check of a file with two typos: %q, %v", out, err)
	}
	fmt.Println("\nBoth are mended:")
	if out, err := run(fine); err != nil || out != "2 flags are fine\n" {
		t.Errorf("config check of the mended file: %q, %v", out, err)
	}
}
