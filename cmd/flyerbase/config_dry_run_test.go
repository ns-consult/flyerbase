package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// flagChangeEnv has this test binary be flyerbase itself.
const flagChangeEnv = "FLYERBASE_TEST_FLAG_CHANGE"

func init() {
	if os.Getenv(flagChangeEnv) != "" {
		_ = os.Unsetenv(flagChangeEnv)
		main()
		os.Exit(0)
	}
}

// flagChangeObject is a JSON object of a flag set.
type flagChangeObject = map[string]any

// flagChangeCloud is a NATS server with one environment's flag sets.
type flagChangeCloud struct {
	t            *testing.T
	nc           *nats.Conn
	js           jetstream.JetStream
	project, env string
}

func newFlagChangeCloud(t *testing.T) *flagChangeCloud {
	t.Helper()
	nc, js := testenv.NATS(t)
	return &flagChangeCloud{t: t, nc: nc, js: js, project: flagChangeWord("p"), env: flagChangeWord("e")}
}

// run calls the config command in this process.
func (c *flagChangeCloud) run(stdin string, args ...string) (string, error) {
	var out bytes.Buffer
	args = append(args, "-nats", c.nc.ConnectedUrl(), "-project", c.project, "-env", c.env)
	err := configCmd(args, strings.NewReader(stdin), &out)
	return out.String(), err
}

// publish publishes a flag set and gives its revision.
func (c *flagChangeCloud) publish(set, doc string) config.Updated {
	c.t.Helper()
	out, err := c.run(doc, "publish", set, "-", "-json")
	var u config.Updated
	if err == nil {
		err = json.Unmarshal([]byte(out), &u)
	}
	if err != nil || u.Revision == "" {
		c.t.Fatalf("publishing\n%s\nprints %q: %v", doc, out, err)
	}
	return u
}

// listens gets whatever is sent from here on, by any connection: it waits until the server
// knows of it.
func (c *flagChangeCloud) listens() *nats.Subscription {
	c.t.Helper()
	sent, err := c.nc.SubscribeSync("fb.>")
	if err == nil {
		err = c.nc.Flush()
	}
	if err != nil {
		c.t.Fatal(err)
	}
	return sent
}

// streams says what is in NATS: the streams, how they are set up and what they hold.
func (c *flagChangeCloud) streams() string {
	c.t.Helper()
	var all []string
	l := c.js.ListStreams(c.t.Context())
	for i := range l.Info() {
		all = append(all, fmt.Sprintf("%s: %d replicas, %d kept of each, %d messages, %d to %d", i.Config.Name,
			i.Config.Replicas, i.Config.MaxMsgsPerSubject, i.State.Msgs, i.State.FirstSeq, i.State.LastSeq))
	}
	if err := l.Err(); err != nil {
		c.t.Fatal(err)
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

// dry runs publish -dry-run, from a file or the standard input and with the flag in any place.
// Whatever comes of it, NATS has to be as before.
func (c *flagChangeCloud) dry(set, doc string) (string, error) {
	c.t.Helper()
	stdin, args := doc, []string{"publish", set, "-"}
	if rand.IntN(2) == 0 {
		stdin, args[2] = "", filepath.Join(c.t.TempDir(), "flags.json")
		if err := os.WriteFile(args[2], []byte(doc), 0o600); err != nil {
			c.t.Fatal(err)
		}
	}
	args = slices.Insert(args, rand.IntN(len(args)+1), "-dry-run")
	before := c.streams()
	out, err := c.run(stdin, args...)
	if after := c.streams(); after != before {
		c.t.Errorf("config %q has changed what is in NATS, from\n%s\nto\n%s", args, before, after)
	}
	return out, err
}

// prints fails the test unless the dry run of doc prints exactly these lines.
func (c *flagChangeCloud) prints(set, doc string, want ...string) {
	c.t.Helper()
	out, err := c.dry(set, doc)
	if err != nil {
		c.t.Errorf("the dry run of\n%s\nis an error: %v", doc, err)
		return
	}
	if all := strings.Join(want, "\n") + "\n"; out != all {
		c.t.Errorf("the dry run of\n%s\nprints\n%s\nwant\n%s", doc, out, all)
	}
}

// compared is prints with the lines that are always there around these.
func (c *flagChangeCloud) compared(set, revision, doc string, want ...string) {
	c.t.Helper()
	head := set + " compared with revision " + revision + ":"
	if revision == "" {
		head = set + " has no revision yet:"
	}
	c.prints(set, doc, append(append([]string{head}, want...), "Nothing was published.")...)
}

// flagChangeWord makes up a word, another one at each call, which can also be a flag's name.
func flagChangeWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz0123456789"
	b := []byte(begin)
	for range 6 + rand.IntN(5) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

// flagChangeFlagName makes up the name of a flag.
func flagChangeFlagName() string {
	return flagChangeWord([]string{"a", "B", "c", "Z", "_", "7", "new-", "app.", "x_"}[rand.IntN(9)])
}

// flagChangeText makes up a text with the characters that targeting and names have, too.
func flagChangeText() string {
	odd := []string{" ", "<", ">", "&", `"`, `\`, "é", "日本", "\n", "'", " - ", "%", "$", "/", "\x01"}
	return flagChangeWord(string("aMz"[rand.IntN(3)])) + odd[rand.IntN(len(odd))] + flagChangeWord("")
}

// flagChangeValue makes up a value, of each type that JSON has but null.
func flagChangeValue() any {
	switch rand.IntN(7) {
	case 6:
		return []float64{1e-7, 1e21, 1234567890}[rand.IntN(3)]
	case 0:
		return flagChangeText()
	case 1:
		return rand.IntN(2) == 0
	case 2:
		return float64(rand.IntN(1_000_000) + 2)
	case 3:
		return float64(rand.IntN(1_000_000)) + 0.25
	case 4:
		return []any{flagChangeText(), float64(rand.IntN(100)), nil}
	default:
		return flagChangeObject{flagChangeText(): flagChangeWord(""), "b": flagChangeObject{"z": true, "a": []any{}}}
	}
}

// flagChangeTargeting makes up a flag's targeting that uses no shared condition.
func flagChangeTargeting() any {
	last := any(nil)
	if rand.IntN(4) == 0 { // some are long
		last = strings.Repeat(flagChangeText(), 200)
	}
	return flagChangeObject{"if": []any{
		flagChangeObject{[]string{"<", ">=", "==", "in"}[rand.IntN(4)]: []any{flagChangeObject{"var": flagChangeWord("")}, float64(rand.IntN(1000))}},
		flagChangeText(), last}}
}

// flagChangeFlag makes up a flag that has everything a flag can have.
func flagChangeFlag() flagChangeObject {
	variants := flagChangeObject{}
	for range 2 + rand.IntN(3) {
		variants[flagChangeText()] = flagChangeValue()
	}
	return flagChangeObject{
		"state": []string{"ENABLED", "DISABLED"}[rand.IntN(2)], "variants": variants,
		"defaultVariant": slices.Collect(maps.Keys(variants))[0], "targeting": flagChangeTargeting(),
		"metadata": flagChangeObject{flagChangeText(): flagChangeText(), "n": float64(rand.IntN(1000))},
	}
}

// flagChangeCopy is a copy with nothing in common.
func flagChangeCopy(v any) any {
	switch v := v.(type) {
	case flagChangeObject:
		c := flagChangeObject{}
		for k, x := range v {
			c[k] = flagChangeCopy(x)
		}
		return c
	case []any:
		c := make([]any, len(v))
		for i, x := range v {
			c[i] = flagChangeCopy(x)
		}
		return c
	}
	return v
}

// flagChangeLine is a value as it has to be printed: JSON on one line, its keys sorted.
func flagChangeLine(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// flagChangeFile writes a value as a person or a program might: the keys in any order, any
// space between, and numbers and characters in any of the ways that JSON has.
func flagChangeFile(v any) string {
	var b strings.Builder
	space := func() { b.WriteString([]string{"", "", " ", "\n  ", "\t"}[rand.IntN(5)]) }
	var write func(v any)
	write = func(v any) {
		space()
		switch v := v.(type) {
		case flagChangeObject:
			b.WriteString("{")
			keys := slices.Collect(maps.Keys(v))
			rand.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
			for i, k := range keys {
				if i > 0 {
					b.WriteString(",")
				}
				space()
				b.WriteString(flagChangeLine(k))
				space()
				b.WriteString(":")
				write(v[k])
			}
			space()
			b.WriteString("}")
		case []any:
			b.WriteString("[")
			for i, x := range v {
				if i > 0 {
					b.WriteString(",")
				}
				write(x)
			}
			space()
			b.WriteString("]")
		case float64:
			s := strconv.FormatFloat(v, 'f', -1, 64)
			if !strings.Contains(s, ".") {
				s += []string{"", ".0", "e0", ".00E+0"}[rand.IntN(4)]
			}
			b.WriteString(s)
		default:
			if raw, err := json.Marshal(v); err == nil && rand.IntN(2) == 0 {
				b.Write(raw) // with < as \u003c
			} else {
				b.WriteString(flagChangeLine(v))
			}
		}
		space()
	}
	write(v)
	return b.String()
}

// flagChangeKind changes one thing of a flag, and gives the lines that say so.
type flagChangeKind struct {
	name   string
	change func(f flagChangeObject) []string
}

// flagChangeLines are the lines for one thing that changed. A value that isn't there is no line.
func flagChangeLines(indent, name string, before, after any) []string {
	lines := []string{indent + name}
	if before != nil {
		lines = append(lines, indent+"  - "+flagChangeLine(before))
	}
	if after != nil {
		lines = append(lines, indent+"  + "+flagChangeLine(after))
	}
	return lines
}

// flagChangeNull is a null that is there.
var flagChangeNull = json.RawMessage("null")

// flagChangeField changes, adds or takes away one of a flag's fields.
func flagChangeField(name string, to func(f flagChangeObject) any) func(f flagChangeObject) []string {
	return func(f flagChangeObject) []string {
		before, after := f[name], to(f)
		if after == nil {
			delete(f, name)
		} else {
			f[name] = after
		}
		return flagChangeLines("  ", name, before, after)
	}
}

// flagChangeVariant changes, adds or takes away one variant, which isn't the default.
func flagChangeVariant(before, after any) func(f flagChangeObject) []string {
	return func(f flagChangeObject) []string {
		name, variants := flagChangeText(), f["variants"].(flagChangeObject)
		if before != nil {
			// The flag was published with it.
			f["had"].(flagChangeObject)["variants"].(flagChangeObject)[name] = before
		}
		if after != nil {
			variants[name] = after
		}
		return flagChangeLines("  ", "variant "+flagChangeLine(name), before, after)
	}
}

// flagChangeKinds are all that can change of a flag. A flag has at "had" what it was before.
func flagChangeKinds() []flagChangeKind {
	none := func(flagChangeObject) any { return nil }
	had := func(name string, after func(before any) any) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			return flagChangeField(name, func(f flagChangeObject) any { return after(flagChangeCopy(f[name])) })(f)
		}
	}
	added := func(name string) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			delete(f["had"].(flagChangeObject), name)
			return flagChangeLines("  ", name, nil, f[name])
		}
	}
	// Empty is as good as absent: emptied has a value become that, and filled the other way round.
	emptied := func(name string, empty any) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			before := f[name]
			f[name] = empty
			return flagChangeLines("  ", name, before, nil)
		}
	}
	filled := func(name string, empty any) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			f["had"].(flagChangeObject)[name] = empty
			return flagChangeLines("  ", name, nil, f[name])
		}
	}
	// was has the flag published with another value than the file's.
	was := func(name string, before any) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			f["had"].(flagChangeObject)[name] = before
			return flagChangeLines("  ", name, before, f[name])
		}
	}
	// besides changes the state, and has nothing else to say of two fields that are empty on one side.
	besides := func(inFile bool) func(flagChangeObject) []string {
		return func(f flagChangeObject) []string {
			had := f["had"].(flagChangeObject)
			empty, absent := had, f
			if inFile {
				empty, absent = f, had
			}
			empty["metadata"], empty["defaultVariant"] = flagChangeObject{}, ""
			delete(absent, "metadata")
			delete(absent, "defaultVariant")
			f["state"], had["state"] = "ENABLED", "DISABLED"
			return flagChangeLines("  ", "state", "DISABLED", "ENABLED")
		}
	}
	list := []any{flagChangeText(), "b", float64(3)}
	return []flagChangeKind{
		{"state", flagChangeField("state", func(f flagChangeObject) any {
			return map[any]string{"ENABLED": "DISABLED", "DISABLED": "ENABLED"}[f["state"]]
		})},
		{"another default", flagChangeField("defaultVariant", func(f flagChangeObject) any {
			for k := range f["variants"].(flagChangeObject) {
				if k != f["defaultVariant"] {
					return k
				}
			}
			panic("a flag has two variants at least")
		})},
		{"no default any more", flagChangeField("defaultVariant", none)},
		{"a default that is empty now", emptied("defaultVariant", "")},
		{"a default that was empty", filled("defaultVariant", "")},
		{"a default", added("defaultVariant")},
		{"other targeting", flagChangeField("targeting", func(flagChangeObject) any { return flagChangeTargeting() })},
		{"one number in the targeting", had("targeting", func(v any) any {
			for _, args := range v.(flagChangeObject)["if"].([]any)[0].(flagChangeObject) {
				args.([]any)[1] = args.([]any)[1].(float64) + 0.5
			}
			return v
		})},
		{"targeting in another order", had("targeting", func(v any) any {
			slices.Reverse(v.(flagChangeObject)["if"].([]any))
			return v
		})},
		{"no targeting any more", flagChangeField("targeting", none)},
		{"targeting", added("targeting")},
		{"targeting that is null now", flagChangeField("targeting", func(flagChangeObject) any { return flagChangeNull })},
		{"targeting that is an empty object now", flagChangeField("targeting", func(flagChangeObject) any { return flagChangeObject{} })},
		{"targeting that was null", was("targeting", flagChangeNull)},
		{"targeting that was an empty object", was("targeting", flagChangeObject{})},
		{"targeting that was null less", func(f flagChangeObject) []string {
			delete(f, "targeting")
			return was("targeting", flagChangeNull)(f)
		}},
		{"targeting that is null", func(f flagChangeObject) []string {
			f["targeting"] = flagChangeNull
			return added("targeting")(f)
		}},
		{"other metadata", had("metadata", func(v any) any {
			v.(flagChangeObject)["n"] = "n"
			return v
		})},
		{"no metadata any more", flagChangeField("metadata", none)},
		{"metadata that is empty now", emptied("metadata", flagChangeObject{})},
		{"metadata that was empty", filled("metadata", flagChangeObject{})},
		{"metadata", added("metadata")},
		{"a variant more", flagChangeVariant(nil, flagChangeValue())},
		{"a variant that is null more", flagChangeVariant(nil, flagChangeNull)},
		{"a variant less", flagChangeVariant(flagChangeValue(), nil)},
		{"a variant that was null less", flagChangeVariant(flagChangeNull, nil)},
		{"another text", flagChangeVariant(flagChangeText(), flagChangeText())},
		{"another number", flagChangeVariant(float64(7), 7.5)},
		{"a tiny and a huge number", flagChangeVariant(1e-7, 1e21)},
		{"another type", flagChangeVariant(float64(1), "1")},
		{"yes or no", flagChangeVariant(false, true)},
		{"null no more", flagChangeVariant(flagChangeNull, false)},
		{"something inside", flagChangeVariant(flagChangeObject{"a": flagChangeObject{"b": list}},
			flagChangeObject{"a": flagChangeObject{"b": []any{list[0], "b", float64(4)}}})},
		{"another order", flagChangeVariant(list, []any{list[1], list[0], list[2]})},
		{"the state, and empty fields in the file", besides(true)},
		{"the state, and empty fields before", besides(false)},
	}
}

// flagChangeMade is a flag before and after some changes, and the lines that tell of them.
func flagChangeMade(kinds ...flagChangeKind) (before, after flagChangeObject, lines []string) {
	before = flagChangeFlag()
	after = flagChangeCopy(before).(flagChangeObject)
	after["had"] = before
	by := map[string][]string{}
	for _, k := range kinds {
		ls := k.change(after)
		by[ls[0]] = ls
	}
	delete(after, "had")
	// The variants stand between the state and the default, by their names.
	var variants []string
	for _, name := range slices.Sorted(maps.Keys(flagChangeBoth(before["variants"], after["variants"]))) {
		variants = append(variants, by["  variant "+flagChangeLine(name)]...)
	}
	lines = append(append(lines, by["  state"]...), variants...)
	for _, name := range []string{"defaultVariant", "targeting", "metadata"} {
		lines = append(lines, by["  "+name]...)
	}
	return before, after, lines
}

func flagChangeBoth(a, b any) flagChangeObject {
	both := maps.Clone(a.(flagChangeObject))
	maps.Copy(both, b.(flagChangeObject))
	return both
}

// Each thing that can change of a flag, by itself and with others, is named with the old and
// the new value.
func TestFlagChangeNamesWhatChanged(t *testing.T) {
	c := newFlagChangeCloud(t)
	kinds := flagChangeKinds()
	for _, k := range kinds {
		set, name := flagChangeWord("s"), flagChangeFlagName()
		before, after, lines := flagChangeMade(k)
		same := flagChangeFlag()
		u := c.publish(set, flagChangeFile(flagChangeObject{"flags": flagChangeObject{name: before, "same": same}}))
		c.compared(set, u.Revision, flagChangeFile(flagChangeObject{"flags": flagChangeObject{name: after, "same": same}}),
			append([]string{"changed flag: " + name}, lines...)...)
		if t.Failed() {
			t.Fatalf("this was about %s", k.name)
		}
	}
	// Many flags, most of them with several changes.
	pick := func(from, to string) flagChangeKind {
		i := slices.IndexFunc(kinds, func(k flagChangeKind) bool { return k.name == from })
		j := slices.IndexFunc(kinds, func(k flagChangeKind) bool { return k.name == to })
		return kinds[i+rand.IntN(j-i+1)]
	}
	for range 5 {
		set := flagChangeWord("s")
		old, file, want := flagChangeObject{}, flagChangeObject{}, map[string][]string{}
		for range 12 {
			var some []flagChangeKind
			for _, k := range []flagChangeKind{pick("state", "state"), pick("another default", "a default"),
				pick("other targeting", "targeting that is null"), pick("other metadata", "metadata"),
				pick("a variant more", "another order"), pick("a variant more", "another order"), pick("a variant more", "another order")} {
				if rand.IntN(3) > 0 {
					some = append(some, k)
				}
			}
			name := flagChangeFlagName()
			before, after, lines := flagChangeMade(some...)
			old[name], file[name] = before, after
			if lines != nil {
				want[name] = append([]string{"changed flag: " + name}, lines...)
			}
		}
		var lines []string
		for _, name := range slices.Sorted(maps.Keys(want)) {
			lines = append(lines, want[name]...)
		}
		if lines == nil {
			lines = []string{"no change"}
		}
		u := c.publish(set, flagChangeFile(flagChangeObject{"flags": old}))
		c.compared(set, u.Revision, flagChangeFile(flagChangeObject{"flags": file}), lines...)
	}
}

// New flags come first, then those that are gone, then those that changed.
func TestFlagChangeNewAndGoneFlags(t *testing.T) {
	c := newFlagChangeCloud(t)
	for _, n := range [][3]int{{1, 0, 0}, {0, 1, 0}, {1, 1, 0}, {5, 0, 3}, {0, 6, 2}, {4, 5, 3}, {12, 11, 2}} {
		set := flagChangeWord("s")
		stays := flagChangeFlag()
		old, file := flagChangeObject{"stays": stays}, flagChangeObject{"stays": stays}
		added, gone, changed := map[string]bool{}, map[string]bool{}, map[string][]string{}
		for range n[0] {
			name := flagChangeFlagName()
			file[name], added[name] = flagChangeFlag(), true
		}
		for range n[1] {
			name := flagChangeFlagName()
			old[name], gone[name] = flagChangeFlag(), true
		}
		for range n[2] {
			name := flagChangeFlagName()
			old[name], file[name], changed[name] = flagChangeMade(flagChangeKinds()[0])
		}
		var want []string
		for _, name := range slices.Sorted(maps.Keys(added)) {
			want = append(want, "new flag: "+name)
		}
		for _, name := range slices.Sorted(maps.Keys(gone)) {
			want = append(want, "gone flag: "+name)
		}
		for _, name := range slices.Sorted(maps.Keys(changed)) {
			want = append(append(want, "changed flag: "+name), changed[name]...)
		}
		u := c.publish(set, flagChangeFile(flagChangeObject{"flags": old}))
		c.compared(set, u.Revision, flagChangeFile(flagChangeObject{"flags": file}), want...)
	}
}

// flagChangeUses is a flag whose targeting refers to a shared condition, not always at the top.
func flagChangeUses(condition string) flagChangeObject {
	f := flagChangeFlag()
	ref := flagChangeObject{"$ref": condition}
	f["targeting"] = []any{
		ref,
		flagChangeObject{"!": ref},
		flagChangeObject{"a": true, "b": []any{}, "c": flagChangeObject{"d": "e", "f": ref, "g": nil}, "h": "i"},
		flagChangeObject{"if": []any{ref, "a", "b"}},
		flagChangeObject{"if": []any{flagChangeObject{"==": []any{"x", "y"}}, "a", flagChangeObject{"!": []any{flagChangeObject{"or": []any{false, ref}}}}}},
	}[rand.IntN(5)]
	return f
}

// flagChangeRefers is a condition that refers to others.
func flagChangeRefers(conditions ...string) flagChangeObject {
	all := []any{flagChangeObject{"==": []any{flagChangeObject{"var": flagChangeWord("")}, flagChangeText()}}}
	for _, c := range conditions {
		ref := flagChangeObject{"$ref": c}
		all = append(all, []any{ref, flagChangeObject{"!": ref}, flagChangeObject{"!": []any{ref}}}[rand.IntN(3)])
	}
	return flagChangeObject{[]string{"and", "or"}[rand.IntN(2)]: all}
}

func flagChangeCondition(name string, before, after any, flags ...string) []string {
	slices.Sort(flags)
	used := strings.Join(flags, ", ")
	if used == "" {
		used = "no flag"
	}
	return append(flagChangeLines("", "changed condition: "+flagChangeLine(name), before, after), "  used by: "+used)
}

// A shared condition that changed is named with every flag that uses it.
func TestFlagChangeSharedConditions(t *testing.T) {
	c := newFlagChangeCloud(t)
	for range 4 {
		// chain[0] changes. Each of the others refers to the one before it.
		var chain []string
		for range 14 {
			chain = append(chain, flagChangeText())
		}
		staff := chain[0]
		top, left, right, holds, held, mentions := flagChangeText(), flagChangeText(), flagChangeText(), flagChangeText(), flagChangeText(), flagChangeText()
		nullMore, nullLess, nullNow, nullBefore, emptyNow := flagChangeText(), flagChangeText(), flagChangeText(), flagChangeText(), flagChangeText()
		unused, added, gone, lost, longer, ring, ring2 := flagChangeText(), flagChangeText(), flagChangeText(),
			flagChangeText(), staff+"s", flagChangeText(), flagChangeText()
		oldConditions := flagChangeObject{
			staff: flagChangeRefers(), unused: flagChangeRefers(), gone: flagChangeRefers(), lost: flagChangeRefers(),
			longer: flagChangeRefers(), ring: flagChangeRefers(ring2), ring2: flagChangeRefers(ring),
			// Two ways lead from the top to the same condition.
			top: flagChangeRefers(left, right, left), left: flagChangeRefers(staff), right: flagChangeRefers(staff),
			// One that stays refers to one that goes.
			holds: flagChangeRefers(held), held: flagChangeRefers(),
			// This one has the names of others in it, and refers to none.
			mentions: flagChangeObject{"or": []any{unused, flagChangeObject{"var": unused}, flagChangeObject{"in": []any{gone, []any{"$ref", unused}}}, flagChangeObject{unused: gone}}},
			nullLess: flagChangeNull, nullNow: flagChangeRefers(), nullBefore: flagChangeNull, emptyNow: flagChangeRefers(),
		}
		for i := 1; i < len(chain); i++ {
			oldConditions[chain[i]] = flagChangeRefers(chain[i-1])
		}
		conditions := flagChangeCopy(oldConditions).(flagChangeObject)
		conditions[staff], conditions[unused] = flagChangeRefers(), flagChangeRefers()
		conditions[added], conditions[ring] = flagChangeRefers(), flagChangeRefers(ring2)
		delete(conditions, gone)
		delete(conditions, lost)
		delete(conditions, held)
		delete(conditions, nullLess)
		conditions[nullMore], conditions[nullNow], conditions[nullBefore], conditions[emptyNow] = flagChangeNull, flagChangeNull, flagChangeRefers(), flagChangeObject{}

		name := map[string]string{}
		for _, k := range []string{"direct", "off", "second", "last", "added", "lost", "ring", "ring2", "longer", "says", "none", "new", "top", "twice", "holds", "mentions", "null"} {
			name[k] = flagChangeFlagName()
		}
		says := flagChangeFlag()
		says["targeting"] = flagChangeObject{"if": []any{flagChangeObject{"==": []any{flagChangeObject{"var": staff}, staff}}, staff, nil}}
		says["metadata"] = flagChangeObject{"about": staff, staff: true, "$ref": staff}
		off := flagChangeUses(staff)
		off["state"] = "DISABLED"
		twice := flagChangeUses(staff)
		twice["targeting"] = flagChangeObject{"if": []any{flagChangeObject{"$ref": staff}, flagChangeObject{"$ref": left}, twice["targeting"], flagChangeObject{"$ref": staff}}}
		oldFlags := flagChangeObject{
			name["top"]: flagChangeUses(top), name["twice"]: twice, name["holds"]: flagChangeUses(holds), name["mentions"]: flagChangeUses(mentions),
			name["null"]:   flagChangeUses(nullMore),
			name["direct"]: flagChangeUses(staff), name["off"]: off, name["second"]: flagChangeUses(chain[1]),
			name["last"]: flagChangeUses(chain[len(chain)-1]), name["added"]: flagChangeUses(added), name["lost"]: flagChangeUses(lost),
			name["ring"]: flagChangeUses(ring), name["ring2"]: flagChangeUses(ring2), name["longer"]: flagChangeUses(longer),
			name["says"]: says, name["none"]: flagChangeFlag(),
		}
		flags := flagChangeCopy(oldFlags).(flagChangeObject)
		flags[name["new"]] = flagChangeUses(chain[2])

		by := map[string][]string{
			staff:  flagChangeCondition(staff, oldConditions[staff], conditions[staff], name["direct"], name["off"], name["second"], name["last"], name["new"], name["top"], name["twice"]),
			unused: flagChangeCondition(unused, oldConditions[unused], conditions[unused]),
			added:  flagChangeCondition(added, nil, conditions[added], name["added"]),
			gone:   flagChangeCondition(gone, oldConditions[gone], nil),
			lost:   flagChangeCondition(lost, oldConditions[lost], nil, name["lost"]),
			ring:   flagChangeCondition(ring, oldConditions[ring], conditions[ring], name["ring"], name["ring2"]),
		}
		by[held] = flagChangeCondition(held, oldConditions[held], nil, name["holds"])
		by[nullMore] = flagChangeCondition(nullMore, nil, flagChangeNull, name["null"])
		by[nullLess] = flagChangeCondition(nullLess, flagChangeNull, nil)
		by[nullNow] = flagChangeCondition(nullNow, oldConditions[nullNow], flagChangeNull)
		by[nullBefore] = flagChangeCondition(nullBefore, flagChangeNull, conditions[nullBefore])
		by[emptyNow] = flagChangeCondition(emptyNow, oldConditions[emptyNow], conditions[emptyNow])
		want := []string{"new flag: " + name["new"]}
		for _, n := range slices.Sorted(maps.Keys(by)) {
			want = append(want, by[n]...)
		}
		set := flagChangeWord("s")
		u := c.publish(set, flagChangeFile(flagChangeObject{"flags": oldFlags, "$evaluators": oldConditions}))
		c.compared(set, u.Revision, flagChangeFile(flagChangeObject{"flags": flags, "$evaluators": conditions}), want...)
	}
}

// Which flags use a condition goes by the file, not by what is published.
func TestFlagChangeUsesAreOfTheFile(t *testing.T) {
	c := newFlagChangeCloud(t)
	a, b, begins, stops := "a "+flagChangeText(), "b "+flagChangeText(), "x "+flagChangeText(), "y "+flagChangeText()
	was, is := flagChangeFlag(), flagChangeFlag()
	was["targeting"], is["targeting"] = flagChangeObject{"$ref": a}, flagChangeObject{"$ref": b}
	left := flagChangeCopy(was).(flagChangeObject)
	left["targeting"] = flagChangeObject{"$ref": b}
	old := flagChangeObject{
		"flags":       flagChangeObject{"left": was, "stays": is, "goes": was, "to-begins": flagChangeUses(begins), "to-stops": flagChangeUses(stops)},
		"$evaluators": flagChangeObject{a: flagChangeRefers(), b: flagChangeRefers(), begins: flagChangeRefers(), stops: flagChangeRefers(a)},
	}
	file := flagChangeCopy(old).(flagChangeObject)
	file["flags"].(flagChangeObject)["left"] = left
	delete(file["flags"].(flagChangeObject), "goes")
	now := flagChangeObject{a: flagChangeRefers(), b: flagChangeRefers(), begins: flagChangeRefers(a), stops: flagChangeRefers()}
	file["$evaluators"] = now
	had := old["$evaluators"].(flagChangeObject)
	want := append([]string{"gone flag: goes", "changed flag: left"}, flagChangeLines("  ", "targeting", was["targeting"], left["targeting"])...)
	want = append(want, flagChangeCondition(a, had[a], now[a], "to-begins")...)
	want = append(want, flagChangeCondition(b, had[b], now[b], "left", "stays")...)
	want = append(want, flagChangeCondition(begins, had[begins], now[begins], "to-begins")...)
	want = append(want, flagChangeCondition(stops, had[stops], now[stops], "to-stops")...)
	u := c.publish("web", flagChangeFile(old))
	c.compared("web", u.Revision, flagChangeFile(file), want...)
}

// What the set itself says comes last.
func TestFlagChangeOfTheSetItself(t *testing.T) {
	c := newFlagChangeCloud(t)
	m1 := flagChangeObject{"team": flagChangeText(), "deep": flagChangeObject{"n": float64(1), "l": []any{"a", "b"}}}
	m2 := flagChangeCopy(m1).(flagChangeObject)
	m2["deep"].(flagChangeObject)["l"] = []any{"b", "a"}
	s1, s2 := "https://flagd.dev/schema/v0/flags.json", "https://example.com/?a=1&b="+flagChangeWord("")
	none := flagChangeObject{} // is as good as nothing, and so is ""
	for i, x := range []struct{ metaBefore, metaAfter, schemaBefore, schemaAfter any }{
		{m1, m2, nil, nil}, {nil, m1, s1, s1}, {m1, nil, nil, nil}, {m1, m1, nil, s1}, {nil, nil, s1, nil}, {m2, m1, s1, s2},
		{m1, none, nil, nil}, {none, m1, s1, s1}, {none, nil, nil, s1}, {nil, none, s1, s2}, {m1, m2, "", nil}, {m1, m2, nil, ""},
		{m1, m1, s1, ""}, {none, none, "", s1},
	} {
		set, name := flagChangeWord("s"), flagChangeFlagName()
		flags := flagChangeObject{name: flagChangeFlag()}
		old, file := flagChangeObject{"flags": flags}, flagChangeObject{"flags": flags}
		for k, v := range map[string]any{"metadata": x.metaBefore, "$schema": x.schemaBefore} {
			if v != nil {
				old[k] = v
			}
		}
		for k, v := range map[string]any{"metadata": x.metaAfter, "$schema": x.schemaAfter} {
			if v != nil {
				file[k] = v
			}
		}
		[]flagChangeObject{old, file}[i%2]["$evaluators"] = flagChangeObject{}
		for _, v := range []*any{&x.metaBefore, &x.metaAfter, &x.schemaBefore, &x.schemaAfter} {
			if *v == any("") || reflect.DeepEqual(*v, any(none)) {
				*v = nil
			}
		}
		var want []string
		if !reflect.DeepEqual(x.metaBefore, x.metaAfter) {
			want = append(want, flagChangeLines("", "changed metadata", x.metaBefore, x.metaAfter)...)
		}
		if x.schemaBefore != x.schemaAfter {
			want = append(want, flagChangeLines("", "changed $schema", x.schemaBefore, x.schemaAfter)...)
		}
		u := c.publish(set, flagChangeFile(old))
		c.compared(set, u.Revision, flagChangeFile(file), want...)
	}
}

// Where publish would make no revision, there is no change.
func TestFlagChangeNone(t *testing.T) {
	c := newFlagChangeCloud(t)
	for range 4 {
		set := flagChangeWord("s")
		flags := flagChangeObject{}
		for range 1 + rand.IntN(4) {
			flags[flagChangeFlagName()] = flagChangeFlag()
		}
		doc := flagChangeObject{"flags": flags, "metadata": flagChangeObject{"one": float64(1)},
			"$evaluators": flagChangeObject{flagChangeText(): flagChangeRefers()}}
		u := c.publish(set, flagChangeFile(doc))
		for range 3 {
			c.compared(set, u.Revision, flagChangeFile(doc), "no change")
		}
	}
	const flag = `{"flags": {"f": {"state": "ENABLED", "variants": {"a": %s}%s}}%s}`
	for _, x := range [][2]string{
		{fmt.Sprintf(flag, "1", "", ""), fmt.Sprintf(flag, "1.0", "", "")},
		{fmt.Sprintf(flag, "[1500]", "", ""), fmt.Sprintf(flag, "[1.5e3]", "", "")},
		{fmt.Sprintf(flag, "0.5", "", ""), fmt.Sprintf(flag, "50E-2", "", "")},
		{fmt.Sprintf(flag, `"<é"`, "", ""), fmt.Sprintf(flag, `"\u003c\u00e9"`, "", "")},
		// Empty is as good as absent, and a number has the digits that publish keeps.
		{fmt.Sprintf(flag, "1", "", ""), fmt.Sprintf(flag, "1", `, "metadata": {}, "defaultVariant": ""`, `, "metadata": {}, "$evaluators": {}, "$schema": ""`)},
		{fmt.Sprintf(flag, "9007199254740992", "", ""), fmt.Sprintf(flag, "9007199254740993", "", "")},
	} {
		for i := range x {
			set := flagChangeWord("s")
			u := c.publish(set, x[i])
			c.compared(set, u.Revision, x[1-i], "no change")
			if out, err := c.run(x[1-i], "publish", set, "-"); err != nil || out != set+" is unchanged\n" {
				t.Fatalf("publishing %s after %s prints %q: %v", x[1-i], x[i], out, err)
			}
		}
	}
}

// It compares with the newest revision of this set in this environment.
func TestFlagChangeComparesWithTheNewest(t *testing.T) {
	c := newFlagChangeCloud(t)
	doc := func(v any) string {
		return flagChangeFile(flagChangeObject{"flags": flagChangeObject{"f": flagChangeObject{"state": "ENABLED", "variants": flagChangeObject{"v": v}}}})
	}
	says := func(before, after any) []string {
		return append([]string{"changed flag: f"}, flagChangeLines("  ", `variant "v"`, before, after)...)
	}
	first := c.publish("web", doc("first"))
	c.compared("web", first.Revision, doc("second"), says("first", "second")...)
	second := c.publish("web", doc("second"))
	c.publish("web2", doc("another set"))
	elsewhere := *c
	elsewhere.env = flagChangeWord("e")
	other := elsewhere.publish("web", doc("another environment"))
	elsewhere.project = flagChangeWord("p")
	third := elsewhere.publish("web", doc("another project"))

	c.compared("web", second.Revision, doc("second"), "no change")
	c.compared("web", second.Revision, doc("first"), says("second", "first")...)
	elsewhere.compared("web", third.Revision, doc("first"), says("another project", "first")...)
	elsewhere.project = c.project
	elsewhere.compared("web", other.Revision, doc("first"), says("another environment", "first")...)

	// A rollback makes an earlier revision the newest again.
	if out, err := c.run("", "rollback", "web", first.Revision); err != nil {
		t.Fatalf("rollback: %s, %v", out, err)
	}
	c.compared("web", first.Revision, doc("first"), "no change")
	c.compared("web", first.Revision, doc("second"), says("first", "second")...)
}

// If nothing has been published yet, everything in the file is new.
func TestFlagChangeBeforeTheFirstRevision(t *testing.T) {
	c := newFlagChangeCloud(t)
	condition := flagChangeText()
	file := flagChangeObject{"flags": flagChangeObject{"b": flagChangeUses(condition), "a": flagChangeFlag(), "C": flagChangeFlag()}}
	want := []string{"new flag: C", "new flag: a", "new flag: b"}
	// The environment has no stream yet, and gets none.
	c.compared("web", "", flagChangeFile(file), want...)
	// Empty is as good as absent here, too.
	file["$evaluators"], file["metadata"], file["$schema"] = flagChangeObject{}, flagChangeObject{}, ""
	c.compared("web", "", flagChangeFile(file), want...)
	file["$evaluators"] = flagChangeObject{condition: flagChangeRefers()}
	file["metadata"] = flagChangeObject{"team": flagChangeText()}
	file["$schema"] = "https://flagd.dev/schema/v0/flags.json"
	want = append(want, flagChangeCondition(condition, nil, file["$evaluators"].(flagChangeObject)[condition], "b")...)
	want = append(want, flagChangeLines("", "changed metadata", nil, file["metadata"])...)
	want = append(want, flagChangeLines("", "changed $schema", nil, file["$schema"])...)
	c.compared("web", "", flagChangeFile(file), want...)
	// It has a stream now, with another set.
	c.publish("web-2", flagChangeFile(file))
	c.compared("web", "", flagChangeFile(file), want...)
}

// A dry run sends nothing, and the publish after it does what it would have done anyway.
func TestFlagChangePublishesNothing(t *testing.T) {
	c := newFlagChangeCloud(t)
	sent := c.listens()
	next := func(wait time.Duration) string {
		if err := c.nc.Flush(); err != nil {
			t.Fatal(err)
		}
		m, err := sent.NextMsg(wait)
		if err != nil {
			return ""
		}
		return m.Subject
	}
	before, after, lines := flagChangeMade(flagChangeKinds()[0])
	old, file := flagChangeFile(flagChangeObject{"flags": flagChangeObject{"f": before}}), flagChangeFile(flagChangeObject{"flags": flagChangeObject{"f": after}})
	c.compared("web", "", old, "new flag: f")
	if s := next(50 * time.Millisecond); s != "" {
		t.Errorf("a dry run sent something on %s", s)
	}
	u := c.publish("web", old)
	if s := next(5 * time.Second); s == "" {
		t.Fatal("publish sent nothing")
	}
	c.compared("web", u.Revision, file, append([]string{"changed flag: f"}, lines...)...)
	if s := next(50 * time.Millisecond); s != "" {
		t.Errorf("a dry run sent something on %s", s)
	}
	if n := c.publish("web", file); n.PreviousRevision != u.Revision || !slices.Equal(n.Changed, []string{"f"}) {
		t.Errorf("the publish after a dry run says %+v, want a revision after %s", n, u.Revision)
	}
}

// What publish refuses, a dry run refuses in the same words, and prints nothing else.
func TestFlagChangeRefuses(t *testing.T) {
	c := newFlagChangeCloud(t)
	const good = `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 1}}}}`
	u := c.publish("web", good)
	c.compared("web", u.Revision, good, "no change")
	fresh := *c // has no stream, and dry checks that it gets none
	fresh.env = flagChangeWord("e")
	refused := func(what, set, doc string) {
		t.Helper()
		if _, want := c.run(doc, "publish", set, "-"); want != nil {
			if out, err := fresh.dry(set, doc); err == nil || err.Error() != want.Error() || out != "" {
				t.Errorf("%s, without a stream: the dry run prints %q and is refused with\n%v\nand publish with\n%v", what, out, err, want)
			}
		}
		out, err := c.dry(set, doc)
		if _, want := c.run(doc, "publish", set, "-"); want == nil || err == nil || err.Error() != want.Error() || out != "" {
			t.Errorf("%s: the dry run prints %q and is refused with\n%v\nand publish with\n%v", what, out, err, want)
		}
	}
	bad := flagChangeWord("w")
	for what, doc := range map[string]string{
		"nothing":                    "",
		"no JSON":                    bad,
		"half a file":                good[:len(good)-2],
		"a list":                     "[]",
		"no flags":                   `{"flags": {}}`,
		"another field":              `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 1}, "` + bad + `": 1}}}`,
		"another field at the top":   `{"` + bad + `": 1, ` + good[1:],
		"a name that is none":        `{"flags": {"-` + bad + `": {"state": "ENABLED", "variants": {"a": 1}}}}`,
		"another state":              `{"flags": {"f": {"state": "` + bad + `", "variants": {"a": 1}}}}`,
		"no variants":                `{"flags": {"` + bad + `": {"state": "ENABLED"}}}`,
		"a default that is none":     `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 1}, "defaultVariant": "` + bad + `"}}}`,
		"metadata that is no object": `{"metadata": "` + bad + `", ` + good[1:],
	} {
		refused(what, "web", doc)
		refused(what+", before the first revision", "new", doc)
	}
	refused("a set's name that is none", "Web "+bad, good)

	missing := filepath.Join(t.TempDir(), bad)
	_, want := c.run("", "publish", "web", missing)
	if out, err := c.run("", "publish", "web", missing, "-dry-run"); err == nil || want == nil || err.Error() != want.Error() || out != "" {
		t.Errorf("a file that isn't there: the dry run prints %q and is refused with %v, and publish with %v", out, err, want)
	}
}

// Only publish has a dry run, and it has no JSON. Neither may do anything instead.
func TestFlagChangeOnlyForPublish(t *testing.T) {
	c := newFlagChangeCloud(t)
	one, two := `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 1}}}}`, `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 2}}}}`
	first := c.publish("web", one)
	second := c.publish("web", two)
	c.compared("web", second.Revision, two, "no change")
	template := `{"parameters": {"p": {"defaultValue": {"value": "x"}, "valueType": "STRING"}}}`
	fresh := *c // has no stream, and gets none
	fresh.env = flagChangeWord("e")
	before := c.streams()
	for _, args := range [][]string{
		{"rollback", "web", first.Revision}, {"get", "web"}, {"history", "web"}, {"import", "-"}, {"publish", "web", "-", "-json"},
	} {
		in := one
		if args[0] == "import" {
			in = template
		}
		for _, c := range []*flagChangeCloud{c, &fresh} {
			if out, err := c.run(in, append(slices.Clone(args), "-dry-run")...); err == nil || !strings.Contains(err.Error(), "-dry-run") || out != "" {
				t.Errorf("config %q -dry-run prints %q, with the error %v: want nothing, and an error about -dry-run", args, out, err)
			}
		}
	}
	for _, args := range [][]string{{"-dry-run"}, {"publish", "-dry-run"}, {"publish", "web", "-dry-run"}, {"publish", "web", "-", "-", "-dry-run"}} {
		if out, err := c.run(one, args...); err == nil || out != "" {
			t.Errorf("config %q prints %q, with the error %v: want nothing, and an error", args, out, err)
		}
	}
	if docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "config.md")); err != nil || !strings.Contains(string(docs), "-dry-run") {
		t.Errorf("docs/config.md doesn't tell of -dry-run: %v", err)
	}
	if after := c.streams(); after != before {
		t.Errorf("a refused -dry-run changed what is in NATS, from\n%s\nto\n%s", before, after)
	}
}

// Not to know what is published isn't the same as nothing being published.
func TestFlagChangeNeedsWhatIsPublished(t *testing.T) {
	const good = `{"flags": {"f": {"state": "ENABLED", "variants": {"a": 1}}}}`
	c := newFlagChangeCloud(t)
	c.compared("web", "", good, "new flag: f")
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	defer s.Shutdown()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	for what, url := range map[string]string{"no NATS": "nats://127.0.0.1:1", "a NATS without JetStream": s.ClientURL()} {
		var out bytes.Buffer
		err := configCmd([]string{"publish", "web", "-", "-dry-run", "-nats", url}, strings.NewReader(good), &out)
		if err == nil || out.Len() > 0 {
			t.Errorf("%s: it prints %q, with the error %v: want nothing, and an error", what, out.String(), err)
		}
	}
	// What is published can't be read.
	sent := c.listens()
	c.publish("web", good)
	m, err := sent.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.js.Publish(t.Context(), m.Subject, []byte("no event")); err != nil {
		t.Fatal(err)
	}
	if out, err := c.dry("web", good); err == nil || out != "" {
		t.Errorf("a revision that can't be read: it prints %q, with the error %v: want nothing, and an error", out, err)
	}
}

// flagChangeProgram runs flyerbase as a program of its own, in dir.
func (c *flagChangeCloud) program(dir string, args ...string) (stdout, stderr string, exit int) {
	c.t.Helper()
	self, err := os.Executable()
	if err != nil {
		c.t.Fatal(err)
	}
	cmd := exec.CommandContext(c.t.Context(), self, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), flagChangeEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+c.nc.ConnectedUrl())
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
		c.t.Fatal(err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

func TestDemoFlagChange(t *testing.T) {
	c := newFlagChangeCloud(t)
	c.project, c.env = "demo", "dev"
	u := c.publish("web", `{
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off", "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "page-size": {"state": "ENABLED", "variants": {"few": 10, "many": 50}, "defaultVariant": "few", "targeting": {"if": [{"<": [{"var": "width"}, 600]}, "few", "many"]}},
    "summer-sale": {"state": "DISABLED", "variants": {"on": true}}
  },
  "$evaluators": {"staff": {"ends_with": [{"var": "email"}, "@example.com"]}}
}`)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "flags.json"), []byte(`{
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"off": false, "on": true}, "defaultVariant": "off", "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "page-size": {"state": "ENABLED", "variants": {"few": 10.0, "many": 80}, "defaultVariant": "few", "targeting": {"if": [{"<": [{"var": "width"}, 900]}, "few", "many"]}},
    "winter-sale": {"state": "DISABLED", "variants": {"on": true}}
  },
  "$evaluators": {"staff": {"in": ["staff", {"var": "flyerbase.roles"}]}}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := c.streams()
	out, errs, exit := c.program(dir, "config", "publish", "web", "flags.json", "-dry-run")
	fmt.Printf("$ flyerbase config publish web flags.json -dry-run\n%s%s", out, errs)
	want := `web compared with revision ` + u.Revision + `:
new flag: winter-sale
gone flag: summer-sale
changed flag: page-size
  variant "many"
    - 50
    + 80
  targeting
    - {"if":[{"<":[{"var":"width"},600]},"few","many"]}
    + {"if":[{"<":[{"var":"width"},900]},"few","many"]}
changed condition: "staff"
  - {"ends_with":[{"var":"email"},"@example.com"]}
  + {"in":["staff",{"var":"flyerbase.roles"}]}
  used by: new-checkout
Nothing was published.
`
	if out != want || errs != "" || exit != 0 {
		t.Fatalf("it exits with %d and prints\n%s%s\nwant\n%s", exit, out, errs, want)
	}
	if after := c.streams(); after != before {
		t.Errorf("it changed what is in NATS, from\n%s\nto\n%s", before, after)
	}
	if _, errs, _ := c.program(dir, "config", "-h"); !strings.Contains(errs, "-dry-run") {
		t.Errorf("flyerbase config -h doesn't name -dry-run:\n%s", errs)
	}
	if err := os.WriteFile(filepath.Join(dir, "flags.json"), []byte(`{"flags": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, errs, exit := c.program(dir, "config", "publish", "web", "flags.json", "-dry-run"); exit != 1 || out != "" ||
		errs != "flyerbase config: invalid flag set: no flags\n" {
		t.Errorf("a file without flags: it exits with %d and prints\n%s%s", exit, out, errs)
	}
}
