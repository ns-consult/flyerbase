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

// Query is a structured query over one collection, or over a collection
// group: every collection whose last path segment is CollectionGroup, at any
// depth, as in Firestore. Exactly one of the two is set. Filters are ANDed.
type Query struct {
	Collection      string   `json:"collection,omitempty"`
	CollectionGroup string   `json:"collectionGroup,omitempty"`
	Where           []Filter `json:"where,omitempty"`
	OrderBy         []Order  `json:"orderBy,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	// StartAt and StartAfter take a cursor from a previous result.
	StartAt    string `json:"startAt,omitempty"`
	StartAfter string `json:"startAfter,omitempty"`
}

// Filter compares a field with a value.
type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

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
// last segment of Collection.
func (q Query) Group() string {
	if q.CollectionGroup != "" {
		return q.CollectionGroup
	}
	return path.Base(strings.Trim(q.Collection, "/"))
}

// IsGroup reports whether q is a collection group query.
func (q Query) IsGroup() bool { return q.CollectionGroup != "" }

// Scope reports whether a document path is in the collection or collection
// group q reads, whatever its data.
func (q Query) Scope(docPath string) bool {
	parent := path.Dir(strings.Trim(docPath, "/"))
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

// Normalize validates q and fills in defaults: the limit, and an ascending
// order for every field with an inequality filter that is not already
// ordered, as Firestore does. It returns a copy.
func (q Query) Normalize() (_ Query, err error) {
	q.Collection = strings.Trim(q.Collection, "/")
	switch {
	case q.CollectionGroup != "" && q.Collection != "":
		return q, fmt.Errorf("%w: give collection or collectionGroup, not both", ErrInvalid)
	case q.CollectionGroup != "":
		if !segment.MatchString(q.CollectionGroup) {
			return q, fmt.Errorf("%w: collection group %q must match %s", ErrInvalid, q.CollectionGroup, segment)
		}
	default:
		if err := checkCollection(q.Collection); err != nil {
			return q, err
		}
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
	arrayOps := 0
	q.Where = slices.Clone(q.Where)
	for i, f := range q.Where {
		if q.Where[i].Field, err = canonicalField(f.Field); err != nil {
			return q, err
		}
		f.Field = q.Where[i].Field
		switch f.Op {
		case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe, OpArrayContains:
		case OpIn, OpNotIn, OpArrayContainsAny:
			vs, ok := f.Value.([]any)
			if !ok || len(vs) == 0 || len(vs) > MaxInValues {
				return q, fmt.Errorf("%w: %s on %q needs a list of 1 to %d values", ErrInvalid, f.Op, f.Field, MaxInValues)
			}
		default:
			return q, fmt.Errorf("%w: operator %q", ErrInvalid, f.Op)
		}
		if f.Op == OpArrayContains || f.Op == OpArrayContainsAny {
			arrayOps++
		}
		if isInequality(f.Op) && !ordered[f.Field] {
			q.OrderBy = append(q.OrderBy, Order{Field: f.Field, Direction: "asc"})
			ordered[f.Field] = true
		}
	}
	if arrayOps > 1 {
		return q, fmt.Errorf("%w: at most one array-contains or array-contains-any filter", ErrInvalid)
	}
	return q, nil
}

// Cursor is a position in a query's order: the order fields' values of a
// document and its path.
type Cursor struct {
	Values []json.RawMessage `json:"v"`
	Path   string            `json:"p"`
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
	return c, nil
}
