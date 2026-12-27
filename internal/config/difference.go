package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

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
	diff := Difference(prev, fs)
	if diff == "" {
		diff = "no change\n"
	}
	return head + diff + "Nothing was published.\n", nil
}

// Difference describes what changes from a, or from nothing if it is nil, to
// b: the flags that are new, gone and changed, the shared conditions that
// changed with the flags of b that use them, and the set's own metadata and
// schema. It goes by the canonical form, so it is empty exactly if both are
// the same revision.
func Difference(a, b *FlagSet) string {
	was, is := stored(a), stored(b)
	var d difference

	flagsWas, flagsAre := object(was["flags"]), object(is["flags"])
	var changed []string
	for _, name := range bothKeys(flagsWas, flagsAre) {
		if _, ok := flagsWas[name]; !ok {
			d.line("new flag: " + name)
		} else if _, ok := flagsAre[name]; ok && !sameJSON(flagsWas[name], flagsAre[name]) {
			changed = append(changed, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(flagsWas)) {
		if _, ok := flagsAre[name]; !ok {
			d.line("gone flag: " + name)
		}
	}
	for _, name := range changed {
		d.line("changed flag: " + name)
		x, y := object(flagsWas[name]), object(flagsAre[name])
		d.value("  ", "state", x, y, "state")
		variantsWere, variantsAre := object(x["variants"]), object(y["variants"])
		for _, v := range bothKeys(variantsWere, variantsAre) {
			d.value("  ", "variant "+oneLine(v), variantsWere, variantsAre, v)
		}
		for _, field := range []string{"defaultVariant", "targeting", "metadata"} {
			d.value("  ", field, x, y, field)
		}
	}

	conditionsWere, conditionsAre := object(was["$evaluators"]), object(is["$evaluators"])
	for _, name := range bothKeys(conditionsWere, conditionsAre) {
		if d.value("", "changed condition: "+oneLine(name), conditionsWere, conditionsAre, name) {
			users := usersOf(name, flagsAre, conditionsAre)
			if len(users) == 0 {
				users = []string{"no flag"}
			}
			d.line("  used by: " + strings.Join(users, ", "))
		}
	}
	for _, field := range []string{"metadata", "$schema"} {
		d.value("", "changed "+field, was, is, field)
	}
	return d.String()
}

type difference struct{ strings.Builder }

func (d *difference) line(s string) { _, _ = d.WriteString(s + "\n") }

// value writes title and the values of key in a and b, if they differ, and
// reports whether they do. One that isn't there has no line, and a null has.
func (d *difference) value(indent, title string, a, b map[string]any, key string) bool {
	x, inA := a[key]
	y, inB := b[key]
	if inA == inB && sameJSON(x, y) {
		return false
	}
	d.line(indent + title)
	if inA {
		d.line(indent + "  - " + oneLine(x))
	}
	if inB {
		d.line(indent + "  + " + oneLine(y))
	}
	return true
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
	var users []string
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

// oneLine is v as JSON for people: on one line, with <, > and & as they are.
func oneLine(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}
