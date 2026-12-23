package query

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SQLFunctions are the helpers compiled queries call. They are IMMUTABLE so
// that expression indexes can use them, so a change to one that changes its
// results needs a new name: indexes hold the old results.
//
// A value orders by three keys: fb_rank, fb_key and fb_val. The last two are
// cut to a bounded size, because a btree entry over about 2700 bytes fails
// the write, which would stop the projection. See OrderPrefix.
const SQLFunctions = `
CREATE OR REPLACE FUNCTION fb_rank(v jsonb) RETURNS int
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE jsonb_typeof(v)
    WHEN 'null' THEN 0 WHEN 'boolean' THEN 1 WHEN 'number' THEN 2
    WHEN 'string' THEN 3 WHEN 'array' THEN 4 WHEN 'object' THEN 5 END
$$;
CREATE OR REPLACE FUNCTION fb_str(v jsonb) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN jsonb_typeof(v) = 'string' THEN v #>> '{}' ELSE '' END
$$;
CREATE OR REPLACE FUNCTION fb_key(v jsonb) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN jsonb_typeof(v) = 'string' THEN left(v #>> '{}', 256) ELSE '' END
$$;
CREATE OR REPLACE FUNCTION fb_val(v jsonb) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE jsonb_typeof(v)
    WHEN 'string' THEN 'null'::jsonb
    WHEN 'array' THEN CASE WHEN octet_length(v::text) <= 128 THEN v ELSE '[]'::jsonb END
    WHEN 'object' THEN CASE WHEN octet_length(v::text) <= 128 THEN v ELSE '{}'::jsonb END
    ELSE v END
$$;
CREATE OR REPLACE FUNCTION fb_group(c text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT substring(c from '[^/]*$')
$$;`

// orderPrefixLen is how many characters of a string fb_key keeps.
const orderPrefixLen = 256

// OrderPrefix is the part of a string that orders it: its first 256
// characters. Strings alike that far order by document path. Firestore does
// the same past 1500 bytes. Filters always compare whole strings.
func OrderPrefix(s string) string {
	if len(s) <= orderPrefixLen {
		return s
	}
	n := 0
	for i := range s {
		if n == orderPrefixLen {
			return s[:i]
		}
		n++
	}
	return s
}

// GroupColumn is the stored generated column on a generation table that holds
// the collection group (the last segment of the collection path). Composite
// indexes are partial on it, so a write only maintains the indexes of its
// own collection group.
const GroupColumn = "collection_group"

// GroupColumnDDL defines GroupColumn. fb_group must exist first.
const GroupColumnDDL = GroupColumn + " text GENERATED ALWAYS AS (fb_group(collection)) STORED"

// groupLiteral is the SQL literal for a collection group, or "" if the group
// is not an identifier. Declared indexes only exist for identifier groups, so
// queries on any other group never need the partial index predicate.
func groupLiteral(g string) string {
	if !segment.MatchString(g) {
		return ""
	}
	return "'" + g + "'"
}

// Pred is a condition on a document, compiled into SQL. Filters from the
// client and filters derived from the rules are both Preds.
type Pred interface {
	sql(b *builder) (string, error)
}

// FilterPred is the predicate of a normalized filter, composite or not.
func FilterPred(f Filter) Pred {
	switch {
	case f.Or != nil:
		return Or(filterPreds(f.Or)...)
	case f.And != nil:
		return And(filterPreds(f.And)...)
	}
	return Cmp(f.Field, f.Op, f.Value)
}

func filterPreds(fs []Filter) []Pred {
	out := make([]Pred, len(fs))
	for i, f := range fs {
		out[i] = FilterPred(f)
	}
	return out
}

// Cmp compares a field with a value using one of the filter operators.
// The field DocumentID compares the document path with document paths.
func Cmp(field, op string, value any) Pred { return cmp{field, op, value} }

// And holds when every p holds. And() is true.
func And(p ...Pred) Pred { return junction{"AND", p} }

// Or holds when any p holds. Or() is false.
func Or(p ...Pred) Pred { return junction{"OR", p} }

// Not negates p. A missing field is neither equal nor unequal to a value in
// Firestore, but Not follows SQL truth: NOT of an unknown comparison is
// treated as false, so Not(Cmp(f, "==", v)) excludes documents without f.
func Not(p Pred) Pred { return not{p} }

// Has holds when the field is present (even if null).
func Has(field string) Pred { return has{field} }

// Under holds for documents in top-level collection top or in any
// collection beneath it.
func Under(top string) Pred { return under(top) }

type under string

func (u under) sql(b *builder) (string, error) {
	return fmt.Sprintf("(collection = %s OR starts_with(collection, %s))", b.arg(string(u)), b.arg(string(u)+"/")), nil
}

// Const is a predicate that always or never holds.
func Const(b bool) Pred { return constant(b) }

type cmp struct {
	field, op string
	value     any
}

type junction struct {
	op    string
	preds []Pred
}

type not struct{ p Pred }

type has struct{ field string }

type constant bool

type builder struct {
	args []any
}

func (b *builder) arg(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf("$%d", len(b.args))
}

func (b *builder) jsonArg(v any) (string, error) {
	j, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("%w: value %v: %w", ErrInvalid, v, err)
	}
	return b.arg(string(j)) + "::jsonb", nil
}

// fieldExpr is the field's JSON value, or SQL NULL when it is missing. The
// path is a literal so that expression indexes match it.
func fieldExpr(field string) (string, error) {
	segs, err := FieldPath(field)
	if err != nil {
		return "", err
	}
	return "(data #> " + pathLiteral(segs) + ")", nil
}

// pathLiteral renders segments as a text[] literal. Identifier segments are
// written bare, as '{a,b}', which is what the expression indexes created
// before quoted paths hold. Any other segment is double-quoted in the array
// and the literal is an escape string (E'...'), so it reads the same
// whatever standard_conforming_strings is. NULL is quoted too: bare, the
// array parser takes it for a null element.
func pathLiteral(segs []string) string {
	plain := true
	elems := make([]string, len(segs))
	for i, s := range segs {
		if segment.MatchString(s) && !strings.EqualFold(s, "null") {
			elems[i] = s
			continue
		}
		plain = false
		elems[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	arr := "{" + strings.Join(elems, ",") + "}"
	if plain {
		return "'" + arr + "'"
	}
	return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(arr) + "'"
}

// rank is fb_rank for a Go value decoded from JSON.
func rank(v any) (int, error) {
	j, err := json.Marshal(v)
	if err != nil || len(j) == 0 {
		return 0, fmt.Errorf("%w: value %v", ErrInvalid, v)
	}
	switch j[0] {
	case 'n':
		return 0, nil
	case 't', 'f':
		return 1, nil
	case '"':
		return 3, nil
	case '[':
		return 4, nil
	case '{':
		return 5, nil
	}
	return 2, nil
}

// nested builds {"a":{"b":v}} for containment.
func nested(field string, v any) map[string]any {
	segs, _ := FieldPath(field) // checked by fieldExpr first
	out := v
	for i := len(segs) - 1; i >= 0; i-- {
		out = map[string]any{segs[i]: out}
	}
	return out.(map[string]any)
}

func jsonList(v any) ([]string, error) {
	vs, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: expected a list", ErrInvalid)
	}
	out := make([]string, len(vs))
	for i, x := range vs {
		j, err := json.Marshal(x)
		if err != nil {
			return nil, fmt.Errorf("%w: value %v", ErrInvalid, x)
		}
		out[i] = string(j)
	}
	return out, nil
}

func (c cmp) sql(b *builder) (string, error) {
	if c.field == DocumentID {
		return c.pathSQL(b)
	}
	x, err := fieldExpr(c.field)
	if err != nil {
		return "", err
	}
	present := fmt.Sprintf("(%[1]s IS NOT NULL AND jsonb_typeof(%[1]s) <> 'null')", x)
	switch c.op {
	case OpEq:
		// Containment lets a GIN index on data narrow the scan; the
		// equality makes it exact (containment would accept supersets).
		k, err := b.jsonArg(nested(c.field, c.value))
		if err != nil {
			return "", err
		}
		v, err := b.jsonArg(c.value)
		if err != nil {
			return "", err
		}
		r, err := rank(c.value)
		if err != nil {
			return "", err
		}
		str, _ := c.value.(string)
		// The three order keys are implied by the equality; stating them
		// lets a composite index (IndexDDL) use this field as a prefix.
		return fmt.Sprintf(`(data @> %[1]s AND %[2]s = %[3]s AND fb_rank(%[2]s) = %[4]d AND fb_key(%[2]s) COLLATE "C" = %[5]s::text COLLATE "C" AND fb_val(%[2]s) = fb_val(%[3]s))`,
			k, x, v, r, b.arg(OrderPrefix(str))), nil
	case OpNe:
		v, err := b.jsonArg(c.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(%s AND %s <> %s)", present, x, v), nil
	case OpLt, OpLe, OpGt, OpGe:
		r, err := rank(c.value)
		if err != nil {
			return "", err
		}
		if r > 3 {
			return "", fmt.Errorf("%w: %s on %q needs a null, boolean, number or string", ErrInvalid, c.op, c.field)
		}
		op := map[string]string{OpLt: "<", OpLe: "<=", OpGt: ">", OpGe: ">="}[c.op]
		if s, ok := c.value.(string); ok {
			// The cut key narrows an index scan; the whole string decides.
			return fmt.Sprintf(`(fb_rank(%[1]s) = 3 AND fb_key(%[1]s) COLLATE "C" %[2]s= %[3]s::text COLLATE "C" AND fb_str(%[1]s) COLLATE "C" %[4]s %[5]s::text COLLATE "C")`,
				x, op[:1], b.arg(OrderPrefix(s)), op, b.arg(s)), nil
		}
		v, err := b.jsonArg(c.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(fb_rank(%[1]s) = %[2]d AND fb_val(%[1]s) %[3]s %[4]s)", x, r, op, v), nil
	case OpIn, OpNotIn:
		vs, err := jsonList(c.value)
		if err != nil {
			return "", err
		}
		in := fmt.Sprintf("%s = ANY(%s::text[]::jsonb[])", x, b.arg(vs))
		if c.op == OpIn {
			return "(" + in + ")", nil
		}
		return fmt.Sprintf("(%s AND NOT (%s))", present, in), nil
	case OpArrayContains:
		k, err := b.jsonArg(nested(c.field, []any{c.value}))
		if err != nil {
			return "", err
		}
		v, err := b.jsonArg(c.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`(data @> %[1]s AND CASE WHEN jsonb_typeof(%[2]s) = 'array'
			THEN EXISTS (SELECT 1 FROM jsonb_array_elements(%[2]s) e WHERE e = %[3]s) ELSE false END)`, k, x, v), nil
	case OpArrayContainsAny:
		vs, err := jsonList(c.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`(CASE WHEN jsonb_typeof(%[1]s) = 'array'
			THEN EXISTS (SELECT 1 FROM jsonb_array_elements(%[1]s) e WHERE e = ANY(%[2]s::text[]::jsonb[])) ELSE false END)`, x, b.arg(vs)), nil
	}
	return "", fmt.Errorf("%w: operator %q", ErrInvalid, c.op)
}

// pathSQL compares the document path, in the order of the path tie-break key.
func (c cmp) pathSQL(b *builder) (string, error) {
	switch c.op {
	case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
		s, ok := c.value.(string)
		if !ok {
			return "", fmt.Errorf("%w: %s compares with a document path", ErrInvalid, DocumentID)
		}
		op := map[string]string{OpEq: "=", OpNe: "<>", OpLt: "<", OpLe: "<=", OpGt: ">", OpGe: ">="}[c.op]
		return fmt.Sprintf(`(path COLLATE "C" %s %s::text COLLATE "C")`, op, b.arg(s)), nil
	case OpIn, OpNotIn:
		var ps []string
		for _, v := range asList(c.value) {
			s, ok := v.(string)
			if !ok {
				return "", fmt.Errorf("%w: %s compares with document paths", ErrInvalid, DocumentID)
			}
			ps = append(ps, s)
		}
		in := fmt.Sprintf("path = ANY(%s::text[])", b.arg(ps))
		if c.op == OpNotIn {
			return "(NOT " + in + ")", nil
		}
		return "(" + in + ")", nil
	}
	return "", fmt.Errorf("%w: %s cannot filter on %s", ErrInvalid, c.op, DocumentID)
}

func (j junction) sql(b *builder) (string, error) {
	if len(j.preds) == 0 {
		return map[string]string{"AND": "true", "OR": "false"}[j.op], nil
	}
	parts := make([]string, len(j.preds))
	for i, p := range j.preds {
		s, err := p.sql(b)
		if err != nil {
			return "", err
		}
		parts[i] = s
	}
	return "(" + strings.Join(parts, " "+j.op+" ") + ")", nil
}

func (n not) sql(b *builder) (string, error) {
	s, err := n.p.sql(b)
	if err != nil {
		return "", err
	}
	return "(NOT coalesce(" + s + ", false))", nil
}

func (h has) sql(*builder) (string, error) {
	x, err := fieldExpr(h.field)
	if err != nil {
		return "", err
	}
	return "(" + x + " IS NOT NULL)", nil
}

func (c constant) sql(*builder) (string, error) {
	if c {
		return "true", nil
	}
	return "false", nil
}

// Compiled is a query ready to run. Rows have columns path, data, seq,
// create_time, update_time, types, then one JSON value per order field (OrderBy: the
// query's FieldOrders), which make up the next cursor with the path.
type Compiled struct {
	SQL     string
	Args    []any
	OrderBy []Order
}

// Compile turns a normalized query into SQL over table (a projection
// generation or the documents view). extra, if not nil, is ANDed in; the
// rules-as-filters translation uses it.
func Compile(q Query, table string, extra Pred) (Compiled, error) {
	q, err := q.Normalize()
	if err != nil {
		return Compiled{}, err
	}
	p, err := compileParts(q, extra)
	if err != nil {
		return Compiled{}, err
	}
	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT %d",
		strings.Join(p.cols, ", "), table, strings.Join(p.where, "\n  AND "), strings.Join(p.order, ", "), q.Limit)
	return Compiled{SQL: sql, Args: p.b.args, OrderBy: p.fields}, nil
}

// parts is a compiled query before it is put together.
type parts struct {
	b      *builder
	where  []string // ANDed
	cols   []string // path, data, seq, then one per field order
	order  []string // ORDER BY keys
	fields []Order
}

// compileParts compiles a normalized query's conditions and order.
func compileParts(q Query, extra Pred) (parts, error) {
	b := &builder{}
	where := []string{"NOT deleted"}
	if !q.IsGroup() {
		where = append(where, "collection = "+b.arg(q.Collection))
	}
	// The group is inlined, not bound, so that Postgres can prove the
	// predicate of the partial composite index (IndexDDL) at plan time.
	// A group that is not an identifier can have no declared index and needs
	// no literal; a collection group query then binds it.
	if lit := groupLiteral(q.Group()); lit != "" {
		where = append(where, GroupColumn+" = "+lit)
	} else if q.IsGroup() {
		where = append(where, GroupColumn+" = "+b.arg(q.CollectionGroup))
	}
	preds := make([]Pred, 0, len(q.Where)+1)
	for _, f := range q.Where {
		preds = append(preds, FilterPred(f))
	}
	if extra != nil {
		preds = append(preds, extra)
	}
	for _, p := range preds {
		s, err := p.sql(b)
		if err != nil {
			return parts{}, err
		}
		where = append(where, s)
	}

	type key struct {
		expr string
		desc bool
	}
	var keys []key
	cols := []string{"path", "data", "seq", "create_time", "update_time", "types"}
	fields := q.FieldOrders()
	for _, o := range fields {
		x, _ := fieldExpr(o.Field)
		where = append(where, x+" IS NOT NULL") // ordering leaves out missing fields
		cols = append(cols, x)
		keys = append(keys,
			key{"fb_rank(" + x + ")", o.Desc()},
			key{"fb_key(" + x + `) COLLATE "C"`, o.Desc()},
			key{"fb_val(" + x + ")", o.Desc()})
	}
	keys = append(keys, key{`path COLLATE "C"`, q.PathDesc()})

	if tok := q.StartAt + q.StartAfter; tok != "" {
		c, err := DecodeCursor(tok)
		if err != nil {
			return parts{}, err
		}
		if len(c.Values) != len(fields) {
			return parts{}, fmt.Errorf("%w: cursor does not match the query's order", ErrInvalid)
		}
		var vals []string
		for _, raw := range c.Values {
			v := b.arg(string(raw)) + "::jsonb"
			vals = append(vals, "fb_rank("+v+")", "fb_key("+v+`) COLLATE "C"`, "fb_val("+v+")")
		}
		vals = append(vals, b.arg(c.Path)+`::text COLLATE "C"`)
		var ors []string
		for i := range keys {
			var ands []string
			for j := range i {
				ands = append(ands, keys[j].expr+" = "+vals[j])
			}
			op := ">"
			if keys[i].desc {
				op = "<"
			}
			if i == len(keys)-1 && q.StartAt != "" {
				op += "="
			}
			ands = append(ands, keys[i].expr+" "+op+" "+vals[i])
			ors = append(ors, "("+strings.Join(ands, " AND ")+")")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}

	order := make([]string, len(keys))
	for i, k := range keys {
		order[i] = k.expr
		if k.desc {
			order[i] += " DESC"
		}
	}
	return parts{b: b, where: where, cols: cols, order: order, fields: fields}, nil
}
