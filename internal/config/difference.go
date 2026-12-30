package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"
)

// DryRun says what publishing raw as set would change, as lines to read, and
// publishes nothing. What Publish refuses, it refuses with the same error. An
// environment without a stream has no revision of any set yet, and gets no
// stream by this.
func (e Env) DryRun(ctx context.Context, set string, raw []byte) (string, error) {
	fs, err := Parse(raw)
	if err != nil {
		return "", err
	}
	cur, err := e.Current(ctx, set)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return "", err
	}
	var prev *FlagSet
	head := set + " has no revision yet:\n"
	if cur != nil {
		if prev, err = Parse(cur.Flags); err != nil {
			return "", err
		}
		head = set + " compared with revision " + cur.Revision + ":\n"
	}
	d := Compare(prev, fs)
	if d.None() {
		return head + "no change\nNothing was published.\n", nil
	}
	return head + d.String() + "Nothing was published.\n", nil
}

// RevisionDiff is what changes from one revision of a set to another.
type RevisionDiff struct {
	Set  string `json:"set"`
	From string `json:"from"`
	To   string `json:"to"`
	Difference
}

// String is the difference as lines to read, under one that says which
// revisions they are about.
func (d RevisionDiff) String() string {
	lines := d.Difference.String()
	if d.None() {
		lines = "no change\n"
	}
	return fmt.Sprintf("%s revision %s compared with revision %s:\n%s", d.Set, d.To, d.From, lines)
}

// Diff compares two kept revisions of set: it says what changes from the first
// to the second. With only one it says what a rollback to that would change, so
// it goes from the newest one to it. It publishes nothing, and makes no stream
// for an environment that has none.
func (e Env) Diff(ctx context.Context, set string, revisions ...string) (*RevisionDiff, error) {
	hist, err := e.History(ctx, set)
	if errors.Is(err, ErrNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, set)
	}
	if err != nil {
		return nil, err
	}
	if len(revisions) == 1 {
		revisions = []string{hist[len(hist)-1].Revision, revisions[0]}
	}
	from, to := revisions[0], revisions[1]
	sets, missing := map[string]*FlagSet{}, []string{}
	for _, id := range []string{from, to} {
		i := slices.IndexFunc(hist, func(r Revision) bool { return r.Revision == id })
		if i < 0 {
			missing = append(missing, fmt.Sprintf("%q", id))
			continue
		}
		if sets[id], err = Parse(hist[i].Flags); err != nil {
			return nil, fmt.Errorf("revision %s of %s: %w", id, set, err)
		}
	}
	if len(missing) > 0 {
		return nil, notKept(fmt.Sprintf("%s has no revision %s, or no longer: the last %d are kept, and flyerbase config history %[1]s lists them",
			set, strings.Join(slices.Compact(missing), " and no "), History))
	}
	return &RevisionDiff{Set: set, From: from, To: to, Difference: Compare(sets[from], sets[to])}, nil
}

// notKept says that a set has no such revision.
type notKept string

func (e notKept) Error() string { return string(e) }
func (e notKept) Unwrap() error { return ErrNotFound }

// Difference is what changes from one flag set to another: the flags that are
// new, gone and changed, the shared conditions that changed, and the set's own
// metadata and schema.
type Difference struct {
	NewFlags          []string           `json:"newFlags"`
	GoneFlags         []string           `json:"goneFlags"`
	ChangedFlags      []ChangedFlag      `json:"changedFlags"`
	ChangedConditions []ChangedCondition `json:"changedConditions"`
	OtherChanges      []Change           `json:"otherChanges"`
}

// ChangedFlag is what changed in a flag that both sets have.
type ChangedFlag struct {
	Name    string   `json:"name"`
	Changes []Change `json:"changes"`
}

// Change is a field of a flag or of a whole set that changed, or one variant,
// which has a name. A side that has nothing there has no value, which isn't the
// same as a null.
type Change struct {
	Field string          `json:"field"`
	Name  *string         `json:"name,omitempty"`
	From  json.RawMessage `json:"from,omitempty"`
	To    json.RawMessage `json:"to,omitempty"`
}

// ChangedCondition is a shared condition that changed, and the flags of the
// second set that use it.
type ChangedCondition struct {
	Name   string          `json:"name"`
	From   json.RawMessage `json:"from,omitempty"`
	To     json.RawMessage `json:"to,omitempty"`
	UsedBy []string        `json:"usedBy"`
}

// Compare says what changes from a, or from nothing if it is nil, to b. It
// goes by the canonical form, so there is no difference exactly if both are the
// same revision.
func Compare(a, b *FlagSet) Difference {
	was, is := stored(a), stored(b)
	d := Difference{NewFlags: []string{}, GoneFlags: []string{}, ChangedFlags: []ChangedFlag{}, ChangedConditions: []ChangedCondition{}}

	flagsWas, flagsAre := object(was["flags"]), object(is["flags"])
	for _, name := range bothKeys(flagsWas, flagsAre) {
		x, inA := flagsWas[name]
		y, inB := flagsAre[name]
		switch {
		case !inA:
			d.NewFlags = append(d.NewFlags, name)
		case !inB:
			d.GoneFlags = append(d.GoneFlags, name)
		case !sameJSON(x, y):
			d.ChangedFlags = append(d.ChangedFlags, ChangedFlag{Name: name, Changes: inFlag(object(x), object(y))})
		}
	}
	conditionsWere, conditionsAre := object(was["$evaluators"]), object(is["$evaluators"])
	for _, c := range changes(conditionsWere, conditionsAre, bothKeys(conditionsWere, conditionsAre)) {
		d.ChangedConditions = append(d.ChangedConditions, ChangedCondition{
			Name: c.Field, From: c.From, To: c.To, UsedBy: usersOf(c.Field, flagsAre, conditionsAre)})
	}
	d.OtherChanges = changes(was, is, []string{"metadata", "$schema"})
	return d
}

// inFlag lists what changed from a flag to its next version.
func inFlag(a, b map[string]any) []Change {
	out := changes(a, b, []string{"state"})
	variantsWere, variantsAre := object(a["variants"]), object(b["variants"])
	for _, c := range changes(variantsWere, variantsAre, bothKeys(variantsWere, variantsAre)) {
		out = append(out, Change{Field: "variant", Name: &c.Field, From: c.From, To: c.To})
	}
	return append(out, changes(a, b, []string{"defaultVariant", "targeting", "metadata"})...)
}

// changes lists those of the keys whose value isn't the same in a and b.
func changes(a, b map[string]any, keys []string) []Change {
	out := []Change{}
	for _, key := range keys {
		x, inA := a[key]
		y, inB := b[key]
		if inA == inB && sameJSON(x, y) {
			continue
		}
		c := Change{Field: key}
		if inA {
			c.From = json.RawMessage(oneLine(x))
		}
		if inB {
			c.To = json.RawMessage(oneLine(y))
		}
		out = append(out, c)
	}
	return out
}

// None reports whether nothing changes.
func (d Difference) None() bool {
	return len(d.NewFlags)+len(d.GoneFlags)+len(d.ChangedFlags)+len(d.ChangedConditions)+len(d.OtherChanges) == 0
}

// String is the difference as lines to read, and empty if there is none.
func (d Difference) String() string {
	var t lines
	for _, name := range d.NewFlags {
		t.line("new flag: " + name)
	}
	for _, name := range d.GoneFlags {
		t.line("gone flag: " + name)
	}
	for _, f := range d.ChangedFlags {
		t.line("changed flag: " + f.Name)
		for _, c := range f.Changes {
			title := c.Field
			if c.Name != nil {
				title += " " + oneLine(*c.Name)
			}
			t.value("  ", title, c.From, c.To)
		}
	}
	for _, c := range d.ChangedConditions {
		t.value("", "changed condition: "+oneLine(c.Name), c.From, c.To)
		users := c.UsedBy
		if len(users) == 0 {
			users = []string{"no flag"}
		}
		t.line("  used by: " + strings.Join(users, ", "))
	}
	for _, c := range d.OtherChanges {
		t.value("", "changed "+c.Field, c.From, c.To)
	}
	return t.String()
}

type lines struct{ strings.Builder }

func (t *lines) line(s string) { _, _ = t.WriteString(s + "\n") }

// value writes title and a value before and after. One that isn't there has no
// line, and a null has.
func (t *lines) value(indent, title string, from, to json.RawMessage) {
	t.line(indent + title)
	if from != nil {
		t.line(indent + "  - " + oneLine(from))
	}
	if to != nil {
		t.line(indent + "  + " + oneLine(to))
	}
}

// usersOf lists the flags whose targeting refers to a shared condition,
// directly or by way of other conditions, sorted.
func usersOf(condition string, flags, conditions map[string]any) []string {
	reaches := map[string]bool{condition: true}
	for found := true; found; {
		found = false
		for name, c := range conditions {
			if !reaches[name] && refersTo(c, reaches) {
				reaches[name], found = true, true
			}
		}
	}
	users := []string{}
	for _, name := range slices.Sorted(maps.Keys(flags)) {
		if refersTo(object(flags[name])["targeting"], reaches) {
			users = append(users, name)
		}
	}
	return users
}

// refersTo reports whether v has a {"$ref": name} in it with one of names.
func refersTo(v any, names map[string]bool) bool {
	switch v := v.(type) {
	case map[string]any:
		if name, ok := v["$ref"].(string); ok && names[name] {
			return true
		}
		for _, x := range v {
			if refersTo(x, names) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(x any) bool { return refersTo(x, names) })
	}
	return false
}

// stored is a flag set as it is published. What is empty isn't in it.
func stored(fs *FlagSet) map[string]any {
	if fs == nil {
		return nil
	}
	var v map[string]any
	_ = json.Unmarshal(fs.Canonical(), &v)
	return v
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func bothKeys(a, b map[string]any) []string {
	keys := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.Sort(keys)
	return slices.Compact(keys)
}

// oneLine is v as JSON for people: on one line, with <, > and & as they are, and
// with what a terminal would act on and nobody would see spelled out.
func oneLine(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	var line strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			_, _ = fmt.Fprintf(&line, `\u%04x`, r)
		} else {
			_, _ = line.WriteRune(r)
		}
	}
	return line.String()
}
