package schemas

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"sort"
)

// Change is one difference between two schema sets. Breaking changes are
// not allowed inside a version (docs/events.md#evolving-a-schema).
type Change struct {
	// Type is the event type, or "envelope".
	Type string
	// Path is a JSON Pointer into the schema, "" for the whole schema.
	Path     string
	Breaking bool
	Message  string
}

func (c Change) String() string {
	kind := "ok"
	if c.Breaking {
		kind = "BREAKING"
	}
	p := c.Path
	if p == "" {
		p = "/"
	}
	return fmt.Sprintf("%s %s %s: %s", kind, c.Type, p, c.Message)
}

// Words that only document a schema: they may change freely.
var docKeywords = map[string]bool{"title": true, "description": true, "$comment": true, "examples": true}

// Keywords whose value is one subschema, or a list of subschemas matched by
// position.
var (
	subschema  = map[string]bool{"items": true, "additionalProperties": true, "not": true, "contains": true, "if": true, "then": true, "else": true}
	subschemas = map[string]bool{"oneOf": true, "anyOf": true, "allOf": true, "prefixItems": true}
)

// Diff compares two schema sets laid out like this package's directory.
// Inside v1 a schema may only gain optional properties and change its
// documentation. Everything else is breaking, widening included: a v1
// consumer may rely on what a field can hold as much as on the field.
// Changes come back sorted by type and path.
func Diff(base, next fs.FS) ([]Change, error) {
	var out []Change
	oe, err := readJSON(base, "event-v1.schema.json")
	if err != nil {
		return nil, err
	}
	ne, err := readJSON(next, "event-v1.schema.json")
	if err != nil {
		return nil, err
	}
	walk("envelope", "", oe, ne, &out)
	oi, err := readIndex(base)
	if err != nil {
		return nil, err
	}
	ni, err := readIndex(next)
	if err != nil {
		return nil, err
	}
	for typ, file := range oi {
		nfile, ok := ni[typ]
		if !ok {
			out = append(out, Change{Type: typ, Breaking: true, Message: "schema removed"})
			continue
		}
		was, err := readJSON(base, file)
		if err != nil {
			return nil, err
		}
		is, err := readJSON(next, nfile)
		if err != nil {
			return nil, err
		}
		walk(typ, "", was, is, &out)
	}
	for typ := range ni {
		if _, ok := oi[typ]; !ok {
			out = append(out, Change{Type: typ, Message: "schema added"})
		}
	}
	// Answers (answers/*.schema.json) follow the same rules.
	oa, err := fs.Glob(base, "answers/*.schema.json")
	if err != nil {
		return nil, err
	}
	for _, file := range oa {
		typ := answerType(file)
		was, err := readJSON(base, file)
		if err != nil {
			return nil, err
		}
		is, err := readJSON(next, file)
		if errors.Is(err, fs.ErrNotExist) {
			out = append(out, Change{Type: typ, Breaking: true, Message: "answer schema removed"})
			continue
		}
		if err != nil {
			return nil, err
		}
		walk(typ, "", was, is, &out)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// Breaking reports whether any change is breaking.
func Breaking(changes []Change) bool {
	return slices.ContainsFunc(changes, func(c Change) bool { return c.Breaking })
}

// CheckGoldens replays the golden events of a base (old) against a new
// schema set: every golden in base must still be in next, byte for byte, and
// validate. Goldens are kept forever (docs/events.md#schemas).
func CheckGoldens(set *Set, base, next fs.FS) []error {
	var errs []error
	names, err := fs.Glob(base, "*.json")
	if err != nil {
		return []error{err}
	}
	for _, name := range names {
		was, err := fs.ReadFile(base, name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		is, err := fs.ReadFile(next, name)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("golden %s was removed: %w", name, err))
			continue
		case !bytes.Equal(was, is):
			errs = append(errs, fmt.Errorf("golden %s was changed; add a new golden instead", name))
		}
		if err := set.Validate(was); err != nil {
			errs = append(errs, fmt.Errorf("golden %s: %w", name, err))
		}
	}
	return errs
}

func readJSON(fsys fs.FS, name string) (any, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

func walk(typ, path string, o, n any, out *[]Change) {
	brk := func(p, format string, args ...any) {
		*out = append(*out, Change{Type: typ, Path: p, Breaking: true, Message: fmt.Sprintf(format, args...)})
	}
	om, ok1 := o.(map[string]any)
	nm, ok2 := n.(map[string]any)
	if !ok1 || !ok2 {
		if !reflect.DeepEqual(o, n) {
			brk(path, "changed from %s to %s", js(o), js(n))
		}
		return
	}
	keys := map[string]bool{}
	for k := range om {
		keys[k] = true
	}
	for k := range nm {
		keys[k] = true
	}
	for _, k := range sortedKeys(keys) {
		ov, inOld := om[k]
		nv, inNew := nm[k]
		p := path + "/" + k
		switch {
		case docKeywords[k]:
		case k == "properties" || k == "$defs":
			walkProperties(typ, p, ov, nv, out)
		case k == "required":
			if !sameSet(ov, nv) {
				brk(p, "required changed from %s to %s", js(ov), js(nv))
			}
		case !inOld:
			brk(p, "keyword added: %s", js(nv))
		case !inNew:
			brk(p, "keyword removed (was %s)", js(ov))
		case subschema[k]:
			walk(typ, p, ov, nv, out)
		case subschemas[k]:
			ol, _ := ov.([]any)
			nl, _ := nv.([]any)
			if len(ol) != len(nl) {
				brk(p, "%d branches, was %d", len(nl), len(ol))
				continue
			}
			for i := range ol {
				walk(typ, fmt.Sprintf("%s/%d", p, i), ol[i], nl[i], out)
			}
		default:
			if !reflect.DeepEqual(ov, nv) {
				brk(p, "changed from %s to %s", js(ov), js(nv))
			}
		}
	}
}

// walkProperties allows new properties (required is checked on its own)
// and refuses removed ones.
func walkProperties(typ, path string, o, n any, out *[]Change) {
	om, _ := o.(map[string]any)
	nm, _ := n.(map[string]any)
	keys := map[string]bool{}
	for k := range om {
		keys[k] = true
	}
	for k := range nm {
		keys[k] = true
	}
	for _, k := range sortedKeys(keys) {
		ov, inOld := om[k]
		nv, inNew := nm[k]
		p := path + "/" + k
		switch {
		case !inNew:
			*out = append(*out, Change{Type: typ, Path: p, Breaking: true, Message: "property removed"})
		case !inOld:
			*out = append(*out, Change{Type: typ, Path: p, Message: "property added"})
		default:
			walk(typ, p, ov, nv, out)
		}
	}
}

func sameSet(a, b any) bool {
	set := func(v any) []string {
		l, _ := v.([]any)
		out := make([]string, 0, len(l))
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(set(a), set(b))
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func js(v any) string {
	if v == nil {
		return "nothing"
	}
	b, _ := json.Marshal(v)
	return string(b)
}
