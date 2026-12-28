package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/event"
)

// These tests use the flag sets that config_dry_run_test.go makes up, and its NATS.

// flagVersionsRun runs config diff with the flags in any place. Whatever comes of it, NATS has to be as before.
func flagVersionsRun(c *flagChangeCloud, args ...string) (string, error) {
	c.t.Helper()
	args = append([]string{"diff"}, args...)
	i := rand.IntN(len(args) + 1)
	flags := []string{"-nats", c.nc.ConnectedUrl(), "-project=" + c.project, "-env", c.env}
	before := c.streams()
	var out bytes.Buffer
	err := configCmd(slices.Insert(args, i, flags...), flagVersionsNoInput{c.t}, &out)
	if after := c.streams(); after != before {
		c.t.Errorf("config %q has changed what is in NATS, from\n%s\nto\n%s", args, before, after)
	}
	return out.String(), err
}

// flagVersionsNoInput is a standard input that nobody may read.
type flagVersionsNoInput struct{ t *testing.T }

func (r flagVersionsNoInput) Read([]byte) (int, error) {
	r.t.Error("config diff reads the standard input")
	return 0, io.EOF
}

// flagVersionsWanted makes the JSON out of the lines that are printed for people.
func flagVersionsWanted(t *testing.T, set, from, to string, lines []string) flagChangeObject {
	t.Helper()
	newFlags, gone, flags, conditions, other := []any{}, []any{}, []any{}, []any{}, []any{}
	value := func(s string) (v any) {
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		return v
	}
	var changes []any
	var last flagChangeObject // what a line with - or + is about
	for _, line := range lines {
		text := strings.TrimLeft(line, " ")
		indent := len(line) - len(text)
		word, rest, _ := strings.Cut(text, ": ")
		switch {
		case line == "no change":
		case word == "new flag":
			newFlags = append(newFlags, rest)
		case word == "gone flag":
			gone = append(gone, rest)
		case word == "changed flag":
			changes = nil
			flags = append(flags, flagChangeObject{"name": rest})
		case word == "changed condition":
			last = flagChangeObject{"name": value(rest), "usedBy": []any{}}
			conditions = append(conditions, last)
		case word == "used by" && indent == 2:
			if rest != "no flag" {
				used := []any{}
				for _, f := range strings.Split(rest, ", ") {
					used = append(used, f)
				}
				last["usedBy"] = used
			}
		case strings.HasPrefix(text, "- "):
			last["from"] = value(text[2:])
		case strings.HasPrefix(text, "+ "):
			last["to"] = value(text[2:])
		case indent == 0 && strings.HasPrefix(text, "changed "):
			last = flagChangeObject{"field": strings.TrimPrefix(text, "changed ")}
			other = append(other, last)
		case indent == 2:
			field, name, ok := strings.Cut(text, " ")
			last = flagChangeObject{"field": field}
			if ok {
				last["name"] = value(name)
			}
			changes = append(changes, last)
			flags[len(flags)-1].(flagChangeObject)["changes"] = changes
		default:
			t.Fatalf("the test makes a line that it can't read: %q", line)
		}
	}
	return flagChangeObject{"set": set, "from": from, "to": to, "newFlags": newFlags, "goneFlags": gone,
		"changedFlags": flags, "changedConditions": conditions, "otherChanges": other}
}

// flagVersionsSame fails the test unless config diff with these arguments prints these lines, and the same as JSON.
func flagVersionsSame(c *flagChangeCloud, set, from, to string, args, want []string) {
	c.t.Helper()
	args = append([]string{set}, args...)
	all := set + " revision " + to + " compared with revision " + from + ":\n" + strings.Join(want, "\n") + "\n"
	if out, err := flagVersionsRun(c, args...); err != nil || out != all {
		c.t.Errorf("config diff %q prints\n%s\nwith the error %v, want\n%s", args, out, err, all)
		return
	}
	out, err := flagVersionsRun(c, append(args, "-json")...)
	if err != nil || strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		c.t.Errorf("config diff %q -json prints\n%s\nwith the error %v, want one line", args, out, err)
		return
	}
	var got any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		c.t.Errorf("config diff %q -json prints\n%s\n%v", args, out, err)
		return
	}
	if w := flagChangeLine(flagVersionsWanted(c.t, set, from, to, want)); flagChangeLine(got) != w {
		c.t.Errorf("config diff %q -json prints\n%s\nwant\n%s", args, flagChangeLine(got), w)
	}
}

// flagVersionsBoth checks both ways to ask for what changes from the first revision to the second, which is the older one.
func flagVersionsBoth(c *flagChangeCloud, set string, now, then config.Updated, want []string) {
	c.t.Helper()
	flagVersionsSame(c, set, now.Revision, then.Revision, []string{then.Revision}, want)
	flagVersionsSame(c, set, now.Revision, then.Revision, []string{now.Revision, then.Revision}, want)
}

// flagVersionsDry gives the lines of publish -dry-run, whose own tests are locked.
func flagVersionsDry(c *flagChangeCloud, set, doc string) []string {
	c.t.Helper()
	out, err := c.dry(set, doc)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if err != nil || len(lines) < 3 {
		c.t.Fatalf("the dry run prints %q: %v", out, err)
	}
	return lines[1 : len(lines)-1]
}

func flagVersionsDoc(v any) string {
	return flagChangeFile(flagChangeObject{"flags": flagChangeObject{"f": flagChangeObject{"state": "ENABLED", "variants": flagChangeObject{"v": v}}}})
}

func flagVersionsSays(before, after any) []string {
	return append([]string{"changed flag: f"}, flagChangeLines("  ", `variant "v"`, before, after)...)
}

// With one revision it says what a rollback to it would change: from what is published now to what was then.
func TestFlagVersionsRollback(t *testing.T) {
	c := newFlagChangeCloud(t)
	for _, k := range flagChangeKinds() {
		set, name, same := flagChangeWord("s"), flagChangeFlagName(), flagChangeFlag()
		now, then, lines := flagChangeMade(k)
		old := c.publish(set, flagChangeFile(flagChangeObject{"flags": flagChangeObject{name: then, "same": same}}))
		newest := c.publish(set, flagChangeFile(flagChangeObject{"flags": flagChangeObject{name: now, "same": same}}))
		flagVersionsBoth(c, set, newest, old, append([]string{"changed flag: " + name}, lines...))
		if t.Failed() {
			t.Fatalf("this was about %s", k.name)
		}
	}
	// It goes by the newest revision, and a rollback does what it said.
	var u []config.Updated
	for i := range 5 {
		u = append(u, c.publish("web", flagVersionsDoc(float64(i))))
	}
	c.publish("web-2", flagVersionsDoc("another set"))
	elsewhere := *c
	elsewhere.env = flagChangeWord("e")
	elsewhere.publish("web", flagVersionsDoc("another environment"))
	for i := range 4 {
		flagVersionsBoth(c, "web", u[4], u[i], flagVersionsSays(4.0, float64(i)))
	}
	// Another project has an environment and a set of the same names.
	theirs := *c
	theirs.project = flagChangeWord("p")
	a, b := theirs.publish("web", flagVersionsDoc("theirs")), theirs.publish("web", flagVersionsDoc(1.0))
	flagVersionsBoth(&theirs, "web", b, a, flagVersionsSays(1.0, "theirs"))
	flagVersionsBoth(c, "web", u[4], u[1], flagVersionsSays(4.0, 1.0))
	flagVersionsRefused(c, []string{"web", a.Revision}, []string{"web", a.Revision}, nil)
	flagVersionsRefused(&theirs, []string{"web", u[0].Revision}, []string{"web", u[0].Revision}, nil)
	if out, err := c.run("", "rollback", "web", u[1].Revision); err != nil {
		t.Fatalf("rollback: %s, %v", out, err)
	}
	flagVersionsBoth(c, "web", u[1], u[1], []string{"no change"})
	flagVersionsBoth(c, "web", u[1], u[4], flagVersionsSays(1.0, 4.0))
	flagVersionsBoth(c, "web", u[1], u[0], flagVersionsSays(1.0, 0.0))
}

// With two revisions it says what changed from the first to the second, whichever is older and whatever is published now.
func TestFlagVersionsTwo(t *testing.T) {
	c := newFlagChangeCloud(t)
	var u []config.Updated
	for i := range 6 {
		u = append(u, c.publish("web", flagVersionsDoc(float64(i))))
	}
	for i := range u {
		for j := range u {
			want := flagVersionsSays(float64(i), float64(j))
			if i == j {
				want = []string{"no change"}
			}
			flagVersionsSame(c, "web", u[i].Revision, u[j].Revision, []string{u[i].Revision, u[j].Revision}, want)
		}
	}
}

// flagVersionsSet makes up a whole flag set with shared conditions, metadata and a schema, and another that comes of it.
func flagVersionsSet() (a, b flagChangeObject) {
	var conditions []string
	was := flagChangeObject{}
	for i := range 6 {
		name := flagChangeText()
		was[name] = flagChangeRefers(conditions[:min(i, rand.IntN(3))]...)
		conditions = append(conditions, name)
	}
	flags := flagChangeObject{}
	for i := range 9 {
		name := flagChangeFlagName()
		if flags[name] = flagChangeFlag(); i%2 == 0 {
			flags[name] = flagChangeUses(conditions[rand.IntN(len(conditions))])
		}
	}
	a = flagChangeObject{"flags": flags, "$evaluators": was, "metadata": flagChangeObject{"team": flagChangeText()}, "$schema": "https://flagd.dev/" + flagChangeWord("")}
	b = flagChangeCopy(a).(flagChangeObject)
	is, conditionsAre := b["flags"].(flagChangeObject), b["$evaluators"].(flagChangeObject)
	names := slices.Sorted(maps.Keys(is))
	rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	delete(is, names[0])
	delete(is, names[1])
	is[flagChangeFlagName()], is[flagChangeFlagName()] = flagChangeFlag(), flagChangeUses(conditions[0])
	is[names[2]], is[names[3]] = flagChangeUses(conditions[1]), flagChangeFlag()
	is[names[4]].(flagChangeObject)["state"] = "DISABLED"
	delete(conditionsAre, conditions[1])
	conditionsAre[conditions[0]], conditionsAre[flagChangeText()] = flagChangeRefers(), flagChangeRefers(conditions[2])
	conditionsAre[conditions[3]] = flagChangeNull
	switch rand.IntN(3) {
	case 0:
		delete(b, "metadata")
	case 1:
		b["metadata"] = flagChangeObject{"team": nil}
	}
	if rand.IntN(2) == 0 {
		delete(b, "$schema")
	}
	return a, b
}

// Whole sets with everything in them are compared as publish -dry-run compares, in both directions.
func TestFlagVersionsWholeSets(t *testing.T) {
	c := newFlagChangeCloud(t)
	for range 12 {
		set := flagChangeWord("s")
		a, b := flagVersionsSet()
		then := c.publish(set, flagChangeFile(a))
		back := flagVersionsDry(c, set, flagChangeFile(b)) // from a to b
		now := c.publish(set, flagChangeFile(b))
		want := flagVersionsDry(c, set, flagChangeFile(a)) // from b to a
		flagVersionsBoth(c, set, now, then, want)
		flagVersionsSame(c, set, then.Revision, now.Revision, []string{then.Revision, now.Revision}, back)
		if t.Failed() {
			return
		}
	}
}

// The JSON to the letter, with nothing left out but a side that isn't there.
func TestFlagVersionsJSON(t *testing.T) {
	c := newFlagChangeCloud(t)
	then := c.publish("web", `{"$schema": "s", "flags": {
	  "b": {"state": "ENABLED", "variants": {"variant x": 1, "null": null, "gone": [1], "": 7}, "defaultVariant": "variant x", "targeting": {"$ref": "used"}},
	  "gone-2": {"state": "ENABLED", "variants": {"a": 1}}, "gone-1": {"state": "ENABLED", "variants": {"a": 1}, "targeting": {"$ref": "used"}},
	  "c": {"state": "ENABLED", "variants": {"a": 1}, "targeting": {"!": {"$ref": "through"}}}},
	  "$evaluators": {"used": {"a": 1}, "": 1, "unused": null, "through": {"!": {"$ref": "used"}}}}`)
	now := c.publish("web", `{"metadata": {"m": "<&>"}, "flags": {
	  "b": {"state": "DISABLED", "variants": {"variant x": 1.5, "new": null, "": 8}, "targeting": {"$ref": "used"}, "metadata": {"k": {}}},
	  "c": {"state": "ENABLED", "variants": {"a": 1}, "targeting": {"!": {"$ref": "through"}}},
	  "a": {"state": "ENABLED", "variants": {"a": 1}, "targeting": {"$ref": "used"}}}, "$evaluators": {"used": {"a": "é"}, "through": {"!": {"$ref": "used"}}}}`)
	want := `{"set":"web","from":"` + then.Revision + `","to":"` + now.Revision + `","newFlags":["a"],"goneFlags":["gone-1","gone-2"],
	  "changedFlags":[{"name":"b","changes":[{"field":"state","from":"ENABLED","to":"DISABLED"},{"field":"variant","name":"","from":7,"to":8},{"field":"variant","name":"gone","from":[1]},
	    {"field":"variant","name":"new","to":null},{"field":"variant","name":"null","from":null},{"field":"variant","name":"variant x","from":1,"to":1.5},
	    {"field":"defaultVariant","from":"variant x"},{"field":"metadata","to":{"k":{}}}]}],
	  "changedConditions":[{"name":"","from":1,"usedBy":[]},{"name":"unused","from":null,"usedBy":[]},{"name":"used","from":{"a":1},"to":{"a":"é"},"usedBy":["a","b","c"]}],
	  "otherChanges":[{"field":"metadata","to":{"m":"<&>"}},{"field":"$schema","from":"s"}]}`
	none := `{"set":"web","from":"` + now.Revision + `","to":"` + now.Revision + `","newFlags":[],"goneFlags":[],"changedFlags":[],"changedConditions":[],"otherChanges":[]}`
	for _, x := range []struct {
		args []string
		want string
	}{{[]string{then.Revision, now.Revision}, want}, {[]string{now.Revision}, none}, {[]string{now.Revision, now.Revision}, none}} {
		out, err := flagVersionsRun(c, append([]string{"web", "-json"}, x.args...)...)
		var got, w any
		if err == nil {
			err = json.Unmarshal([]byte(out), &got)
		}
		if e := json.Unmarshal([]byte(x.want), &w); e != nil {
			t.Fatal(e)
		}
		if err != nil || flagChangeLine(got) != flagChangeLine(w) || strings.Count(out, "\n") != 1 {
			t.Errorf("config diff web %q -json prints\n%s\nwith the error %v, want\n%s", x.args, out, err, flagChangeLine(w))
		}
	}
}

// If both are the same it says so, also if the revision has been published more than once.
func TestFlagVersionsNone(t *testing.T) {
	c := newFlagChangeCloud(t)
	none := []string{"no change"}
	one := c.publish("web", flagVersionsDoc("one"))
	flagVersionsBoth(c, "web", one, one, none) // the only one that there is
	two := c.publish("web", flagVersionsDoc("two"))
	if again := c.publish("web", flagVersionsDoc("one")); again.Revision != one.Revision {
		t.Fatalf("the same set has the revisions %s and %s", one.Revision, again.Revision)
	}
	flagVersionsBoth(c, "web", one, one, none)
	flagVersionsSame(c, "web", two.Revision, two.Revision, []string{two.Revision, two.Revision}, none)
	flagVersionsBoth(c, "web", one, two, flagVersionsSays("one", "two"))
}

// flagVersionsRefused fails the test unless it is an error with all of these words and none of those, and nothing is printed.
func flagVersionsRefused(c *flagChangeCloud, args, words, not []string) {
	c.t.Helper()
	for _, args := range [][]string{args, append([]string{"-json"}, args...)} {
		out, err := flagVersionsRun(c, args...)
		if err == nil || out != "" {
			c.t.Errorf("config diff %q prints %q, with the error %v: want nothing, and an error", args, out, err)
			continue
		}
		for _, w := range words {
			if !strings.Contains(err.Error(), w) {
				c.t.Errorf("config diff %q: the error %q doesn't name %s", args, err, w)
			}
		}
		for _, w := range not {
			if strings.Contains(err.Error(), w) {
				c.t.Errorf("config diff %q: the error %q names %s, which isn't what is missing", args, err, w)
			}
		}
	}
}

// A set or a revision that isn't there is an error that says which.
func TestFlagVersionsNotThere(t *testing.T) {
	c := newFlagChangeCloud(t)
	set, other := flagChangeWord("s"), flagChangeWord("t")
	const no, none = "0123456789ab", "ba9876543210"
	// There is no stream yet, and there comes none.
	flagVersionsRefused(c, []string{set, no}, []string{set}, []string{no})
	first := c.publish(set, flagVersionsDoc("first"))
	now := c.publish(set, flagVersionsDoc("now"))
	theirs := c.publish(other, flagVersionsDoc("another set"))
	elsewhere := *c
	elsewhere.env = flagChangeWord("e")
	far := elsewhere.publish(set, flagVersionsDoc("another environment"))
	flagVersionsSame(c, set, now.Revision, first.Revision, []string{first.Revision}, flagVersionsSays("now", "first"))

	missing := flagChangeWord("m")
	flagVersionsRefused(c, []string{missing, first.Revision}, []string{missing}, []string{first.Revision})
	flagVersionsRefused(c, []string{missing, first.Revision, now.Revision}, []string{missing}, []string{first.Revision, now.Revision})
	for _, r := range []string{no, theirs.Revision, far.Revision, first.Revision[:11], first.Revision[1:], first.Revision + "0", "latest", "1", "*"} {
		flagVersionsRefused(c, []string{set, r}, []string{set, r}, []string{now.Revision})
		not := []string{now.Revision}
		if !strings.Contains(r, first.Revision) {
			not = append(not, first.Revision)
		}
		flagVersionsRefused(c, []string{set, first.Revision, r}, []string{set, r}, not)
		flagVersionsRefused(c, []string{set, r, now.Revision}, []string{set, r}, []string{now.Revision})
		flagVersionsRefused(c, []string{set, r, r}, []string{set, r}, []string{now.Revision})
	}
	for _, u := range []config.Updated{first, now} {
		if r := strings.ToUpper(u.Revision); r != u.Revision {
			flagVersionsRefused(c, []string{set, r}, []string{set, r}, nil)
			flagVersionsRefused(c, []string{set, r, u.Revision}, []string{set, r}, []string{u.Revision})
		}
	}
	// Two environments whose streams have the same name. Only one of them has a stream.
	one, two := *c, *c
	one.project, one.env = c.project+"-x", "y"
	two.project, two.env = c.project, "x-y"
	there := one.publish(set, flagVersionsDoc("in the one"))
	flagVersionsBoth(&one, set, there, there, []string{"no change"})
	flagVersionsRefused(&two, []string{set, there.Revision}, []string{set}, []string{there.Revision})
	flagVersionsRefused(c, []string{set, no, none}, []string{set, no, none}, nil)
}

// A hundred revisions are kept. The one before them isn't there any more, though it once was.
func TestFlagVersionsKept(t *testing.T) {
	c := newFlagChangeCloud(t)
	const more = 3
	ce := config.Env{JS: c.js, Project: c.project, Env: c.env}
	if err := ce.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	publish := func(set string, i int) config.Updated {
		r, err := ce.Publish(t.Context(), set, []byte(flagVersionsDoc(float64(i))), event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return r.Updated
	}
	var u []config.Updated
	for i := range config.History + more {
		if i == more+5 { // another set is published more often than this one
			for j := range config.History + 10 {
				publish("busy", j)
			}
		}
		u = append(u, publish("web", i))
	}
	last := len(u) - 1
	for _, i := range []int{more, more + 1, more + 4, last - 1} {
		flagVersionsBoth(c, "web", u[last], u[i], flagVersionsSays(float64(last), float64(i)))
		flagVersionsSame(c, "web", u[i].Revision, u[last].Revision, []string{u[i].Revision, u[last].Revision}, flagVersionsSays(float64(i), float64(last)))
	}
	for i := range more {
		flagVersionsRefused(c, []string{"web", u[i].Revision}, []string{"web", u[i].Revision}, nil)
		flagVersionsRefused(c, []string{"web", u[i].Revision, u[last].Revision}, []string{"web", u[i].Revision}, []string{u[last].Revision})
		flagVersionsRefused(c, []string{"web", u[last].Revision, u[i].Revision}, []string{"web", u[i].Revision}, []string{u[last].Revision})
	}
}

// Nothing is published, and what publish and rollback do is as before.
func TestFlagVersionsPublishesNothing(t *testing.T) {
	c := newFlagChangeCloud(t)
	first := c.publish("web", flagVersionsDoc("first"))
	second := c.publish("web", flagVersionsDoc("second"))
	// Whoever made the stream may have set it up in another way.
	other := config.Env{JS: c.js, Project: c.project, Env: c.env}.StreamConfig()
	other.Description, other.MaxMsgsPerSubject = flagChangeText(), 70
	if _, err := c.js.UpdateStream(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		s, err := c.js.Stream(t.Context(), other.Name)
		if err != nil {
			t.Fatal(err)
		}
		i, err := s.Info(t.Context(), jetstream.WithSubjectFilter(">"))
		if err != nil {
			t.Fatal(err)
		}
		var durable []string
		all := s.ListConsumers(t.Context())
		for c := range all.Info() {
			if c.Config.Durable != "" {
				durable = append(durable, c.Name)
			}
		}
		if err := all.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(durable)
		raw, err := json.Marshal([]any{i.Config, i.State.LastTime, i.State.Subjects, durable})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	sent, err := c.nc.SubscribeSync("fb.>")
	if err != nil {
		t.Fatal(err)
	}
	before := state()
	flagVersionsBoth(c, "web", second, first, flagVersionsSays("second", "first"))
	flagVersionsBoth(c, "web", second, second, []string{"no change"})
	flagVersionsRefused(c, []string{"web", "none"}, []string{"none"}, nil)
	flagVersionsRefused(c, []string{"new", first.Revision}, []string{"new"}, nil)
	// -replicas is for a stream that is made.
	if out, err := flagVersionsRun(c, "web", first.Revision, "-replicas=3"); err != nil || out == "" {
		t.Errorf("with -replicas it prints %q: %v", out, err)
	}
	if after := state(); after != before {
		t.Errorf("config diff changed the stream, from\n%s\nto\n%s", before, after)
	}
	if err := c.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if m, err := sent.NextMsg(50 * time.Millisecond); err == nil {
		t.Errorf("config diff sent something on %s", m.Subject)
	}
	out, err := c.run("", "rollback", "web", first.Revision)
	if want := fmt.Sprintf("rolled back web revision %s (was %s), changed: f\n", first.Revision, second.Revision); err != nil || out != want {
		t.Errorf("the rollback after it prints %q, %v, want %q", out, err, want)
	}
	if m, err := sent.NextMsg(5 * time.Second); err != nil || !strings.HasSuffix(m.Subject, ".config.web") {
		t.Errorf("the rollback sent nothing: %v", err)
	}
}

// flagVersionsFull has room for this many bytes.
type flagVersionsFull int

func (f *flagVersionsFull) Write(b []byte) (int, error) {
	n := min(len(b), int(*f))
	if *f -= flagVersionsFull(n); n < len(b) {
		return n, errors.New("no space left")
	}
	return n, nil
}

// What makes no sense is refused, and what can't be read or written is an error.
func TestFlagVersionsRefuses(t *testing.T) {
	c := newFlagChangeCloud(t)
	first := c.publish("web", flagVersionsDoc("first"))
	now := c.publish("web", flagVersionsDoc("now"))
	a, b := first.Revision, now.Revision
	flagVersionsBoth(c, "web", now, first, flagVersionsSays("now", "first"))
	for _, args := range [][]string{{}, {"web"}, {"web", a, b, a}, {"web", ""}, {"web", "", a}, {"web", a, ""}, {"", a}, {"Web", a}, {"web.x", a},
		{"*", a}, {">", a, b}, {"web", a, "-no-such-flag"}} {
		flagVersionsRefused(c, args, nil, nil)
	}
	flagVersionsRefused(c, []string{"web", a, "-dry-run"}, []string{"-dry-run"}, nil)
	flags := []string{"-nats", c.nc.ConnectedUrl(), "-project", c.project, "-env", c.env}
	for _, args := range [][]string{{"diff", "web", a}, {"diff", "web", b}, {"diff", "web", a, b}, {"diff", "web", a, b, "-json"}} {
		var all bytes.Buffer
		if err := configCmd(append(args, flags...), flagVersionsNoInput{t}, &all); err != nil {
			t.Fatal(err)
		}
		line, _, _ := strings.Cut(all.String(), "\n")
		for _, n := range []int{0, 1, len(line), len(line) + 1, len(line) + 5, all.Len() - 1} {
			room := flagVersionsFull(n)
			if n >= all.Len() {
				continue
			}
			if err := configCmd(append(args, flags...), flagVersionsNoInput{t}, &room); err == nil || !strings.Contains(err.Error(), "no space left") {
				t.Errorf("config %q, where only %d of %d bytes can be written: the error is %v", args, n, all.Len(), err)
			}
		}
	}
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
		set := flagChangeWord("s")
		err := configCmd([]string{"diff", set, a, "-nats", url}, flagVersionsNoInput{t}, &out)
		if err == nil || out.Len() > 0 {
			t.Errorf("%s: it prints %q, with the error %v: want nothing, and an error", what, out.String(), err)
		} else if strings.Contains(err.Error(), a) || strings.Contains(err.Error(), set) || errors.Is(err, config.ErrNotFound) {
			t.Errorf("%s: the error %q is about the set or the revision, and nobody knows if they are there", what, err)
		}
	}
}

// flagVersionsProgram runs flyerbase as a program of its own.
func flagVersionsProgram(c *flagChangeCloud, url string, args ...string) (stdout, stderr string, exit int) {
	c.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		c.t.Fatal(err)
	}
	cmd := exec.CommandContext(c.t.Context(), exe, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FLYERBASE_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, flagChangeEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+url)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		c.t.Fatal(err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// As a program it takes NATS from the environment unless a flag says otherwise, and the help and the docs name it.
func TestFlagVersionsProgram(t *testing.T) {
	c := newFlagChangeCloud(t)
	c.project, c.env = "demo", "dev" // which need no flag
	first := c.publish("web", flagVersionsDoc("first"))
	now := c.publish("web", flagVersionsDoc("now"))
	want := "web revision " + first.Revision + " compared with revision " + now.Revision + ":\n" + strings.Join(flagVersionsSays("now", "first"), "\n") + "\n"
	if out, errs, exit := flagVersionsProgram(c, c.nc.ConnectedUrl(), "config", "diff", "web", first.Revision); exit != 0 || out != want || errs != "" {
		t.Errorf("exit status %d, %q, %q, want %q", exit, out, errs, want)
	}
	if out, errs, exit := flagVersionsProgram(c, "nats://127.0.0.1:1", "config", "diff", "web", first.Revision, "-nats", c.nc.ConnectedUrl()); exit != 0 || out != want || errs != "" {
		t.Errorf("with -nats: exit status %d, %q, %q, want %q", exit, out, errs, want)
	}
	if out, errs, exit := flagVersionsProgram(c, c.nc.ConnectedUrl(), "config", "diff", "web", "none"); exit != 1 || out != "" || !strings.HasPrefix(errs, "flyerbase config: ") || !strings.Contains(errs, "none") {
		t.Errorf("a revision that isn't there: exit status %d, %q, %q", exit, out, errs)
	}
	if _, errs, _ := flagVersionsProgram(c, "", "config", "-h"); !strings.Contains(errs, "diff <set> <revision>") {
		t.Errorf("flyerbase config -h doesn't name diff <set> <revision>:\n%s", errs)
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "config.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"flyerbase config diff web 3f9c2a1b7d04\n", "flyerbase config diff web 3f9c2a1b7d04 8b1e44c0aa17\n"} {
		if !strings.Contains(string(docs), s) {
			t.Errorf("docs/config.md doesn't show %s", s)
		}
	}
}

func TestFlagVersionsDemo(t *testing.T) {
	c := newFlagChangeCloud(t)
	c.project, c.env = "demo", "dev"
	then := c.publish("web", `{
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off", "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "page-size": {"state": "ENABLED", "variants": {"few": 10, "many": 50}, "defaultVariant": "few"},
    "summer-sale": {"state": "DISABLED", "variants": {"on": true}}
  },
  "$evaluators": {"staff": {"var": "staff"}}
}`)
	now := c.publish("web", `{
  "flags": {
    "new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on", "targeting": {"if": [{"$ref": "staff"}, "on", "off"]}},
    "page-size": {"state": "ENABLED", "variants": {"few": 10, "many": 80}, "defaultVariant": "few"},
    "winter-sale": {"state": "DISABLED", "variants": {"on": true}}
  },
  "$evaluators": {"staff": {"in": ["staff", {"var": "flyerbase.roles"}]}}
}`)
	run := func(want string, args ...string) {
		t.Helper()
		out, errs, exit := flagVersionsProgram(c, c.nc.ConnectedUrl(), args...)
		fmt.Printf("$ flyerbase %s\n%s%s\n", strings.Join(args, " "), out, errs)
		if exit != 0 || out != want || errs != "" {
			t.Errorf("it exits with %d and prints\n%s%s\nwant\n%s", exit, out, errs, want)
		}
	}
	back := `web revision ` + then.Revision + ` compared with revision ` + now.Revision + `:
new flag: summer-sale
gone flag: winter-sale
changed flag: new-checkout
  defaultVariant
    - "on"
    + "off"
changed flag: page-size
  variant "many"
    - 80
    + 50
changed condition: "staff"
  - {"in":["staff",{"var":"flyerbase.roles"}]}
  + {"var":"staff"}
  used by: new-checkout
`
	run(back, "config", "diff", "web", then.Revision)
	run("rolled back web revision "+then.Revision+" (was "+now.Revision+"), changed: $evaluators, new-checkout, page-size, summer-sale, winter-sale\n",
		"config", "rollback", "web", then.Revision)
	run("web revision "+then.Revision+" compared with revision "+then.Revision+":\nno change\n", "config", "diff", "web", then.Revision)
	run(back, "config", "diff", "web", now.Revision, then.Revision)
}
