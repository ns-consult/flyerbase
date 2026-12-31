package query

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// SQLFunctions are the helpers compiled queries call. They are IMMUTABLE so
// that expression indexes can use them, so a change to one that changes its
// results needs a new name: indexes hold the old results.
//
// A value orders by three keys: fb_rank, fb_key and fb_val, each of the value
// and its type in the document's type map (ADR-0016). The last two are cut to
// a bounded size, because a btree entry over about 2700 bytes fails the write,
// which would stop the projection. See OrderPrefix.
//
// NaN and the infinities are strings typed double. They rank as numbers, and
// fb_val holds JSON values for them that jsonb orders around the numbers:
// null (NaN) < "" (-Infinity) < every number < true (Infinity).
//
// The one-argument functions are for indexes made before the types counted,
// and for a server of that version during an upgrade. No function calls
// another: Postgres maintains an index with a search_path that would not
// find it.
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
CREATE OR REPLACE FUNCTION fb_rank(v jsonb, t text) RETURNS int
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE jsonb_typeof(v)
    WHEN 'null' THEN 0 WHEN 'boolean' THEN 1 WHEN 'number' THEN 2
    WHEN 'string' THEN CASE WHEN t = 'double' THEN 2 ELSE 3 END
    WHEN 'array' THEN 4 WHEN 'object' THEN 5 END
$$;
CREATE OR REPLACE FUNCTION fb_key(v jsonb, t text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN jsonb_typeof(v) = 'string' AND t IS DISTINCT FROM 'double' THEN left(v #>> '{}', 256) ELSE '' END
$$;
CREATE OR REPLACE FUNCTION fb_val(v jsonb, t text) RETURNS jsonb
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE jsonb_typeof(v)
    WHEN 'string' THEN CASE WHEN t = 'double' THEN
        CASE v #>> '{}' WHEN 'NaN' THEN 'null'::jsonb WHEN '-Infinity' THEN '""'::jsonb ELSE 'true'::jsonb END
      ELSE 'null'::jsonb END
    WHEN 'array' THEN CASE WHEN octet_length(v::text) <= 128 THEN v ELSE '[]'::jsonb END
    WHEN 'object' THEN CASE WHEN octet_length(v::text) <= 128 THEN v ELSE '{}'::jsonb END
    ELSE v END
$$;
CREATE OR REPLACE FUNCTION fb_group(c text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT substring(c from '[^/]*$')
$$;
CREATE OR REPLACE FUNCTION fb_path(p text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN strpos(p, '/__id') = 0
    THEN replace(replace(replace(p, E'\x02', E'\x02\x02'), E'\x01', E'\x02\x01'), '/', E'\x01')
    ELSE (SELECT string_agg(CASE WHEN n BETWEEN -9223372036854775808 AND 9223372036854775807
        THEN E'\x01' || lpad((n + 9223372036854775808)::text, 20, '0')
        ELSE replace(replace(s, E'\x02', E'\x02\x02'), E'\x01', E'\x02\x01') END, E'\x01' ORDER BY i)
      FROM (SELECT i, s, substring(s from '^__id(0|-?[1-9][0-9]{0,18})__$')::numeric AS n
        FROM unnest(string_to_array(p, '/')) WITH ORDINALITY AS u(s, i)) t) END
$$;`

// pathKeySQL is what orders the paths of a query over more than one collection.
// The paths themselves order one collection.
const pathKeySQL = `fb_path(path) COLLATE "C"`

// PathPrefixSQL is pathKeySQL cut as OrderPrefix cuts a string, for the
// automatic indexes, which have to hold any path that there is.
const PathPrefixSQL = `left(fb_path(path), 256) COLLATE "C"`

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

// FilterPred is the predicate of a normalized filter, composite or not. It
// leaves out a list's nulls here and not in Cmp, which the rules use too: in
// a rule, null in a list equals null.
func FilterPred(f Filter) Pred {
	switch {
	case f.Or != nil:
		return Or(filterPreds(f.Or)...)
	case f.And != nil:
		return And(filterPreds(f.And)...)
	}
	return Cmp(f.Field, f.Op, f.comparedValue())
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

// Number holds when the field is a number.
func Number(field string) Pred { return number{field, false} }

// Int holds when the field is a whole number that isn't saved as a double.
func Int(field string) Pred { return number{field, true} }

// Type holds when the field has a value of this type: "string", "number", "bool",
// "list" or "map".
func Type(field, name string) (Pred, error) {
	rank, ok := map[string]int{"bool": 1, "number": 2, "string": 3, "list": 4, "map": 5}[name]
	if !ok {
		return nil, fmt.Errorf("%w: there is no type %q", ErrInvalid, name)
	}
	return ofType{field, rank}, nil
}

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

type number struct {
	field string
	whole bool
}

type ofType struct {
	field string
	rank  int
}

func (t ofType) sql(*builder) (string, error) {
	f, err := fieldKeys(t.field)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("(%s = %d)", f.rank, t.rank), nil
}

type constant bool

type builder struct {
	q    Query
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

// keys are a value's three order keys in SQL.
type keys struct{ rank, key, val string }

func orderKeys(v, typ string) keys {
	args := "(" + v + ", " + typ + ")"
	return keys{"fb_rank" + args, "fb_key" + args + ` COLLATE "C"`, "fb_val" + args}
}

// fieldKeys are a field's order keys. Like fieldExpr they hold only literals,
// so that expression indexes match them.
func fieldKeys(field string) (keys, error) {
	x, err := fieldExpr(field)
	if err != nil {
		return keys{}, err
	}
	return orderKeys(x, "(types ->> "+textLiteral(typeKey(field))+")"), nil
}

// textLiteral is s as a SQL literal that reads the same whatever
// standard_conforming_strings is.
func textLiteral(s string) string {
	if strings.ContainsAny(s, `\'`) {
		return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
	}
	return "'" + s + "'"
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

// rank is fb_rank for a Go value decoded from JSON, or a NaN or infinity.
func rank(v any) (int, error) {
	if _, ok := special(v); ok {
		return 2, nil
	}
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

// valueSQL is a filter's value in SQL: as JSON, and its order keys.
func (b *builder) valueSQL(v any) (j string, k keys, err error) {
	v, t := spelled(v)
	if j, err = b.jsonArg(v); err != nil {
		return "", keys{}, err
	}
	typ := "NULL"
	if t != "" {
		typ = textLiteral(t)
	}
	return j, orderKeys(j, typ), nil
}

// typeMatters reports whether a value equal to v as JSON can be another one:
// the string "NaN" and the double NaN.
func typeMatters(v any) bool {
	v, _ = spelled(v)
	_, ok := ParseDouble(v)
	return ok
}

// equalSQL compares a field, whose JSON value is x and keys are f, with v.
func equalSQL(b *builder, x string, f keys, v any) (string, error) {
	j, k, err := b.valueSQL(v)
	if err != nil {
		return "", err
	}
	if !typeMatters(v) {
		return x + " = " + j, nil
	}
	return fmt.Sprintf("(%s = %s AND %s = %s)", x, j, f.rank, k.rank), nil
}

// inSQL reports whether a field equals one of vs.
func inSQL(b *builder, x string, f keys, vs []any) (string, error) {
	var plain []any
	var ors []string
	for _, v := range withoutNaN(vs) {
		if !typeMatters(v) {
			plain = append(plain, v)
			continue
		}
		s, err := equalSQL(b, x, f, v)
		if err != nil {
			return "", err
		}
		ors = append(ors, s)
	}
	if len(plain) > 0 || len(ors) == 0 {
		l, err := jsonList(plain)
		if err != nil {
			return "", err
		}
		ors = append(ors, fmt.Sprintf("%s = ANY(%s::text[]::jsonb[])", x, b.arg(l)))
	}
	return "(" + strings.Join(ors, " OR ") + ")", nil
}

func (c cmp) sql(b *builder) (string, error) {
	if c.field == DocumentID {
		return c.pathSQL(b)
	}
	x, err := fieldExpr(c.field)
	if err != nil {
		return "", err
	}
	f, err := fieldKeys(c.field)
	if err != nil {
		return "", err
	}
	present := fmt.Sprintf("(%[1]s IS NOT NULL AND jsonb_typeof(%[1]s) <> 'null')", x)
	switch c.op {
	case OpEq:
		// Containment lets a GIN index on data narrow the scan; the
		// equality makes it exact (containment would accept supersets).
		spelt, _ := spelled(c.value)
		n, err := b.jsonArg(nested(c.field, spelt))
		if err != nil {
			return "", err
		}
		v, k, err := b.valueSQL(c.value)
		if err != nil {
			return "", err
		}
		r, err := rank(c.value)
		if err != nil {
			return "", err
		}
		str, _ := c.value.(string)
		// The three order keys are implied by the equality, but for the rank
		// of a NaN or infinity. Stating them lets a composite index
		// (IndexDDL) use this field as a prefix.
		return fmt.Sprintf(`(data @> %s AND %s = %s AND %s = %d AND %s = %s::text COLLATE "C" AND %s = %s)`,
			n, x, v, f.rank, r, f.key, b.arg(OrderPrefix(str)), f.val, k.val), nil
	case OpNe:
		eq, err := equalSQL(b, x, f, c.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(%s AND NOT %s)", present, eq), nil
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
			return fmt.Sprintf(`(%s = 3 AND %s %s= %s::text COLLATE "C" AND fb_str(%s) COLLATE "C" %s %s::text COLLATE "C")`,
				f.rank, f.key, op[:1], b.arg(OrderPrefix(s)), x, op, b.arg(s)), nil
		}
		if isNaN(c.value) {
			return "false", nil
		}
		_, k, err := b.valueSQL(c.value)
		if err != nil {
			return "", err
		}
		// Only a string has a key. Stating it lets an index scan start at the value.
		cond := fmt.Sprintf(`%s = %d AND %s = ''::text COLLATE "C" AND %s %s %s`, f.rank, r, f.key, f.val, op, k.val)
		if r == 2 && (c.op == OpLt || c.op == OpLe) {
			cond += " AND " + f.val + " <> 'null'::jsonb" // NaN, which no range holds
		}
		return "(" + cond + ")", nil
	case OpIn, OpNotIn:
		vs, ok := c.value.([]any)
		if !ok {
			return "", fmt.Errorf("%w: expected a list", ErrInvalid)
		}
		if c.op == OpNotIn && slices.Contains(vs, nil) {
			return "false", nil // as in Firestore, a null in the list matches nothing
		}
		in, err := inSQL(b, x, f, vs)
		if err != nil {
			return "", err
		}
		if c.op == OpIn {
			return in, nil
		}
		return fmt.Sprintf("(%s AND NOT %s)", present, in), nil
	case OpArrayContains:
		// Inside an array a NaN or infinity compares as the string that spells
		// it, as every value in an array compares without its type.
		if isNaN(c.value) {
			return "false", nil
		}
		el, _ := spelled(c.value)
		k, err := b.jsonArg(nested(c.field, []any{el}))
		if err != nil {
			return "", err
		}
		v, err := b.jsonArg(el)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(`(data @> %[1]s AND CASE WHEN jsonb_typeof(%[2]s) = 'array'
			THEN EXISTS (SELECT 1 FROM jsonb_array_elements(%[2]s) e WHERE e = %[3]s) ELSE false END)`, k, x, v), nil
	case OpArrayContainsAny:
		l, ok := c.value.([]any)
		if !ok {
			return "", fmt.Errorf("%w: expected a list", ErrInvalid)
		}
		els, _ := spelledValue(withoutNaN(l))
		vs, err := jsonList(els)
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
		switch {
		case c.op == OpEq, c.op == OpNe:
			if strings.ContainsRune(s, 0) { // no stored path
				return fmt.Sprintf("(%t)", c.op == OpNe), nil
			}
			return fmt.Sprintf(`(path COLLATE "C" %s %s::text COLLATE "C")`, map[string]string{OpEq: "=", OpNe: "<>"}[c.op], b.arg(s)), nil
		case b.q.inCollection(s):
			return fmt.Sprintf(`(path COLLATE "C" %s %s::text COLLATE "C")`, c.op, b.arg(s)), nil
		}
		return pathRange(b, c.op, s), nil
	case OpIn, OpNotIn:
		var ps []string
		for _, v := range asList(c.value) {
			s, ok := v.(string)
			if !ok {
				return "", fmt.Errorf("%w: %s compares with document paths", ErrInvalid, DocumentID)
			}
			if !strings.ContainsRune(s, 0) { // else no stored path
				ps = append(ps, s)
			}
		}
		in := "false"
		if len(ps) > 0 {
			in = fmt.Sprintf("path = ANY(%s::text[])", b.arg(ps))
		}
		if c.op == OpNotIn {
			return "(NOT " + in + ")", nil
		}
		return "(" + in + ")", nil
	}
	return "", fmt.Errorf("%w: %s cannot filter on %s", ErrInvalid, c.op, DocumentID)
}

// pathRange compares the document path with a bound, segment by segment. The
// comparison of the cut keys is implied by the other and lets an index narrow
// the scan.
func pathRange(b *builder, op, bound string) string {
	key, between := boundKey(bound)
	return keyRange(b, op, key, between)
}

func keyRange(b *builder, op, key string, between bool) string {
	if between { // nothing is the bound itself, and key comes after it
		op = map[string]string{OpLt: OpLt, OpLe: OpLt, OpGt: OpGe, OpGe: OpGe}[op]
	}
	return fmt.Sprintf(`(%s %s= %s::text COLLATE "C" AND %s %s %s::text COLLATE "C")`,
		PathPrefixSQL, op[:1], b.arg(OrderPrefix(key)), pathKeySQL, op, b.arg(key))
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

func (n number) sql(*builder) (string, error) {
	f, err := fieldKeys(n.field)
	if err != nil {
		return "", err
	}
	if !n.whole {
		return "(" + f.rank + " = 2)", nil
	}
	x, err := fieldExpr(n.field)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`(coalesce(types ->> %[2]s, '') <> 'double' AND
		CASE WHEN jsonb_typeof(%[1]s) = 'number' THEN %[1]s::numeric = trunc(%[1]s::numeric)
			AND %[1]s::numeric >= -9223372036854775808 AND %[1]s::numeric < 9223372036854775808 ELSE false END)`,
		x, textLiteral(typeKey(n.field))), nil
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
	// Distance says that one more column, the last, has a Nearest's distance.
	Distance bool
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
	if q.Nearest != nil {
		if table, err = p.nearest(*q.Nearest, table); err != nil {
			return Compiled{}, err
		}
		p.cols = append(p.cols, distanceColumn)
	}
	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT %d",
		strings.Join(p.cols, ", "), table, strings.Join(p.where, "\n  AND "), strings.Join(p.order, ", "), q.Limit)
	return Compiled{SQL: sql, Args: p.b.args, OrderBy: p.fields, Distance: q.Nearest != nil}, nil
}

// parts is a compiled query before it is put together.
type parts struct {
	b      *builder
	where  []string // ANDed
	cols   []string // path, data, seq, then one per field order
	order  []string // ORDER BY keys
	fields []Order
	// cursor has the values that the order's keys have at the query's cursor, if the
	// last of them is one of the paths that the order compares.
	cursor []string
}

type sortKey struct {
	expr string
	desc bool
}

func orderSQL(ks []sortKey) []string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = k.expr
		if k.desc {
			out[i] += " DESC"
		}
	}
	return out
}

// nearest makes p's conditions those of the table that it returns, which has the distances.
func (p *parts) nearest(n Nearest, table string) (string, error) {
	from, err := n.from(p.b, table, p.where)
	p.where = []string{n.within(p.b)}
	p.order = append(n.order(), p.order...)
	return from, err
}

// compileParts compiles a normalized query's conditions and order.
func compileParts(q Query, extra Pred) (parts, error) {
	b := &builder{q: q}
	where := []string{"NOT deleted"}
	switch {
	case !q.IsGroup():
		where = append(where, "collection = "+b.arg(q.Collection))
	case q.Parent != "":
		// All that comes after the parent and before whatever comes after the
		// last of its descendants.
		key := pathKey(q.Parent)
		where = append(where, keyRange(b, OpGe, key+"\x01", false), keyRange(b, OpLt, key+"\x02", false))
	}
	// The group is inlined, not bound, so that Postgres can prove the
	// predicate of the partial composite index (IndexDDL) at plan time.
	// A group that is not an identifier can have no declared index and needs
	// no literal; a collection group query then binds it.
	if lit := groupLiteral(q.Group()); lit != "" {
		where = append(where, GroupColumn+" = "+lit)
	} else if q.CollectionGroup != "" {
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

	var ks []sortKey
	cols := []string{"path", "data", "seq", "create_time", "update_time", "types"}
	fields := q.FieldOrders()
	for _, o := range fields {
		x, _ := fieldExpr(o.Field)
		f, _ := fieldKeys(o.Field)
		where = append(where, x+" IS NOT NULL") // ordering leaves out missing fields
		cols = append(cols, x)
		ks = append(ks,
			sortKey{f.rank, o.Desc()},
			sortKey{f.key, o.Desc()},
			sortKey{f.val, o.Desc()})
	}
	// An order by the path alone is what the automatic indexes hold, and any
	// other what a declared index does.
	cut := q.IsGroup() && len(fields) == 0
	switch {
	case cut:
		ks = append(ks, sortKey{PathPrefixSQL, q.PathDesc()}, sortKey{pathKeySQL, q.PathDesc()})
	case q.IsGroup():
		ks = append(ks, sortKey{pathKeySQL, q.PathDesc()})
	default:
		ks = append(ks, sortKey{`path COLLATE "C"`, q.PathDesc()})
	}

	var cursor []string
	if tok := q.StartAt + q.StartAfter; tok != "" {
		c, err := DecodeCursor(tok)
		if err != nil {
			return parts{}, err
		}
		if len(c.Values) != len(fields) {
			return parts{}, fmt.Errorf("%w: cursor does not match the query's order", ErrInvalid)
		}
		var vals []string
		for i, raw := range c.Values {
			typ := "NULL"
			if slices.Contains(c.Doubles, i) {
				typ = textLiteral(typeDouble)
			}
			k := orderKeys(b.arg(string(raw))+"::jsonb", typ)
			vals = append(vals, k.rank, k.key, k.val)
		}
		exprs := make([]string, len(ks))
		for i, k := range ks {
			exprs[i] = k.expr
		}
		between := false
		if q.inCollection(c.Path) {
			vals = append(vals, b.arg(c.Path)+`::text COLLATE "C"`)
		} else {
			var k string
			k, between = boundKey(c.Path)
			if cut {
				vals = append(vals, b.arg(OrderPrefix(k))+`::text COLLATE "C"`)
			}
			exprs[len(ks)-1] = pathKeySQL // of one collection too: the cursor is none of its paths
			vals = append(vals, b.arg(k)+`::text COLLATE "C"`)
		}
		if q.IsGroup() || q.inCollection(c.Path) {
			cursor = vals
		}
		// A key between two paths is that of the later one's: paths up from it are
		// after the cursor, and paths below it are before.
		last := len(ks) - 1
		orEqual := q.StartAt != "" && !between || between && !ks[last].desc
		op := func(i int, orEqual bool) string {
			o := " > "
			if ks[i].desc {
				o = " < "
			}
			if orEqual {
				o = o[:2] + "= "
			}
			return o
		}
		mixed := slices.ContainsFunc(ks, func(k sortKey) bool { return k.desc != ks[0].desc })
		if !mixed && !q.IsGroup() {
			// Postgres can start an index scan at such a comparison, and doesn't at
			// the alternatives below: it may collect and sort all that they match.
			// Groups still go without: the tests on the beta branch that stand in for
			// Postgres don't read it yet.
			where = append(where, "("+strings.Join(exprs, ", ")+")"+op(last, orEqual)+"("+strings.Join(vals, ", ")+")")
		} else {
			var ors []string
			for i := range ks {
				var ands []string
				for j := range i {
					ands = append(ands, exprs[j]+" = "+vals[j])
				}
				ands = append(ands, exprs[i]+op(i, i == last && orEqual)+vals[i])
				ors = append(ors, "("+strings.Join(ands, " AND ")+")")
			}
			where = append(where, "("+strings.Join(ors, " OR ")+")")
		}
	}

	return parts{b: b, where: where, cols: cols, order: orderSQL(ks), fields: fields, cursor: cursor}, nil
}
