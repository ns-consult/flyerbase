package firestore

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// ErrNoMatch means no match statement covers the path, so nothing is allowed.
var ErrNoMatch = errors.New("no match statement covers the path")

// Op is one document operation as the enforcement point sees it.
type Op struct {
	// Path is the document path, such as users/alice/posts/p1.
	Path string
	// Old is the stored document, nil when it does not exist. Next is the
	// proposed document on a create or update.
	Old, Next map[string]any
	// UID is request.auth.uid, for get() paths that use it.
	UID string
}

// Resolve picks the entity type for a document path: the most specific
// template that matches it, non-recursive ones first.
func (m *Manifest) Resolve(path string) (*TypeInfo, bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var best *TypeInfo
	var bestT Template
	for i := range m.Types {
		ti := &m.Types[i]
		tm := ParseTemplate(ti.Template)
		if _, ok := tm.bind(segs); !ok {
			continue
		}
		if best == nil || moreSpecific(tm, bestT) {
			best, bestT = ti, tm
		}
	}
	return best, best != nil
}

func moreSpecific(a, b Template) bool {
	if a.recursive() != b.recursive() {
		return !a.recursive()
	}
	if a.literals() != b.literals() {
		return a.literals() > b.literals()
	}
	return len(a) > len(b)
}

// Params binds the wildcards of every match statement that covers path.
// A name bound to two different values is left out, so rules using it
// fail closed.
func (m *Manifest) Params(path string) map[string]any {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	out := map[string]any{}
	clash := map[string]bool{}
	for _, s := range m.Matches {
		b, ok := ParseTemplate(s).bind(segs)
		if !ok {
			continue
		}
		for k, v := range b {
			if prev, ok := out[k]; ok && prev != v {
				clash[k] = true
			}
			out[k] = v
		}
	}
	for k := range clash {
		delete(out, k)
	}
	out["__id__"] = segs[len(segs)-1]
	return out
}

// Request builds the rules request for a document operation. The action
// is the Data API's: get, create, update or delete. The returned context
// holds params and lookups; the caller adds its own entries, such as
// updateMask.
func (m *Manifest) Request(op Op) (rules.Ref, map[string]any, error) {
	ti, ok := m.Resolve(op.Path)
	if !ok {
		return rules.Ref{}, nil, fmt.Errorf("%w: %s", ErrNoMatch, op.Path)
	}
	segs := strings.Split(strings.Trim(op.Path, "/"), "/")
	props := map[string]any{}
	if op.Old != nil {
		props = shapeDoc(op.Old, ti)
	}
	if op.Next != nil {
		props["__next__"] = shapeDoc(op.Next, ti)
	}
	res := rules.Ref{Type: ti.Name, ID: strings.Join(segs[1:], "/"), Properties: props,
		Parents: []rules.Ref{{Type: "Collection", ID: segs[0]}}}
	params := m.Params(op.Path)
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	if looks := m.lookups(ti, params, op); len(looks) > 0 {
		ctx["lookups"] = looks
	}
	return res, ctx, nil
}

// List returns the entity type and context for a query on a collection,
// such as users/alice/posts. The document id is unknown, so wildcards that
// name it stay unbound.
func (m *Manifest) List(collection string, uid string) (string, map[string]any, error) {
	probe := strings.Trim(collection, "/") + "/\x00"
	ti, ok := m.Resolve(probe)
	if !ok {
		return "", nil, fmt.Errorf("%w: %s", ErrNoMatch, collection)
	}
	params := m.Params(probe)
	for k, v := range params {
		if s, _ := v.(string); strings.Contains(s, "\x00") {
			delete(params, k)
		}
	}
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	if looks := m.lookups(ti, params, Op{UID: uid}); len(looks) > 0 {
		ctx["lookups"] = looks
	}
	return ti.Name, ctx, nil
}

func (m *Manifest) lookups(ti *TypeInfo, params map[string]any, op Op) map[string]any {
	out := map[string]any{}
	for _, name := range ti.Lookups {
		var l *LookupInfo
		for i := range m.Lookups {
			if m.Lookups[i].Name == name {
				l = &m.Lookups[i]
			}
		}
		if l == nil {
			continue
		}
		segs := make([]string, 0, len(l.Path))
		for _, p := range l.Path {
			var s string
			switch {
			case p.Lit != "":
				s = p.Lit
			case p.Param != "":
				s, _ = params[p.Param].(string)
			case p.Auth == "uid":
				s = op.UID
			case p.Field != "" && p.Doc == "resource":
				s, _ = op.Old[p.Field].(string)
			case p.Field != "" && p.Doc == "request":
				s, _ = op.Next[p.Field].(string)
			}
			if s == "" || strings.Contains(s, "/") {
				segs = nil
				break
			}
			segs = append(segs, s)
		}
		// The document being created doesn't exist yet. Its resource is in
		// the request, so a lookup of it would find it: leave it out.
		if len(segs) == len(l.Path) && (op.Old != nil || strings.Join(segs, "/") != strings.Trim(op.Path, "/")) {
			out[name] = strings.Join(segs[1:], "/")
		}
	}
	return out
}

func paramSizes(params map[string]any) map[string]any {
	out := make(map[string]any, len(params))
	for k, v := range params {
		if s, ok := v.(string); ok {
			out[k] = utf8.RuneCountInString(s)
		}
	}
	return out
}

// shapeDoc keeps the fields whose values fit the types the rules expect,
// and adds __keys__. A value of another type is left out, so a rule that
// reads it fails closed, as a type error does in Firestore.
func shapeDoc(doc map[string]any, ti *TypeInfo) map[string]any {
	out := shapeRecord(doc, ti.Fields)
	keys := make([]any, 0, len(doc))
	names := make([]string, 0, len(doc))
	for k := range doc {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		keys = append(keys, k)
	}
	out["__keys__"] = keys
	if len(ti.Sizes) > 0 {
		sizes := map[string]any{}
		for _, n := range ti.Sizes {
			if n == "__doc__" {
				sizes[n] = len(keys)
				continue
			}
			switch v := doc[n].(type) {
			case string:
				sizes[n] = utf8.RuneCountInString(v)
			case []any:
				sizes[n] = len(v)
			case map[string]any:
				sizes[n] = len(v)
			}
		}
		out["__sizes__"] = sizes
	}
	return out
}

func shapeRecord(doc map[string]any, fields map[string]*Type) map[string]any {
	out := map[string]any{}
	for name, ft := range fields {
		v, ok := doc[name]
		if !ok || v == nil {
			continue
		}
		if sv, ok := shape(v, ft); ok {
			out[name] = sv
		}
	}
	return out
}

func shape(v any, t *Type) (any, bool) {
	switch t.Kind {
	case "String", "":
		s, ok := v.(string)
		return s, ok
	case "Long":
		switch n := v.(type) {
		case float64:
			if n == math.Trunc(n) && math.Abs(n) < 1<<53 {
				return n, true
			}
		case int, int64, int32:
			return n, true
		}
		return nil, false
	case "Bool":
		b, ok := v.(bool)
		return b, ok
	case "datetime":
		switch x := v.(type) {
		case time.Time:
			return x.UTC().Format(time.RFC3339Nano), true
		case string:
			if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return x, true
			}
		}
		return nil, false
	case "Set":
		list, ok := v.([]any)
		if !ok {
			return nil, false
		}
		out := make([]any, 0, len(list))
		for _, e := range list {
			se, ok := shape(e, t.Elem)
			if !ok {
				// One misfit drops the whole list: keeping the rest could
				// widen a hasOnly().
				return nil, false
			}
			out = append(out, se)
		}
		return out, true
	case "Record":
		mv, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		return shapeRecord(mv, t.Fields), true
	}
	return nil, false
}
