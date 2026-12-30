package firestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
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
	// OldTypes and NextTypes are their type maps (ADR-0016), nil if they
	// have none or it isn't known. They tell a double from a whole number,
	// and for toSet().size() a time from its text.
	OldTypes, NextTypes map[string]string
	// UID is request.auth.uid, for get() paths that use it.
	UID string
	// Token is request.auth.token, the caller's claims, for the values the
	// rules need worked out (ranges and joins of claims).
	Token map[string]any
	// After is the finished state of every document the request writes,
	// by path (nil: deleted), for getAfter() and existsAfter(). A write's
	// own document counts as Next when After leaves it out.
	After map[string]map[string]any
	// Read reads a stored document (nil: none) for getAfter() and
	// existsAfter() of a document the request doesn't write, and for size()
	// and toSet().size() of what get() finds. Without it only Old, for the
	// request's own document, is known; other such rules say no.
	Read func(path string) (map[string]any, error)
	// ReadTypes is the type map of a document that Read has read. It may be
	// nil.
	ReadTypes func(path string) map[string]string
}

// withDoubles is op with the numbers that a type map says are doubles as such.
func (op Op) withDoubles() Op {
	op.Old, op.Next = rules.WithDoubles(op.Old, op.OldTypes), rules.WithDoubles(op.Next, op.NextTypes)
	if read, types := op.Read, op.ReadTypes; read != nil && types != nil {
		op.Read = func(path string) (map[string]any, error) {
			doc, err := read(path)
			if err != nil {
				return nil, err
			}
			return rules.WithDoubles(doc, types(path)), nil
		}
	}
	return op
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
	if a.hasRecursive() != b.hasRecursive() {
		return !a.hasRecursive()
	}
	if a.literals() != b.literals() {
		return a.literals() > b.literals()
	}
	return len(a) > len(b)
}

// usesMatches tells whether rules can ask which match statements cover a document
// (context.matches). The import writes that into the manifest. Manifests from
// before it only did so when a match was recursive.
func (m *Manifest) usesMatches() bool {
	if m.UsesMatches {
		return true
	}
	for _, s := range m.Matches {
		if ParseTemplate(s).hasRecursive() {
			return true
		}
	}
	return false
}

// matchingKeys returns the sorted, deduplicated template keys of every match
// statement in m.Matches that binds segs, as []any for Cedar's Set<String>.
func (m *Manifest) matchingKeys(segs []string) []any {
	seen := map[string]bool{}
	var keys []string
	for _, s := range m.Matches {
		tm := ParseTemplate(s)
		if _, ok := tm.bind(segs); !ok {
			continue
		}
		k := tm.key()
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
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
	op = op.withDoubles()
	ti, ok := m.Resolve(op.Path)
	if !ok {
		return rules.Ref{}, nil, fmt.Errorf("%w: %s", ErrNoMatch, op.Path)
	}
	segs := strings.Split(strings.Trim(op.Path, "/"), "/")
	props := map[string]any{}
	if op.Old != nil {
		props = shapeDoc(op.Old, op.OldTypes, ti)
	}
	if op.Next != nil {
		props["__next__"] = shapeDoc(op.Next, op.NextTypes, ti)
	}
	res := rules.Ref{Type: ti.Name, ID: strings.Join(segs[1:], "/"), Properties: props,
		Parents: []rules.Ref{{Type: "Collection", ID: segs[0]}}}
	params := m.Params(op.Path)
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	if m.usesMatches() {
		ctx["matches"] = m.matchingKeys(segs)
	}
	looks, after := m.lookups(ti, params, op)
	if len(looks) > 0 {
		ctx["lookups"] = looks
	}
	if cs := m.lookupCounts(looks, params, op); len(cs) > 0 {
		ctx["counts"] = cs
	}
	if len(after) > 0 {
		ctx["after"] = after
	}
	if vals := m.values(ti, params, op); len(vals) > 0 {
		ctx["values"] = vals
	}
	if m.Diff && op.Old != nil && op.Next != nil {
		ctx["diff"] = diffKeys(op.Old, op.Next, op.OldTypes, op.NextTypes)
	}
	return res, ctx, nil
}

// lookupDocs loads the documents the type's get() and getAfter() values
// read. A missing document is left out, so a check on one of its fields
// fails closed.
func (m *Manifest) lookupDocs(ti *TypeInfo, params map[string]any, op Op) map[string]map[string]any {
	out := map[string]map[string]any{}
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
		path, ok := lookupPath(l, params, op)
		if !ok {
			continue
		}
		if l.After {
			if doc, ok := m.afterDoc(path, op); ok && doc != nil {
				out[name] = doc
			}
			continue
		}
		// The document being created doesn't exist yet.
		if op.Old == nil && path == strings.Trim(op.Path, "/") {
			continue
		}
		if path == strings.Trim(op.Path, "/") && op.Old != nil {
			out[name] = op.Old
			continue
		}
		if op.Read == nil {
			continue
		}
		doc, err := op.Read(path)
		if err != nil || doc == nil {
			continue
		}
		out[name] = doc
	}
	return out
}

// afterDoc is the raw document at path once the request's writes are done.
func (m *Manifest) afterDoc(path string, op Op) (map[string]any, bool) {
	doc, ok := op.After[path]
	if !ok && path == strings.Trim(op.Path, "/") {
		doc, ok = op.Next, op.Next != nil
		if !ok && op.Read == nil {
			doc, ok = op.Old, true
		}
	}
	if !ok {
		if op.Read == nil {
			return nil, false
		}
		d, err := op.Read(path)
		if err != nil {
			return nil, false
		}
		doc = d
	}
	return doc, true
}

// List returns the entity type and context for a query on a collection,
// such as users/alice/posts. The document id is unknown, so wildcards that
// name it stay unbound.
func (m *Manifest) List(collection string, uid string) (string, map[string]any, error) {
	return m.ListAs(collection, Op{UID: uid})
}

// ListAs is List for the caller of op (UID and Token): the values the rules
// need are worked out with their claims. op.Path is ignored. With op.Read,
// what the rules read of other documents is there too, as for one document.
func (m *Manifest) ListAs(collection string, op Op) (string, map[string]any, error) {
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
	if m.usesMatches() {
		ctx["matches"] = m.matchingKeys(strings.Split(probe, "/"))
	}
	op.Path, op.Old, op.Next, op.After = "", nil, nil, nil
	op = op.withDoubles()
	looks, after := m.lookups(ti, params, op)
	if len(looks) > 0 {
		ctx["lookups"] = looks
	}
	if cs := m.lookupCounts(looks, params, op); len(cs) > 0 {
		ctx["counts"] = cs
	}
	if len(after) > 0 {
		ctx["after"] = after
	}
	if vals := m.values(ti, params, op); len(vals) > 0 {
		ctx["values"] = vals
	}
	return ti.Name, ctx, nil
}

// CoversGroup reports whether a match with a leading recursive wildcard
// opens a collection group query for group.
func (m *Manifest) CoversGroup(group string) bool {
	for _, s := range m.Matches {
		if ParseTemplate(s).CoversGroup(group) {
			return true
		}
	}
	for i := range m.Types {
		if ParseTemplate(m.Types[i].Template).CoversGroup(group) {
			return true
		}
	}
	return false
}

// GroupPlan is the entity type and context for a query of one covering
// match of a collection group. Path wildcards and the document id stay
// unbound, except a collection wildcard which is the group's name.
type GroupPlan struct {
	Type    string
	Context map[string]any
}

// ListGroup is ListAs for a collection group query: one plan input per
// match that opens the group. A group that no such match covers is
// ErrNoMatch.
func (m *Manifest) ListGroup(group string, op Op) ([]GroupPlan, error) {
	if !m.CoversGroup(group) {
		return nil, fmt.Errorf("%w: collection group %s", ErrNoMatch, group)
	}
	var out []GroupPlan
	seen := map[string]bool{}
	for i := range m.Types {
		ti := &m.Types[i]
		if seen[ti.Name] || !m.templateCoversGroup(ti.Template, group) {
			continue
		}
		seen[ti.Name] = true
		params := m.groupListParamsFor(group)
		ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
		if m.usesMatches() {
			ctx["matches"] = m.groupMatchKeys(group, nil)
		}
		listOp := op
		listOp.Path, listOp.Old, listOp.Next, listOp.After = "", nil, nil, nil
		listOp = listOp.withDoubles()
		looks := map[string]any{}
		vals := map[string]any{}
		counts := map[string]any{}
		for j := range m.Types {
			if m.Types[j].Name != ti.Name {
				continue
			}
			tj := &m.Types[j]
			if l, _ := m.lookups(tj, params, listOp); len(l) > 0 {
				maps.Copy(looks, l)
			}
			if v := m.values(tj, params, listOp); len(v) > 0 {
				maps.Copy(vals, v)
			}
		}
		if len(looks) > 0 {
			ctx["lookups"] = looks
			if cs := m.lookupCounts(looks, params, listOp); len(cs) > 0 {
				maps.Copy(counts, cs)
			}
		}
		if len(counts) > 0 {
			ctx["counts"] = counts
		}
		if len(vals) > 0 {
			ctx["values"] = vals
		}
		out = append(out, GroupPlan{Type: ti.Name, Context: ctx})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: collection group %s", ErrNoMatch, group)
	}
	return out, nil
}

// RequestGroup is Request for a document as a collection group query sees
// it: only matches that open the group decide, not a more specific match
// for the document's place.
func (m *Manifest) RequestGroup(group string, op Op) (rules.Ref, map[string]any, error) {
	op = op.withDoubles()
	ti, ok := m.resolveGroup(op.Path, group)
	if !ok {
		return rules.Ref{}, nil, fmt.Errorf("%w: %s", ErrNoMatch, op.Path)
	}
	segs := strings.Split(strings.Trim(op.Path, "/"), "/")
	props := map[string]any{}
	if op.Old != nil {
		props = shapeDoc(op.Old, op.OldTypes, ti)
	}
	if op.Next != nil {
		props["__next__"] = shapeDoc(op.Next, op.NextTypes, ti)
	}
	res := rules.Ref{Type: ti.Name, ID: strings.Join(segs[1:], "/"), Properties: props,
		Parents: []rules.Ref{{Type: "Collection", ID: segs[0]}}}
	params := m.groupParams(op.Path, group)
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	if m.usesMatches() {
		ctx["matches"] = m.groupMatchKeys(group, segs)
	}
	looks, after := m.lookups(ti, params, op)
	if len(looks) > 0 {
		ctx["lookups"] = looks
	}
	if cs := m.lookupCounts(looks, params, op); len(cs) > 0 {
		ctx["counts"] = cs
	}
	if len(after) > 0 {
		ctx["after"] = after
	}
	if vals := m.values(ti, params, op); len(vals) > 0 {
		ctx["values"] = vals
	}
	if m.Diff && op.Old != nil && op.Next != nil {
		ctx["diff"] = diffKeys(op.Old, op.Next, op.OldTypes, op.NextTypes)
	}
	return res, ctx, nil
}

// resolveGroup picks the most specific type whose template opens the group
// and matches path.
func (m *Manifest) resolveGroup(path, group string) (*TypeInfo, bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 2 || segs[len(segs)-2] != group {
		return nil, false
	}
	var best *TypeInfo
	var bestT Template
	for i := range m.Types {
		ti := &m.Types[i]
		tm := ParseTemplate(ti.Template)
		if !m.templateCoversGroup(ti.Template, group) {
			continue
		}
		if _, ok := tm.bind(segs); !ok {
			// The stored template may be another match of the same type
			// name; bind a covering match of this group instead.
			bound := false
			for _, s := range m.Matches {
				cm := ParseTemplate(s)
				if cm.CoversGroup(group) {
					if _, ok := cm.bind(segs); ok {
						bound = true
						tm = cm
						break
					}
				}
			}
			if !bound {
				continue
			}
		}
		if best == nil || moreSpecific(tm, bestT) {
			best, bestT = ti, tm
		}
	}
	return best, best != nil
}

// templateCoversGroup reports whether this type's stored template opens the
// group. A covering match whose type name collided is stored on its own type.
func (m *Manifest) templateCoversGroup(template, group string) bool {
	if ParseTemplate(template).CoversGroup(group) {
		return true
	}
	key := ParseTemplate(template).key()
	for _, s := range m.Matches {
		tm := ParseTemplate(s)
		if tm.key() == key && tm.CoversGroup(group) {
			return true
		}
	}
	return false
}

// groupListParams binds only what a collection group query knows: the
// group's name, when the match asks for the collection.
func (m *Manifest) groupListParams(tm Template, group string) map[string]any {
	params := map[string]any{}
	if len(tm) >= 2 {
		coll := tm[len(tm)-2]
		if coll.Var != "" && !coll.Recursive {
			params[coll.Var] = group
		}
	}
	return params
}

// groupListParamsFor binds the collection wildcards of every covering
// template that shares typeName. Two matches for every collection can
// share one Cedar type and name the collection differently.
func (m *Manifest) groupListParamsFor(group string) map[string]any {
	params := map[string]any{}
	clash := map[string]bool{}
	for _, s := range m.Matches {
		tm := ParseTemplate(s)
		if !tm.CoversGroup(group) {
			continue
		}
		for k, v := range m.groupListParams(tm, group) {
			if prev, ok := params[k]; ok && prev != v {
				clash[k] = true
			}
			params[k] = v
		}
	}
	for k := range clash {
		delete(params, k)
	}
	return params
}

// groupParams binds the wildcards of every covering match that covers path.
func (m *Manifest) groupParams(path, group string) map[string]any {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	out := map[string]any{}
	clash := map[string]bool{}
	for _, s := range m.Matches {
		tm := ParseTemplate(s)
		if !tm.CoversGroup(group) {
			continue
		}
		b, ok := tm.bind(segs)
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
	if len(segs) > 0 {
		out["__id__"] = segs[len(segs)-1]
	}
	return out
}

// groupMatchKeys is matchingKeys limited to matches that open the group.
// segs nil means every covering match of the group.
func (m *Manifest) groupMatchKeys(group string, segs []string) []any {
	seen := map[string]bool{}
	var keys []string
	for _, s := range m.Matches {
		tm := ParseTemplate(s)
		if !tm.CoversGroup(group) {
			continue
		}
		if segs != nil {
			if _, ok := tm.bind(segs); !ok {
				continue
			}
		}
		k := tm.key()
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

// CoveredDocuments is the paths of the documents in collection that a match
// statement names one by one, such as posts/special for /posts/special and
// for /{path=**}/special. Where no match covers any document of the
// collection, these are all that are covered.
func (m *Manifest) CoveredDocuments(collection string) []string {
	coll := strings.Trim(collection, "/")
	var out []string
	for i := range m.Types {
		tm := ParseTemplate(m.Types[i].Template)
		if len(tm) == 0 || tm[len(tm)-1].Lit == "" {
			continue
		}
		path := coll + "/" + tm[len(tm)-1].Lit
		if _, ok := tm.bind(strings.Split(path, "/")); ok {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ListDoc is ListAs for one document that a match statement covers: the
// entity type and context for a list of that document.
func (m *Manifest) ListDoc(docPath string, op Op) (string, map[string]any, error) {
	path := strings.Trim(docPath, "/")
	ti, ok := m.Resolve(path)
	if !ok {
		return "", nil, fmt.Errorf("%w: %s", ErrNoMatch, path)
	}
	params := m.Params(path)
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	op.Path, op.Old, op.Next, op.After = "", nil, nil, nil
	op = op.withDoubles()
	looks, after := m.lookups(ti, params, op)
	if len(looks) > 0 {
		ctx["lookups"] = looks
	}
	if cs := m.lookupCounts(looks, params, op); len(cs) > 0 {
		ctx["counts"] = cs
	}
	if len(after) > 0 {
		ctx["after"] = after
	}
	if vals := m.values(ti, params, op); len(vals) > 0 {
		ctx["values"] = vals
	}
	return ti.Name, ctx, nil
}

// UnknownLookups names the context entries for the documents that the rules
// of type typ look up and that aren't in ctx, which ListAs or ListDoc made,
// because their path depends on the document that is listed.
func (m *Manifest) UnknownLookups(typ string, ctx map[string]any) []string {
	params, _ := ctx["params"].(map[string]any)
	var out []string
	for i := range m.Types {
		if m.Types[i].Name != typ {
			continue
		}
		for _, l := range m.Lookups {
			if !slices.Contains(m.Types[i].Lookups, l.Name) || !slices.ContainsFunc(l.Path, func(p LookupPart) bool {
				return p.Param != "" && params[p.Param] == nil || p.Field != "" && p.Doc == "resource"
			}) {
				continue
			}
			if l.After {
				out = append(out, "after."+l.Name)
			} else {
				out = append(out, "lookups."+l.Name)
			}
		}
	}
	return out
}

func (m *Manifest) lookups(ti *TypeInfo, params map[string]any, op Op) (map[string]any, map[string]any) {
	out, after := map[string]any{}, map[string]any{}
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
		if l.After { // getAfter and existsAfter
			if path, ok := lookupPath(l, params, op); ok {
				if st, ok := m.afterState(path, l.Type, op); ok {
					after[name] = st
				}
			}
			continue
		}
		segs := make([]string, 0, len(l.Path))
		for _, p := range l.Path {
			s, _ := part(p, params, op, nil)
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
	return out, after
}

// lookupCounts are the counts that the rules read of the documents that get()
// finds. One that can't be read has none, so rules that read them say no.
func (m *Manifest) lookupCounts(looks, params map[string]any, op Op) map[string]any {
	out := map[string]any{}
	for i := range m.Lookups {
		l := &m.Lookups[i]
		if _, ok := looks[l.Name]; !ok || !l.counted() {
			continue
		}
		path, ok := lookupPath(l, params, op)
		if !ok {
			continue
		}
		doc, types := op.Old, op.OldTypes
		if path != strings.Trim(op.Path, "/") {
			if op.Read == nil {
				continue
			}
			var err error
			if doc, err = op.Read(path); err != nil {
				continue
			}
			types = nil
			if op.ReadTypes != nil {
				types = op.ReadTypes(path)
			}
		}
		if doc != nil {
			out[l.Name] = counts(doc, types, l.Sizes, l.Distinct)
		}
	}
	return out
}

// lookupPath is the path of a lookup's document, false when a part of it
// is missing or not a single segment.
func lookupPath(l *LookupInfo, params map[string]any, op Op) (string, bool) {
	segs := make([]string, 0, len(l.Path))
	for _, p := range l.Path {
		s, _ := part(p, params, op, nil)
		if s == "" || strings.Contains(s, "/") {
			return "", false
		}
		segs = append(segs, s)
	}
	return strings.Join(segs, "/"), true
}

// afterState is {exists, data} of the document at path once the
// request's writes are done; false when it can't be known.
func (m *Manifest) afterState(path, typ string, op Op) (map[string]any, bool) {
	doc, ok := op.After[path]
	if !ok && path == strings.Trim(op.Path, "/") {
		doc, ok = op.Next, op.Next != nil
		if !ok && op.Read == nil {
			doc, ok = op.Old, true
		}
	}
	if !ok {
		if op.Read == nil {
			return nil, false
		}
		d, err := op.Read(path)
		if err != nil {
			return nil, false
		}
		doc = d
	}
	if doc == nil {
		return map[string]any{"exists": false}, true
	}
	for i := range m.Types {
		if m.Types[i].Name == typ {
			return map[string]any{"exists": true, "data": shapeDoc(doc, nil, &m.Types[i])}, true
		}
	}
	return nil, false
}

// part finds the text of a lookup or value part, false when it is missing
// or not a text.
func part(p LookupPart, params map[string]any, op Op, looks map[string]map[string]any) (string, bool) {
	var v any
	switch {
	case p.Lit != "":
		return p.Lit, true
	case p.Param != "":
		v = params[p.Param]
	case p.Auth == "uid":
		if op.UID == "" {
			return "", false
		}
		return op.UID, true
	case p.Claim != "":
		v = op.Token[p.Claim]
	case p.Field != "" && p.Doc == "resource":
		v = op.Old[p.Field]
	case p.Field != "" && p.Doc == "request":
		v = op.Next[p.Field]
	case p.Lookup != "":
		doc := looks[p.Lookup]
		if doc == nil || p.Field == "" {
			return "", false
		}
		v = doc[p.Field]
	default:
		return "", true // the empty literal
	}
	for _, k := range p.Sub {
		m, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		v = m[k]
	}
	s, ok := v.(string)
	return s, ok
}

// diffKeys partitions the top-level fields of old and next into the five sets
// of Firestore's request.resource.data.diff(resource.data): affectedKeys,
// addedKeys, removedKeys, changedKeys, and unchangedKeys.
func diffKeys(old, next map[string]any, oldTypes, nextTypes map[string]string) map[string]any {
	oldT, nextT := typesByField(oldTypes), typesByField(nextTypes)
	var affected, added, removed, changed, unchanged []string
	for k, nv := range next {
		ov, existed := old[k]
		if !existed {
			added = append(added, k)
			affected = append(affected, k)
			continue
		}
		if diffFieldEqual(ov, nv, oldT[k], nextT[k]) {
			unchanged = append(unchanged, k)
		} else {
			changed = append(changed, k)
			affected = append(affected, k)
		}
	}
	for k := range old {
		if _, exists := next[k]; !exists {
			removed = append(removed, k)
			affected = append(affected, k)
		}
	}
	return map[string]any{
		"affectedKeys":  stringSet(affected),
		"addedKeys":     stringSet(added),
		"removedKeys":   stringSet(removed),
		"changedKeys":   stringSet(changed),
		"unchangedKeys": stringSet(unchanged),
	}
}

func diffFieldEqual(ov, nv any, ot, nt map[string]string) bool {
	if len(ot) > 0 {
		var ok bool
		if ov, ok = withTypes(ov, "", ot); !ok {
			return false
		}
	}
	if len(nt) > 0 {
		var ok bool
		if nv, ok = withTypes(nv, "", nt); !ok {
			return false
		}
	}
	os, ok1 := encode(ov)
	ns, ok2 := encode(nv)
	return ok1 && ok2 && os == ns
}

func stringSet(keys []string) []any {
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

// encode writes a value so that two encodings are equal exactly when
// Firestore's == holds for the values: numbers by their value, whatever
// their Go type, and null as "null".
func encode(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "null", true
	case string:
		return "s:" + x, true
	case bool:
		return "b:" + strconv.FormatBool(x), true
	case time.Time:
		return "t:" + x.UTC().Format(time.RFC3339Nano), true
	case []byte:
		return "y:" + string(x), true
	case typedText:
		return x.kind + ":" + x.text, true
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			s, ok := encode(e)
			if !ok {
				return "", false
			}
			parts[i] = strconv.Quote(s)
		}
		return "l:[" + strings.Join(parts, ",") + "]", true
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			s, ok := encode(x[k])
			if !ok {
				return "", false
			}
			parts[i] = strconv.Quote(k) + ":" + strconv.Quote(s)
		}
		return "m:{" + strings.Join(parts, ",") + "}", true
	}
	switch n := v.(type) {
	case int:
		return "n:" + strconv.FormatInt(int64(n), 10), true
	case int64:
		return "n:" + strconv.FormatInt(n, 10), true
	case int32:
		return "n:" + strconv.FormatInt(int64(n), 10), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return "n:" + strconv.FormatInt(i, 10), true
		}
	}
	if f, ok := number(v); ok {
		// A whole float is written as the integer it equals, so 7 == 7.0
		// as in Firestore, and integers past 2^53 stay exact.
		if f == math.Trunc(f) && f >= math.MinInt64 && f < 1<<63 {
			return "n:" + strconv.FormatInt(int64(f), 10), true
		}
		if math.IsNaN(f) {
			return "", false // NaN equals nothing
		}
		return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
	}
	return "", false
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case rules.Double:
		return float64(n), true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// present finds a top-level field or claim, false when it is missing.
func present(p LookupPart, op Op) (any, bool) {
	var m map[string]any
	var name string
	switch {
	case p.Claim != "":
		m, name = op.Token, p.Claim
	case p.Field != "" && p.Doc == "resource":
		m, name = op.Old, p.Field
	case p.Field != "" && p.Doc == "request":
		m, name = op.Next, p.Field
	default:
		return nil, false
	}
	v, ok := m[name]
	for _, k := range p.Sub {
		sub, isMap := v.(map[string]any)
		if !ok || !isMap {
			return nil, false
		}
		v, ok = sub[k]
	}
	return v, ok
}

// values works out the texts the rules of ti read. A value whose part is
// missing or not a text, or a range that Firestore refuses, is left out.
func (m *Manifest) values(ti *TypeInfo, params map[string]any, op Op) map[string]any {
	out := map[string]any{}
	looks := m.lookupDocs(ti, params, op)
	for _, name := range ti.Values {
		for _, vi := range m.Values {
			if vi.Name != name {
				continue
			}
			if vi.Calc != nil {
				if n, ok := calculated(vi.Calc, params, op, looks); ok {
					out[name] = cedarInput(n)
				}
				continue
			}
			if s, ok := vi.compute(params, op, looks); ok {
				out[name] = s
			}
		}
	}
	return out
}

func (vi *ValueInfo) compute(params map[string]any, op Op, looks map[string]map[string]any) (any, bool) {
	switch vi.Kind {
	case "cut":
		if len(vi.Parts) != 1 {
			return "", false
		}
		s, ok := part(vi.Parts[0], params, op, looks)
		if !ok {
			return "", false
		}
		return cut(s, vi.Start, vi.End)
	case "json":
		if len(vi.Parts) != 1 {
			return "", false
		}
		v, ok := present(vi.Parts[0], op)
		if !ok {
			return "", false
		}
		return encode(v)
	case "join":
		var b strings.Builder
		for _, p := range vi.Parts {
			s, ok := part(p, params, op, looks)
			if !ok {
				return "", false
			}
			b.WriteString(s)
		}
		return b.String(), true
	case "trim", "trimSize", "match":
		if len(vi.Parts) != 1 {
			return nil, false
		}
		s, ok := part(vi.Parts[0], params, op, looks)
		if !ok {
			return nil, false
		}
		if vi.Trim || vi.Kind == "trim" || vi.Kind == "trimSize" {
			s = trimText(s)
		}
		switch vi.Kind {
		case "trim":
			return s, true
		case "trimSize":
			return int64(utf16Size(s)), true
		case "match":
			re, err := compileWhole(vi.Pat)
			if err != nil {
				return nil, false
			}
			return re.MatchString(s), true
		}
	}
	return "", false
}

// cut is s[start:end] as Firestore takes it: counted in UTF-16 units, and
// an error (false) when a start is given that is negative or not before the
// end of s, when an end is given that is 0, when end is past the end of s,
// or when end is before start.
func cut(s string, start, end *int) (string, bool) {
	u := utf16.Encode([]rune(s))
	lo, hi := 0, len(u)
	if start != nil {
		if *start < 0 || *start >= len(u) {
			return "", false
		}
		lo = *start
	}
	if end != nil {
		if *end <= 0 || *end > len(u) {
			return "", false
		}
		hi = *end
	}
	if hi < lo {
		return "", false
	}
	return fromUTF16(u[lo:hi]), true
}

// fromUTF16 decodes u, keeping a surrogate that a range cut in half as its
// own (WTF-8) bytes, so that it equals no text but its own.
func fromUTF16(u []uint16) string {
	var b strings.Builder
	for i := 0; i < len(u); i++ {
		c := rune(u[i])
		if utf16.IsSurrogate(c) && i+1 < len(u) {
			if r := utf16.DecodeRune(c, rune(u[i+1])); r != utf8.RuneError {
				b.WriteRune(r)
				i++
				continue
			}
		}
		if utf16.IsSurrogate(c) {
			b.Write([]byte{byte(0xE0 | c>>12), byte(0x80 | (c>>6)&0x3F), byte(0x80 | c&0x3F)})
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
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
// and adds __keys__ and the counts the rules read. A value of another type is left out, so a rule that
// reads it fails closed, as a type error does in Firestore.
func shapeDoc(doc map[string]any, types map[string]string, ti *TypeInfo) map[string]any {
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
	maps.Copy(out, counts(doc, types, ti.Sizes, ti.Distinct))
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
	case "Number":
		return rules.NumberOf(v)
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
