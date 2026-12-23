package dataapi

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Transform ops, as Firestore's field transforms (issue #316).
const (
	// TransformServerTimestamp sets the field to the write's commit time,
	// an RFC 3339 string with nanoseconds: the event's time.
	TransformServerTimestamp = "serverTimestamp"
	// TransformIncrement adds value to the field (0 when it is not a number).
	TransformIncrement = "increment"
	// TransformMaximum sets the field to the larger of it and value.
	TransformMaximum = "maximum"
	// TransformMinimum sets the field to the smaller of it and value.
	TransformMinimum = "minimum"
	// TransformArrayUnion appends the elements of value the array lacks.
	TransformArrayUnion = "arrayUnion"
	// TransformArrayRemove removes every element equal to one in value.
	TransformArrayRemove = "arrayRemove"
)

// Transform changes one field from its value at commit, so concurrent
// writers don't need a transaction for counters, timestamps or sets.
type Transform struct {
	// Field is a dotted path into the document.
	Field string `json:"field"`
	Op    string `json:"op"`
	// Value is the operand: a number for increment, maximum and minimum,
	// an array for arrayUnion and arrayRemove, absent for serverTimestamp.
	Value any `json:"value,omitempty"`
}

func checkTransforms(ts []Transform, mask []string) error {
	seen := map[string]bool{}
	for _, m := range mask {
		seen[m] = true
	}
	for _, t := range ts {
		if t.Field == "" || slices.Contains(strings.Split(t.Field, "."), "") {
			return fmt.Errorf("%w: transform field %q", ErrBadInput, t.Field)
		}
		if seen[t.Field] {
			return fmt.Errorf("%w: %s is both written and transformed", ErrBadInput, t.Field)
		}
		seen[t.Field] = true
		switch t.Op {
		case TransformServerTimestamp:
		case TransformIncrement, TransformMaximum, TransformMinimum:
			if _, ok := t.Value.(float64); !ok {
				return fmt.Errorf("%w: %s of %s needs a number", ErrBadInput, t.Op, t.Field)
			}
		case TransformArrayUnion, TransformArrayRemove:
			if _, ok := t.Value.([]any); !ok {
				return fmt.Errorf("%w: %s of %s needs an array", ErrBadInput, t.Op, t.Field)
			}
		default:
			return fmt.Errorf("%w: transform op %q", ErrBadInput, t.Op)
		}
	}
	return nil
}

// applyTransforms changes doc in place and returns each transform's
// result: the new value, or nil for the array transforms, as Firestore.
func applyTransforms(doc map[string]any, ts []Transform, now time.Time) []any {
	out := make([]any, len(ts))
	for i, t := range ts {
		segs := strings.Split(t.Field, ".")
		cur, _ := lookupPath(doc, segs)
		var next any
		switch t.Op {
		case TransformServerTimestamp:
			next = now.UTC().Format(time.RFC3339Nano)
		case TransformIncrement:
			c, _ := cur.(float64)
			next = c + t.Value.(float64)
		case TransformMaximum, TransformMinimum:
			v := t.Value.(float64)
			next = v
			if c, ok := cur.(float64); ok && (t.Op == TransformMaximum) == (c > v) {
				next = c
			}
		case TransformArrayUnion:
			arr, _ := cur.([]any)
			arr = slices.Clone(arr)
			for _, e := range t.Value.([]any) {
				if !slices.ContainsFunc(arr, func(x any) bool { return jsonEqual(x, e) }) {
					arr = append(arr, e)
				}
			}
			next = nonNil(arr)
		case TransformArrayRemove:
			arr, _ := cur.([]any)
			var kept []any
			for _, x := range arr {
				if !slices.ContainsFunc(t.Value.([]any), func(e any) bool { return jsonEqual(x, e) }) {
					kept = append(kept, x)
				}
			}
			next = nonNil(kept)
		}
		setPath(doc, segs, next)
		if t.Op != TransformArrayUnion && t.Op != TransformArrayRemove {
			out[i] = next
		}
	}
	return out
}

func nonNil(a []any) []any {
	if a == nil {
		return []any{}
	}
	return a
}

// applyMask copies the fields in mask, dotted paths into nested maps, from
// data into doc; a path absent from data is removed from doc.
func applyMask(doc, data map[string]any, mask []string) {
	for _, f := range mask {
		segs := strings.Split(f, ".")
		if v, ok := lookupPath(data, segs); ok {
			setPath(doc, segs, v)
		} else {
			deletePath(doc, segs)
		}
	}
}

func lookupPath(doc map[string]any, segs []string) (any, bool) {
	v, ok := doc[segs[0]]
	if !ok || len(segs) == 1 {
		return v, ok
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		return nil, false
	}
	return lookupPath(m, segs[1:])
}

// setPath sets a nested field, copying the maps on its way so that the
// document it was cloned from keeps its values.
func setPath(doc map[string]any, segs []string, v any) {
	if len(segs) == 1 {
		doc[segs[0]] = v
		return
	}
	child, _ := doc[segs[0]].(map[string]any)
	child = maps.Clone(child)
	if child == nil {
		child = map[string]any{}
	}
	setPath(child, segs[1:], v)
	doc[segs[0]] = child
}

func deletePath(doc map[string]any, segs []string) {
	if len(segs) == 1 {
		delete(doc, segs[0])
		return
	}
	child, ok := doc[segs[0]].(map[string]any)
	if !ok {
		return
	}
	child = maps.Clone(child)
	deletePath(child, segs[1:])
	doc[segs[0]] = child
}

// leafPaths lists the dotted paths of data's leaves: what a merge writes
// when it names no mask. An empty map is a leaf.
func leafPaths(data map[string]any) []string {
	var out []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			p := prefix + k
			if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
				walk(p+".", sub)
				continue
			}
			out = append(out, p)
		}
	}
	walk("", data)
	slices.Sort(out)
	return out
}

// topLevel is the sorted set of top-level fields that a mask and
// transforms touch: the update mask the rules and the event see, as
// Firestore's affectedKeys().
func topLevel(mask []string, ts []Transform) []string {
	set := map[string]bool{}
	for _, f := range mask {
		set[strings.SplitN(f, ".", 2)[0]] = true
	}
	for _, t := range ts {
		set[strings.SplitN(t.Field, ".", 2)[0]] = true
	}
	return slices.Sorted(maps.Keys(set))
}
