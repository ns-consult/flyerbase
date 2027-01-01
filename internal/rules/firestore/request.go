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
	// NoToken is set when request.auth.token cannot be read: a guest, or an
	// agent acting for a user, who does not get the agent's claims.
	NoToken bool
	// After is the finished state of every document the request writes,
	// by path (nil: deleted), for getAfter() and existsAfter(). A write's
	// own document counts as Next when After leaves it out.
	After map[string]map[string]any
	// AfterTypes are the type maps of the documents in After (ADR-0016).
	AfterTypes map[string]map[string]string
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
	if op.After != nil {
		after := make(map[string]map[string]any, len(op.After))
		for path, doc := range op.After {
			after[path] = rules.WithDoubles(doc, op.AfterTypes[path])
		}
		op.After = after
	}
	if read, types := op.Read, op.ReadTypes; read != nil && types != nil {
		op.Read = func(path string) (map[string]any, error) {
			doc, err := read(path)
			if err != nil {
				return nil, err
			}
			return rules.WithDoubles(doc, types(path)), nil
		}
	}
	return op.cachedReads()
}

// cachedReads is op with each stored document read at most once.
func (op Op) cachedReads() Op {
	if op.Read == nil {
		return op
	}
	type hit struct {
		doc map[string]any
		err error
	}
	docs := map[string]hit{}
	read := op.Read
	op.Read = func(path string) (map[string]any, error) {
		if h, ok := docs[path]; ok {
			return h.doc, h.err
		}
		doc, err := read(path)
		docs[path] = hit{doc, err}
		return doc, err
	}
	if types := op.ReadTypes; types != nil {
		seen := map[string]map[string]string{}
		op.ReadTypes = func(path string) map[string]string {
			if t, ok := seen[path]; ok {
				return t
			}
			t := types(path)
			seen[path] = t
			return t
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
// (context.matches): only a recursive one covers a type in part.
func (m *Manifest) usesMatches() bool {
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
	ts := make([]Template, len(m.Matches))
	for i, s := range m.Matches {
		ts[i] = ParseTemplate(s)
	}
	return bindAll(ts, strings.Split(strings.Trim(path, "/"), "/"))
}

// bindAll is Params for the match statements ts.
func bindAll(ts []Template, segs []string) map[string]any {
	out := map[string]any{}
	clash := map[string]bool{}
	for _, t := range ts {
		b, ok := t.bind(segs)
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
	ctx := m.context(ti, params, m.matchingKeys(segs), op)
	if m.Diff && op.Old != nil && op.Next != nil {
		ctx["diff"] = diffKeys(op.Old, op.Next, op.OldTypes, op.NextTypes)
	}
	return res, ctx, nil
}

// context is what the rules for ti read besides the document and the caller:
// params, the keys of the match statements that count, and what op looks up.
func (m *Manifest) context(ti *TypeInfo, params map[string]any, matches []any, op Op) map[string]any {
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	if m.usesMatches() {
		ctx["matches"] = matches
	}
	looks, after := m.lookups(ti, params, op)
	if len(looks) > 0 {
		ctx["lookups"] = looks
	}
	if cs := m.lookupCounts(ti, looks, params, op); len(cs) > 0 {
		ctx["counts"] = cs
	}
	if len(after) > 0 {
		ctx["after"] = after
	}
	if vals := m.values(ti, params, op); len(vals) > 0 {
		ctx["values"] = vals
	}
	return ctx
}

// lookupDocs loads the documents the type's get() and getAfter() values
// read. A missing document is left out, so a check on one of its fields
// fails closed.
func (m *Manifest) lookupDocs(ti *TypeInfo, params map[string]any, op Op) lookedUp {
	_, _, found := m.resolvedLookups(ti, params, op)
	return found
}

// lookupsOf are the lookups of ti in the order they were written, so a
// chained lookup finds the document that an earlier one read.
func (m *Manifest) lookupsOf(ti *TypeInfo) []*LookupInfo {
	var out []*LookupInfo
	for i := range m.Lookups {
		if slices.Contains(ti.Lookups, m.Lookups[i].Name) {
			out = append(out, &m.Lookups[i])
		}
	}
	return out
}

// resolvedLookups works out every lookup of ti. A later lookup may read a
// field of a document that an earlier one found.
func (m *Manifest) resolvedLookups(ti *TypeInfo, params map[string]any, op Op) (map[string]any, map[string]any, lookedUp) {
	looks, after := map[string]any{}, map[string]any{}
	found := lookedUp{docs: map[string]map[string]any{}, types: map[string]map[string]string{}}
	need := map[string]bool{}
	ls := m.lookupsOf(ti)
	for _, l := range ls {
		if l.After || m.lookupDataNeeded(ti, l.Name) {
			need[l.Name] = true
		}
		for _, p := range l.Path {
			markLookupReads(p, need)
		}
	}
	for _, l := range ls {
		if l.After {
			state, segs := lookupSegs(l, params, op, found)
			switch state {
			case lookupError:
				continue
			case lookupNone:
				after[l.Name] = map[string]any{"exists": false}
			default:
				path := strings.Join(segs, "/")
				if st, ok := m.afterState(path, l.Type, op); ok {
					after[l.Name] = st
				}
				if need[l.Name] {
					if doc, types, ok := m.afterDoc(path, op); ok && doc != nil {
						found.docs[l.Name], found.types[l.Name] = doc, types
					}
				}
			}
			continue
		}
		state, segs := lookupSegs(l, params, op, found)
		switch state {
		case lookupError:
			continue
		case lookupNone:
			looks[l.Name] = lookupNoneID
		default:
			id := strings.Join(segs[1:], "/")
			path := strings.Join(segs, "/")
			// The document being created doesn't exist yet. Its resource is
			// in the request, so a lookup of it would find it: name none.
			if op.Old == nil && path == strings.Trim(op.Path, "/") {
				id = lookupNoneID
			}
			looks[l.Name] = id
			if need[l.Name] && id != lookupNoneID {
				m.loadLookupDoc(l.Name, path, op, &found)
			}
		}
	}
	return looks, after, found
}

func markLookupReads(p LookupPart, need map[string]bool) {
	if p.Lookup != "" {
		need[p.Lookup] = true
	}
	for _, j := range p.Join {
		markLookupReads(j, need)
	}
}

func (m *Manifest) loadLookupDoc(name, path string, op Op, found *lookedUp) {
	if op.Old == nil && path == strings.Trim(op.Path, "/") {
		return
	}
	if path == strings.Trim(op.Path, "/") && op.Old != nil {
		found.docs[name], found.types[name] = op.Old, op.OldTypes
		return
	}
	if op.Read == nil {
		return
	}
	doc, err := op.Read(path)
	if err != nil || doc == nil {
		return
	}
	found.docs[name] = doc
	if op.ReadTypes != nil {
		found.types[name] = op.ReadTypes(path)
	}
}

// afterDoc is the raw document at path once the request's writes are done,
// with its type map.
func (m *Manifest) afterDoc(path string, op Op) (map[string]any, map[string]string, bool) {
	doc, ok := op.After[path]
	var types map[string]string
	if ok {
		types = op.AfterTypes[path]
	}
	if !ok && path == strings.Trim(op.Path, "/") {
		doc, ok = op.Next, op.Next != nil
		types = op.NextTypes
		if !ok && op.Read == nil {
			doc, ok = op.Old, true
			types = op.OldTypes
		}
	}
	if !ok {
		if op.Read == nil {
			return nil, nil, false
		}
		d, err := op.Read(path)
		if err != nil {
			return nil, nil, false
		}
		doc = d
		if op.ReadTypes != nil {
			types = op.ReadTypes(path)
		}
	}
	return doc, types, true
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

func (m *Manifest) lookups(ti *TypeInfo, params map[string]any, op Op) (map[string]any, map[string]any) {
	looks, after, _ := m.resolvedLookups(ti, params, op)
	return looks, after
}

// lookupCounts are the counts that the rules read of the documents that get()
// finds. One that can't be read has none, so rules that read them say no.
func (m *Manifest) lookupCounts(ti *TypeInfo, looks, params map[string]any, op Op) map[string]any {
	out := map[string]any{}
	found := m.lookupDocs(ti, params, op)
	for i := range m.Lookups {
		l := &m.Lookups[i]
		if _, ok := looks[l.Name]; !ok || !l.counted() {
			continue
		}
		path, ok := lookupPath(l, params, op, found)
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

// lookupNoneID is the entity id of a lookup whose path is there but names
// no document: a value that can't be a document id, or the document that a
// create is making. It is not loaded, so exists() is false.
const lookupNoneID = "\x00"

const (
	lookupOK = iota
	lookupNone
	lookupError
)

// lookupPath is the path of a lookup's document, false when a part of it
// is missing or not a single segment.
func lookupPath(l *LookupInfo, params map[string]any, op Op, looks lookedUp) (string, bool) {
	state, segs := lookupSegs(l, params, op, looks)
	if state != lookupOK {
		return "", false
	}
	return strings.Join(segs, "/"), true
}

// lookupSegs works out a lookup path. A missing part is an error. A part
// that is there but can't be a document name means there is no document.
// A missing part wins over an invalid one.
func lookupSegs(l *LookupInfo, params map[string]any, op Op, looks lookedUp) (int, []string) {
	segs := make([]string, 0, len(l.Path))
	none := false
	for _, p := range l.Path {
		if len(p.Join) > 0 {
			name, kind := joinName(p.Join, params, op, looks)
			switch kind {
			case lookupError:
				return lookupError, nil
			case lookupNone:
				none = true
			default:
				segs = append(segs, name)
			}
			continue
		}
		s, present := lookupValue(p, params, op, looks)
		if !present {
			return lookupError, nil
		}
		name, kind := pathName(s)
		switch kind {
		case lookupError:
			return lookupError, nil
		case lookupNone:
			none = true
		default:
			segs = append(segs, name)
		}
	}
	if none {
		return lookupNone, nil
	}
	return lookupOK, segs
}

// joinName puts a path segment together. A part that is missing or not a
// text is an error. An empty result, ".", ".." or a result with a "/" names
// no document.
func joinName(parts []LookupPart, params map[string]any, op Op, looks lookedUp) (string, int) {
	var b strings.Builder
	for _, p := range parts {
		v, present := lookupValue(p, params, op, looks)
		if !present {
			return "", lookupError
		}
		s, ok := v.(string)
		if !ok {
			return "", lookupError
		}
		if partKind(p, op, looks, false) != "" { // a time or a reference, kept as a text
			return "", lookupError
		}
		b.WriteString(s)
	}
	name := b.String()
	if !docName(name) {
		return "", lookupNone
	}
	return name, lookupOK
}

func docName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.Contains(s, "/")
}

// pathName is the document name Firestore writes for a path part. A list, a
// map or bytes is an error. A number, null, true or false is written out as
// a name. An empty text, ".", ".." or a text with a "/" names no document.
func pathName(v any) (string, int) {
	switch x := v.(type) {
	case string:
		if !docName(x) {
			return "", lookupNone
		}
		return x, lookupOK
	case nil:
		return "null", lookupOK
	case bool:
		if x {
			return "true", lookupOK
		}
		return "false", lookupOK
	case int:
		return strconv.Itoa(x), lookupOK
	case int64:
		return strconv.FormatInt(x, 10), lookupOK
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "", lookupError
		}
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10), lookupOK
		}
		return strconv.FormatFloat(x, 'f', -1, 64), lookupOK
	case json.Number:
		return pathName(x.String())
	case rules.Double:
		return pathName(float64(x))
	default:
		return "", lookupError
	}
}

// lookupValue is the value of one path part, false when it is missing or
// the parent map is not there.
func lookupValue(p LookupPart, params map[string]any, op Op, looks lookedUp) (any, bool) {
	switch {
	case p.Lit != "":
		return p.Lit, true
	case p.Param != "":
		v, ok := params[p.Param]
		return v, ok
	case p.Auth == "uid":
		if op.UID == "" {
			return nil, false
		}
		return op.UID, true
	}
	var v any
	var ok bool
	switch {
	case p.Auth == "token" || p.Claim != "":
		if op.NoToken || op.UID == "" {
			return nil, false
		}
		tok := op.Token
		if tok == nil {
			tok = map[string]any{}
		}
		if p.Auth == "token" {
			v, ok = tok, true
		} else {
			v, ok = tok[p.Claim]
		}
	case p.Doc == "resource":
		if op.Old == nil {
			return nil, false
		}
		if p.Field == "" {
			v, ok = op.Old, true
		} else {
			v, ok = op.Old[p.Field]
		}
	case p.Doc == "request":
		if op.Next == nil {
			return nil, false
		}
		if p.Field == "" {
			v, ok = op.Next, true
		} else {
			v, ok = op.Next[p.Field]
		}
	case p.Lookup != "":
		doc := looks.docs[p.Lookup]
		if doc == nil {
			return nil, false
		}
		if p.Field == "" {
			v, ok = doc, true
		} else {
			v, ok = doc[p.Field]
		}
	default:
		s, got := part(p, params, op, looks)
		return s, got
	}
	if !ok {
		return nil, false
	}
	for _, k := range p.Sub {
		m, isMap := v.(map[string]any)
		if !isMap {
			return nil, false
		}
		v, ok = m[k]
		if !ok {
			return nil, false
		}
	}
	if p.Default != nil { // map.get(), whose key may be empty
		m, isMap := v.(map[string]any)
		if !isMap {
			return nil, false
		}
		if got, has := m[p.Get]; has {
			if noName(partKind(p, op, looks, true)) {
				return nil, false
			}
			return got, true
		}
		return *p.Default, true
	}
	if noName(partKind(p, op, looks, false)) {
		return nil, false
	}
	return v, true
}

// noName is whether a field of this kind is an error as a part of a path.
func noName(kind string) bool { return kind == "bytes" || kind == "timestamp" }

// partKind is what the type map says of a document field used as a path part,
// such as "bytes", or "" if it says nothing. Claims have no type map. The key
// is the field path, such as "meta.t".
func partKind(p LookupPart, op Op, looks lookedUp, getKey bool) string {
	var types map[string]string
	switch {
	case p.Lookup != "":
		types = looks.types[p.Lookup]
	case p.Doc == "resource":
		types = op.OldTypes
	case p.Doc == "request":
		types = op.NextTypes
	default:
		return ""
	}
	if len(types) == 0 {
		return ""
	}
	var segs []string
	if p.Field != "" {
		segs = append(segs, p.Field)
	}
	segs = append(segs, p.Sub...)
	if getKey {
		segs = append(segs, p.Get)
	}
	if len(segs) == 0 {
		return ""
	}
	return typesByPath(types)[valuePath(segs...)]
}

// lookupDataNeeded reports whether values or counts of this type read the
// looked-up document itself, so that it must be read here as well as loaded.
func (m *Manifest) lookupDataNeeded(ti *TypeInfo, name string) bool {
	for i := range m.Lookups {
		if m.Lookups[i].Name == name && m.Lookups[i].counted() {
			return true
		}
	}
	for _, vn := range ti.Values {
		for i := range m.Values {
			if m.Values[i].Name == vn && valueReadsLookup(&m.Values[i], name) {
				return true
			}
		}
	}
	return false
}

func valueReadsLookup(vi *ValueInfo, name string) bool {
	for _, p := range vi.Parts {
		if p.Lookup == name {
			return true
		}
	}
	if vi.Key != nil && vi.Key.Lookup == name || vi.List != nil && vi.List.Lookup == name {
		return true
	}
	if calcReadsLookup(vi.Calc, name) {
		return true
	}
	for i := range vi.Sides {
		if operandReadsLookup(&vi.Sides[i], name) {
			return true
		}
	}
	return false
}

func operandReadsLookup(o *Operand, name string) bool {
	if o == nil {
		return false
	}
	if o.Part != nil && o.Part.Lookup == name {
		return true
	}
	if operandReadsLookup(o.Default, name) || calcReadsLookup(o.Calc, name) {
		return true
	}
	for i := range o.Get {
		if operandReadsLookup(&o.Get[i].Default, name) {
			return true
		}
	}
	for i := range o.Items {
		if operandReadsLookup(&o.Items[i], name) {
			return true
		}
	}
	return false
}

func calcReadsLookup(steps []CalcStep, name string) bool {
	for _, s := range steps {
		if s.Part != nil && s.Part.Lookup == name {
			return true
		}
		if calcReadsLookup(s.Default, name) || operandReadsLookup(s.Get, name) {
			return true
		}
	}
	return false
}

// afterState is {exists, data} of the document at path once the
// request's writes are done; false when it can't be known.
func (m *Manifest) afterState(path, typ string, op Op) (map[string]any, bool) {
	doc, types, ok := m.afterDoc(path, op)
	if !ok {
		return nil, false
	}
	if doc == nil {
		return map[string]any{"exists": false}, true
	}
	for i := range m.Types {
		if m.Types[i].Name == typ {
			return map[string]any{"exists": true, "data": shapeDoc(doc, types, &m.Types[i])}, true
		}
	}
	return nil, false
}

// part finds the text of a lookup or value part, false when it is missing
// or not a text.
func part(p LookupPart, params map[string]any, op Op, looks lookedUp) (string, bool) {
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
		if op.Token == nil {
			return "", false
		}
		v = op.Token[p.Claim]
	case p.Auth == "token":
		if op.Token == nil {
			return "", false
		}
		v = op.Token
	case p.Field != "" && p.Doc == "resource":
		if op.Old == nil {
			return "", false
		}
		v = op.Old[p.Field]
	case p.Field != "" && p.Doc == "request":
		if op.Next == nil {
			return "", false
		}
		v = op.Next[p.Field]
	case p.Lookup != "":
		doc := looks.docs[p.Lookup]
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
	if typed, ok := typedAt(p, params, op, looks); ok {
		v = typed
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
		if op.Token == nil {
			return nil, false
		}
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
			if vi.Kind == "keys" && len(vi.Parts) == 1 && typeAt(vi.Parts[0], op, looks) != "" {
				continue // a geographical point is a map in JSON, but not in Firestore
			}
			if vi.Calc != nil {
				if n, ok := calculated(vi.Calc, params, op, looks); ok {
					out[name] = cedarInput(n)
				}
				continue
			}
			if vi.Kind == "pickNum" {
				if n, ok := vi.computePick(params, op, looks); ok {
					out[name] = n
				}
				continue
			}
			if vi.Sides != nil {
				if v, ok := vi.compared(params, op, looks); ok {
					out[name] = v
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

func (vi *ValueInfo) compute(params map[string]any, op Op, looks lookedUp) (any, bool) {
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
		if typed, ok := typedAt(vi.Parts[0], params, op, looks); ok {
			return encode(typed)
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
	case "pick", "pickKind", "pickIn", "pickWithin", "pickMatch", "enc":
		return vi.computePick(params, op, looks)
	case "size":
		if len(vi.Parts) != 1 {
			return nil, false
		}
		v, ok := typedAt(vi.Parts[0], params, op, looks)
		if !ok {
			return nil, false
		}
		n, sized := sizeOfValue(v)
		if !sized {
			return nil, false
		}
		return int64(n), true
	case "keys", "keysOf":
		if len(vi.Parts) != 1 {
			return nil, false
		}
		v, found, _ := valueAt(vi.Parts[0], params, op, looks.docs)
		if !found {
			return nil, false
		}
		keys, ok := keysOfValue(v)
		if !ok {
			return nil, false
		}
		return keys, true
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
	out := shapeRecord(noTexts(rewriteSchemaKinds(doc, types, ti.Fields, nil), types, ti.Texts), ti.Fields)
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
		if ft != nil && ft.Kind == "DynMap" {
			continue
		}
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
