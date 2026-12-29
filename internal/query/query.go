// Package query compiles Firestore-style structured queries into SQL over
// the Postgres projection (ADR-0009).
//
// Values are ordered as in Firestore, by type first and then by value:
// null < boolean < number < string < array < object. Strings compare by
// code point (COLLATE "C"), not by locale. Range filters only match values
// of the operand's type, and ordering by a field leaves out documents that
// lack it.
//
// The SQL relies on fb_rank and fb_str, which projection.Store.Migrate
// installs; see SQLFunctions.
package query

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/nulchar"
)

// ErrInvalid is wrapped by every validation error.
var ErrInvalid = errors.New("invalid query")

// Operators a filter may use.
const (
	OpEq               = "=="
	OpNe               = "!="
	OpLt               = "<"
	OpLe               = "<="
	OpGt               = ">"
	OpGe               = ">="
	OpIn               = "in"
	OpNotIn            = "not-in"
	OpArrayContains    = "array-contains"
	OpArrayContainsAny = "array-contains-any"
)

// Limits, as in Firestore where it has one.
const (
	DefaultLimit = 100
	MaxLimit     = 1000
	MaxInValues  = 30
)

// Query is a structured query over one collection, over a collection
// group (every collection whose last path segment is CollectionGroup, at any
// depth, as in Firestore), or over every descendant of Parent when
// AllDescendants is set and Collection and CollectionGroup are empty.
// Filters are ANDed.
type Query struct {
	Collection      string   `json:"collection,omitempty"`
	CollectionGroup string   `json:"collectionGroup,omitempty"`
	Where           []Filter `json:"where,omitempty"`
	OrderBy         []Order  `json:"orderBy,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	// StartAt and StartAfter take a cursor from a previous result.
	StartAt    string `json:"startAt,omitempty"`
	StartAfter string `json:"startAfter,omitempty"`
	// AllDescendants with empty Collection and CollectionGroup is a kindless
	// query: every document below Parent, whatever the collections there
	// are called. Parent is a document path, or empty for the database root.
	AllDescendants bool   `json:"allDescendants,omitempty"`
	Parent         string `json:"parent,omitempty"`
}

// Filter compares a field with a value, or combines filters: a composite
// filter sets exactly one of Or and And, and no field. Field may be
// DocumentID to filter on the document path.
type Filter struct {
	Field string `json:"field,omitempty"`
	Op    string `json:"op,omitempty"`
	Value any    `json:"value,omitempty"`
	// Types names the values that are doubles spelled as strings ("NaN",
	// "Infinity", "-Infinity"): "value", or "value.0" and so on in a list.
	// Without it such a value is a string. Normalize turns them into
	// float64s, which a filter made in Go may hold to begin with.
	Types map[string]string `json:"types,omitempty"`
	Or    []Filter          `json:"or,omitempty"`
	And   []Filter          `json:"and,omitempty"`
}

// MarshalJSON writes a field filter's value even when it is null, and a
// composite filter without field keys.
func (f Filter) MarshalJSON() ([]byte, error) {
	if f.IsComposite() {
		type composite struct {
			Or  []Filter `json:"or,omitempty"`
			And []Filter `json:"and,omitempty"`
		}
		return json.Marshal(composite{f.Or, f.And})
	}
	type field struct {
		Field string `json:"field"`
		Op    string `json:"op"`
		Value any    `json:"value"`

		Types map[string]string `json:"types,omitempty"`
	}
	v, types := spelledValue(f.typedValue())
	return json.Marshal(field{f.Field, f.Op, v, types})
}

// IsComposite reports whether f combines other filters.
func (f Filter) IsComposite() bool { return f.Or != nil || f.And != nil }

// DocumentID is the field name that filters and orders by the document
// path, as Firestore's FieldPath.documentId(). Its values are document
// paths; in a collection query a bare document id is taken as one in that
// collection. Paths order segment by segment, as Firestore resource names
// do: a path that is a prefix of another comes first, so "a" < "a/x" < "a-2".
const DocumentID = "__name__"

// MaxDisjunctions is Firestore's limit on a query's filters in disjunctive
// normal form, where each value of an in or array-contains-any filter
// counts as a disjunction.
const MaxDisjunctions = 30

// Order sorts by a field.
type Order struct {
	Field     string `json:"field"`
	Direction string `json:"direction,omitempty"` // "asc" (default) or "desc"
}

// Desc reports whether the order is descending.
func (o Order) Desc() bool { return o.Direction == "desc" }

var segment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// FieldPath parses a field path in Firestore's syntax: segments joined by
// dots, where a segment that is not an identifier ([A-Za-z_][A-Za-z0-9_-]*)
// is quoted with backticks and a backtick or backslash inside it is escaped
// with a backslash, as in a.`b c`.`d\`e`. Any non-empty field name can be
// written this way.
func FieldPath(f string) ([]string, error) {
	bad := func(why string) ([]string, error) {
		return nil, fmt.Errorf("%w: field %q: %s", ErrInvalid, f, why)
	}
	if f == "" {
		return bad("empty field path")
	}
	var segs []string
	for i := 0; ; {
		var seg string
		if i < len(f) && f[i] == '`' {
			var b strings.Builder
			i++
			for ; i < len(f) && f[i] != '`'; i++ {
				if f[i] == '\\' {
					if i++; i == len(f) {
						break
					}
				}
				b.WriteByte(f[i])
			}
			if i == len(f) {
				return bad("unterminated backtick")
			}
			i++
			seg = b.String()
			if seg == "" {
				return bad("empty segment")
			}
		} else {
			j := strings.IndexByte(f[i:], '.')
			if j < 0 {
				j = len(f) - i
			}
			seg = f[i : i+j]
			i += j
			if !segment.MatchString(seg) {
				return bad("a segment that is not an identifier must be quoted with backticks")
			}
		}
		if strings.ContainsRune(seg, 0) || !utf8.ValidString(seg) {
			return bad("segments must be valid UTF-8 without NUL")
		}
		segs = append(segs, seg)
		if i == len(f) {
			return segs, nil
		}
		if f[i] != '.' {
			return bad("expected a dot after a quoted segment")
		}
		i++
		if i == len(f) {
			return bad("empty segment")
		}
	}
}

// FormatFieldPath renders segments as a field path that FieldPath parses
// back, quoting only the segments that need it. It is the canonical form:
// Normalize rewrites every field to it.
func FormatFieldPath(segs []string) string {
	out := make([]string, len(segs))
	for i, s := range segs {
		if segment.MatchString(s) {
			out[i] = s
			continue
		}
		out[i] = "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(s) + "`"
	}
	return strings.Join(out, ".")
}

// canonicalField parses f and renders it in canonical form.
func canonicalField(f string) (string, error) {
	segs, err := FieldPath(f)
	if err != nil {
		return "", err
	}
	return FormatFieldPath(segs), nil
}

func checkCollection(c string) error {
	segs := strings.Split(strings.Trim(c, "/"), "/")
	if c == "" || len(segs)%2 != 1 || slices.Contains(segs, "") {
		return fmt.Errorf("%w: %q is not a collection path", ErrInvalid, c)
	}
	return nil
}

// Group is the collection group the query reads: CollectionGroup, or the
// last segment of Collection. A kindless query has no group.
func (q Query) Group() string {
	if q.IsKindless() {
		return ""
	}
	if q.CollectionGroup != "" {
		return q.CollectionGroup
	}
	return path.Base(strings.Trim(q.Collection, "/"))
}

// IsGroup reports whether q is a collection group query.
func (q Query) IsGroup() bool { return q.CollectionGroup != "" }

// IsKindless reports whether q reads every descendant of Parent, whatever
// the collections there are called.
func (q Query) IsKindless() bool {
	return q.AllDescendants && q.Collection == "" && q.CollectionGroup == ""
}

// Scope reports whether a document path is in the collection, collection
// group, or descendant range q reads, whatever its data.
func (q Query) Scope(docPath string) bool {
	p := strings.Trim(docPath, "/")
	if q.IsKindless() {
		if p == "" {
			return false
		}
		segs := strings.Split(p, "/")
		if len(segs) < 2 || len(segs)%2 != 0 || slices.Contains(segs, "") {
			return false
		}
		if q.Parent == "" {
			return true
		}
		return strings.HasPrefix(p, q.Parent+"/")
	}
	parent := path.Dir(p)
	if q.IsGroup() {
		return path.Base(parent) == q.CollectionGroup
	}
	return parent == strings.Trim(q.Collection, "/")
}

func isInequality(op string) bool {
	switch op {
	case OpLt, OpLe, OpGt, OpGe, OpNe, OpNotIn:
		return true
	}
	return false
}

// errNUL refuses a NUL character, which no stored document holds and
// Postgres takes in no argument.
var errNUL = fmt.Errorf("%w: a query can't hold a NUL character", ErrInvalid)

func filterNUL(fs []Filter) bool {
	return slices.ContainsFunc(fs, func(f Filter) bool {
		if filterNUL(f.Or) || filterNUL(f.And) {
			return true
		}
		// A NUL is allowed in a document-name bound: recursive deletion
		// uses one to mark the end of a collection. Stored names never
		// hold a NUL, and Compile encodes the bound before it reaches SQL.
		if f.Field == DocumentID {
			return false
		}
		return nulchar.In(f.Value)
	})
}

// Normalize validates q and fills in defaults: the limit, and an ascending
// order for every field with an inequality filter that is not already
// ordered, as Firestore does. It returns a copy.
func (q Query) Normalize() (_ Query, err error) {
	q.Collection = strings.Trim(q.Collection, "/")
	q.Parent = strings.Trim(q.Parent, "/")
	if nulchar.In(q.Collection) || nulchar.In(q.CollectionGroup) || nulchar.In(q.Parent) || filterNUL(q.Where) {
		return q, errNUL
	}
	switch {
	case q.CollectionGroup != "" && q.Collection != "":
		return q, fmt.Errorf("%w: give collection or collectionGroup, not both", ErrInvalid)
	case q.IsKindless():
		if q.Parent != "" {
			if err := checkDocumentPath(q.Parent); err != nil {
				return q, err
			}
		}
	case q.CollectionGroup != "":
		// Any collection id: only declared indexes need an identifier.
		if strings.Contains(q.CollectionGroup, "/") {
			return q, fmt.Errorf("%w: collection group %q is a path, not a collection id", ErrInvalid, q.CollectionGroup)
		}
	case q.AllDescendants:
		return q, fmt.Errorf("%w: a kindless descendants query has an empty collection id", ErrInvalid)
	default:
		if err := checkCollection(q.Collection); err != nil {
			return q, err
		}
	}
	if q.Parent != "" && !q.IsKindless() {
		return q, fmt.Errorf("%w: parent is only for a kindless descendants query", ErrInvalid)
	}
	switch {
	case q.Limit == 0:
		q.Limit = DefaultLimit
	case q.Limit < 0 || q.Limit > MaxLimit:
		return q, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalid, MaxLimit)
	}
	if q.StartAt != "" && q.StartAfter != "" {
		return q, fmt.Errorf("%w: use startAt or startAfter, not both", ErrInvalid)
	}
	if tok := q.StartAt + q.StartAfter; tok != "" {
		if _, err := DecodeCursor(tok); err != nil {
			return q, err
		}
	}
	ordered := map[string]bool{}
	q.OrderBy = slices.Clone(q.OrderBy)
	for i, o := range q.OrderBy {
		if q.OrderBy[i].Field, err = canonicalField(o.Field); err != nil {
			return q, err
		}
		o.Field = q.OrderBy[i].Field
		switch o.Direction {
		case "", "asc":
			q.OrderBy[i].Direction = "asc"
		case "desc":
		default:
			return q, fmt.Errorf("%w: direction %q", ErrInvalid, o.Direction)
		}
		if ordered[o.Field] {
			return q, fmt.Errorf("%w: field %q ordered twice", ErrInvalid, o.Field)
		}
		ordered[o.Field] = true
	}
	n := normalizer{q: &q, ordered: ordered}
	if q.Where, err = n.filters(q.Where); err != nil {
		return q, err
	}
	if n.notIn && n.disjunctive {
		return q, fmt.Errorf("%w: not-in cannot be combined with or, in or array-contains-any", ErrInvalid)
	}
	dnf, err := disjuncts(q.Where)
	if err != nil {
		return q, err
	}
	for _, conj := range dnf {
		arrayOps := 0
		for _, f := range conj {
			if f.Op == OpArrayContains || f.Op == OpArrayContainsAny {
				arrayOps++
			}
		}
		if arrayOps > 1 {
			return q, fmt.Errorf("%w: at most one array-contains or array-contains-any filter in each disjunction", ErrInvalid)
		}
	}
	// Inequality fields are ordered after the explicit orders, as in
	// Firestore. The document path always breaks ties, so an inequality on
	// it needs no order of its own.
	for _, f := range n.inequalities {
		if !ordered[f] {
			q.OrderBy = append(q.OrderBy, Order{Field: f, Direction: "asc"})
			ordered[f] = true
		}
	}
	// As in Firestore, nothing follows an order by DocumentID, so a field
	// with an inequality filter must be ordered before it explicitly.
	for i, o := range q.OrderBy {
		if o.Field == DocumentID && i != len(q.OrderBy)-1 {
			return q, fmt.Errorf("%w: an order by %s must be the last order; order inequality fields before it", ErrInvalid, DocumentID)
		}
	}
	return q, nil
}

type normalizer struct {
	q            *Query
	ordered      map[string]bool
	inequalities []string
	notIn        bool
	disjunctive  bool // an or, in or array-contains-any filter
}

// filters validates and canonicalizes a list of filters, recursively.
func (n *normalizer) filters(fs []Filter) ([]Filter, error) {
	if fs == nil {
		return nil, nil
	}
	out := make([]Filter, len(fs))
	for i, f := range fs {
		var err error
		if out[i], err = n.filter(f); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (n *normalizer) filter(f Filter) (Filter, error) {
	if f.IsComposite() {
		if f.Field != "" || f.Op != "" || f.Value != nil || f.Types != nil || (f.Or != nil && f.And != nil) {
			return f, fmt.Errorf("%w: a composite filter has either or or and, and no field, op or value", ErrInvalid)
		}
		subs := f.Or
		if subs == nil {
			subs = f.And
		}
		if len(subs) == 0 {
			return f, fmt.Errorf("%w: an empty composite filter", ErrInvalid)
		}
		if len(f.Or) > 1 {
			n.disjunctive = true
		}
		out, err := n.filters(subs)
		if err != nil {
			return f, err
		}
		if f.Or != nil {
			return Filter{Or: out}, nil
		}
		return Filter{And: out}, nil
	}
	var err error
	if f.Field, err = canonicalField(f.Field); err != nil {
		return f, err
	}
	f.Value, f.Types = f.typedValue(), nil
	switch f.Op {
	case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe, OpArrayContains:
	case OpIn, OpNotIn, OpArrayContainsAny:
		vs, ok := f.Value.([]any)
		if !ok || len(vs) == 0 || len(vs) > MaxInValues {
			return f, fmt.Errorf("%w: %s on %q needs a list of 1 to %d values", ErrInvalid, f.Op, f.Field, MaxInValues)
		}
		if f.Op == OpNotIn {
			n.notIn = true
		} else {
			n.disjunctive = true
		}
	default:
		return f, fmt.Errorf("%w: operator %q", ErrInvalid, f.Op)
	}
	if f.Field == DocumentID {
		if f, err = n.documentIDFilter(f); err != nil {
			return f, err
		}
	}
	if isInequality(f.Op) && f.Field != DocumentID && !slices.Contains(n.inequalities, f.Field) {
		n.inequalities = append(n.inequalities, f.Field)
	}
	return f, nil
}

// documentIDFilter checks a filter on DocumentID and turns its values into
// document paths.
func (n *normalizer) documentIDFilter(f Filter) (Filter, error) {
	if f.Op == OpArrayContains || f.Op == OpArrayContainsAny {
		return f, fmt.Errorf("%w: %s cannot filter on %s", ErrInvalid, f.Op, DocumentID)
	}
	toPath := func(v any) (string, error) {
		s, ok := v.(string)
		s = strings.Trim(s, "/")
		if !ok || s == "" {
			return "", fmt.Errorf("%w: %s filters take document paths or ids, not %v", ErrInvalid, DocumentID, v)
		}
		if !strings.Contains(s, "/") {
			if n.q.IsGroup() || n.q.IsKindless() {
				return "", fmt.Errorf("%w: a collection group query filters %s by a full document path, not the id %q", ErrInvalid, DocumentID, s)
			}
			s = n.q.Collection + "/" + s
		}
		if err := checkDocumentPath(s); err != nil {
			return "", err
		}
		return s, nil
	}
	if vs, ok := f.Value.([]any); ok && (f.Op == OpIn || f.Op == OpNotIn) {
		out := make([]any, len(vs))
		for i, v := range vs {
			p, err := toPath(v)
			if err != nil {
				return f, err
			}
			out[i] = p
		}
		f.Value = out
		return f, nil
	}
	p, err := toPath(f.Value)
	f.Value = p
	return f, err
}

// disjuncts expands ANDed filters into disjunctive normal form: a list of
// conjunctions of field filters, ORed. It fails once the form, counting
// each in and array-contains-any value as a disjunction, would pass
// MaxDisjunctions.
func disjuncts(fs []Filter) ([][]Filter, error) {
	out := [][]Filter{nil}
	for _, f := range fs {
		var alts [][]Filter
		switch {
		case f.Or != nil:
			for _, sub := range f.Or {
				d, err := disjuncts([]Filter{sub})
				if err != nil {
					return nil, err
				}
				alts = append(alts, d...)
			}
		case f.And != nil:
			d, err := disjuncts(f.And)
			if err != nil {
				return nil, err
			}
			alts = d
		default:
			alts = [][]Filter{{f}}
		}
		if len(out)*len(alts) > MaxDisjunctions {
			return nil, errTooManyDisjunctions
		}
		next := make([][]Filter, 0, len(out)*len(alts))
		for _, a := range out {
			for _, b := range alts {
				next = append(next, append(slices.Clip(a), b...))
			}
		}
		out = next
	}
	count := 0
	for _, conj := range out {
		c := 1
		for _, f := range conj {
			if f.Op == OpIn || f.Op == OpArrayContainsAny {
				c *= len(asList(f.Value))
			}
		}
		if count += c; count > MaxDisjunctions {
			return nil, errTooManyDisjunctions
		}
	}
	return out, nil
}

var errTooManyDisjunctions = fmt.Errorf("%w: the filters make more than %d disjunctions in disjunctive normal form", ErrInvalid, MaxDisjunctions)

// Disjuncts returns a normalized query's filters in disjunctive normal form.
func (q Query) Disjuncts() [][]Filter {
	d, _ := disjuncts(q.Where)
	return d
}

// FieldOrders are the orders by document fields, leaving out an order by
// DocumentID. Cursors carry one value for each.
func (q Query) FieldOrders() []Order {
	if n := len(q.OrderBy); n > 0 && q.OrderBy[n-1].Field == DocumentID {
		return q.OrderBy[:n-1]
	}
	return q.OrderBy
}

// PathDesc reports whether the document path, the last key of the order,
// sorts descending: as an order by DocumentID says, else as the last order.
func (q Query) PathDesc() bool {
	n := len(q.OrderBy)
	return n > 0 && q.OrderBy[n-1].Desc()
}

// Cursor is a position in a query's order: the order fields' values of a
// document and its path.
type Cursor struct {
	Values []json.RawMessage `json:"v"`
	Path   string            `json:"p"`
	// Doubles are the positions of the values that are doubles spelled as
	// strings: NaN and the infinities.
	Doubles []int `json:"d,omitempty"`
}

// Add appends the next order field's value, given as JSON holds it, from a
// document with the given type map.
func (c *Cursor) Add(field string, raw json.RawMessage, types map[string]string) {
	if types[typeKey(field)] == typeDouble && len(raw) > 0 && raw[0] == '"' {
		c.Doubles = append(c.Doubles, len(c.Values))
	}
	c.Values = append(c.Values, raw)
}

// Encode renders a cursor as an opaque token.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor parses a token from Encode.
func DecodeCursor(s string) (Cursor, error) {
	var c Cursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.Path == "" {
		return c, fmt.Errorf("%w: bad cursor", ErrInvalid)
	}
	// A NUL is allowed in the cursor path, as in a document-name bound.
	// Field values still cannot hold one: no stored document does.
	for _, raw := range c.Values {
		var v any
		if json.Unmarshal(raw, &v) == nil && nulchar.In(v) {
			return c, errNUL
		}
	}
	return c, nil
}

func checkDocumentPath(p string) error {
	segs := strings.Split(p, "/")
	if p == "" || len(segs)%2 != 0 || slices.Contains(segs, "") {
		return fmt.Errorf("%w: %q is not a document path", ErrInvalid, p)
	}
	return nil
}
