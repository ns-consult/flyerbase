package query

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// An index with a vector (Index.Vector) serves nearest queries. Like Firestore's it is
// flat: it holds every vector, and a query measures all of them. What it saves is
// unpacking each document, since the vectors are in a table of their own (array.go) in
// pgvector's type.
//
// That type has single precision. So the index only names the candidates (CompileNear):
// a few more than were asked for, which the query then measures as it would without an
// index (Nearest). A vector that single precision can't hold is always a candidate.

const vectorCopy = "x_vec"

// Squares of a length between which single precision neither overflows nor loses all.
const (
	minSquare = 1e-24
	maxSquare = 1e24
)

func (ix *Index) readVector(field string, config json.RawMessage) error {
	var c struct {
		Dimension int `json:"dimension"`
	}
	if err := json.Unmarshal(config, &c); err != nil {
		return fmt.Errorf("vectorConfig: %w", err)
	}
	if c.Dimension < 1 || c.Dimension > MaxDimensions {
		return fmt.Errorf("its dimension must be from 1 to %d", MaxDimensions)
	}
	f, err := canonicalField(field)
	if err != nil {
		return err
	}
	ix.Vector, ix.Dimension = f, c.Dimension
	return nil
}

type vectorParts struct{ column, value, where string }

// vectorTable is what the table of an index has for the vector in v.
func vectorTable(ix Index, v, vectorType string) vectorParts {
	value := "(" + v + " -> 'value')"
	return vectorParts{
		column: fmt.Sprintf("%s %s(%d)", vectorCopy, vectorType, ix.Dimension),
		// The text's conditions are those of Nearest.from. NULL is a vector that has to
		// be measured in the document.
		value: fmt.Sprintf(`CASE WHEN %[1]s::text ~ '^[[][-0-9., ]*[]]$' AND %[1]s::text !~ '[0-9]{60}' THEN
			(SELECT CASE WHEN s = 0 OR s BETWEEN %[2]g AND %[3]g THEN a::%[4]s END
				FROM (SELECT array_agg(f ORDER BY i) AS a, sum(f * f) AS s
					FROM (SELECT t::float8 AS f, i FROM jsonb_array_elements_text(%[1]s) WITH ORDINALITY AS u(t, i) OFFSET 0) u) v) END`,
			value, minSquare, maxSquare, vectorType),
		where: fmt.Sprintf(`%[1]s ->> '__type__' = '__vector__' AND
			CASE jsonb_typeof(%[2]s) WHEN 'array' THEN jsonb_array_length(%[2]s) = %[3]d ELSE false END`, v, value, ix.Dimension),
	}
}

// ServingVector returns the index among have that finds the candidates of a normalized
// nearest query with the fewest reads, or false.
func ServingVector(q Query, have []Index) (Index, bool) {
	if q.Nearest == nil {
		return Index{}, false
	}
	square := 0.0
	for _, f := range q.Nearest.Vector {
		square += f * f
	}
	if square != 0 && !(square >= minSquare && square <= maxSquare) {
		return Index{}, false
	}
	var eq []string
	if ds := q.Disjuncts(); len(ds) == 1 {
		eq = eqFields(ds[0])
	}
	var best Index
	for _, ix := range have {
		if ix.Vector != q.Nearest.Field || ix.Dimension != len(q.Nearest.Vector) || ix.Group != q.Group() ||
			best.Vector != "" && len(ix.Fields) <= len(best.Fields) ||
			slices.ContainsFunc(ix.Fields, func(o Order) bool { return !slices.Contains(eq, o.Field) }) {
			continue
		}
		best = ix
	}
	return best, best.Vector != ""
}

// Near is a query for the candidates of a nearest query. Its row has the columns of
// NearResult.
type Near struct {
	SQL  string
	Args []any
	// Limit is how many candidates it looks for, and Reach among how many of the nearest
	// vectors.
	Limit, Reach int
}

// NearResult is what a Near finds.
type NearResult struct {
	// Seen is how many vectors it looked at, and Last the distance of the last one.
	Seen int
	Last *float64
	// Paths are the nearest documents that match, and LastPath the distance of the last.
	Paths    []string
	LastPath *float64
	// Odd are the documents whose vectors only the documents have.
	Odd []string
}

const (
	// nearSpare is how many candidates there are beyond the limit. They make up for the
	// distances that single precision puts in the wrong order.
	nearSpare = 20
	nearReach = 2000
	maxOdd    = 1000
)

// Candidates are the documents to measure, or false if the query has to go without the
// index: too few of the nearest match its filters, or too many vectors are odd.
func (n Near) Candidates(r NearResult) (Pred, bool) {
	if len(r.Odd) > maxOdd {
		return nil, false
	}
	// With as many as were asked for, the ones not looked at are further away, unless the
	// last one shares its distance with them.
	if r.Seen == n.Reach && (len(r.Paths) < n.Limit || r.Last == nil || r.LastPath == nil || !(*r.LastPath < *r.Last)) {
		return nil, false
	}
	return paths(append(slices.Clone(r.Paths), r.Odd...)), true
}

type paths []string

func (p paths) sql(b *builder) (string, error) {
	return "(path = ANY(" + b.arg([]string(p)) + "::text[]))", nil
}

// CompileNear returns the query for the candidates of a nearest query for limit documents,
// from an index that serves it (ServingVector). table is the generation's own table, and
// schema that of pgvector, quoted.
func CompileNear(q Query, limit int, table string, ix Index, schema string, extra Pred) (Near, error) {
	p, err := compileParts(q, extra)
	if err != nil {
		return Near{}, err
	}
	b := p.b
	out := Near{Limit: limit + nearSpare}
	out.Reach = max(nearReach, 4*out.Limit)
	scope := []string{"true"}
	if !q.IsGroup() {
		scope = append(scope, arrayColl+" = "+b.arg(q.Collection))
	}
	if ds := q.Disjuncts(); len(ds) == 1 {
		for i, o := range ix.Fields {
			for _, f := range ds[0] {
				if f.Op != OpEq || f.Field != o.Field {
					continue
				}
				_, v, err := b.valueSQL(f.Value)
				if err != nil {
					return Near{}, err
				}
				k := arrayKeys(i)
				scope = append(scope, fmt.Sprintf("%s = %s AND %s = %s AND %s = %s", k.rank, v.rank, k.key, v.key, k.val, v.val))
			}
		}
	}
	vec := make([]string, len(q.Nearest.Vector))
	for i, f := range q.Nearest.Vector {
		vec[i] = strconv.FormatFloat(float64(float32(f)), 'g', -1, 32)
	}
	op := map[string]string{Euclidean: "<->", Cosine: "<=>", DotProduct: "<#>"}[q.Nearest.Measure]
	in := strings.Join(scope, " AND ")
	// The inner ORDER BY lets Postgres look up the documents one by one until there are
	// enough of them.
	out.SQL = fmt.Sprintf(`WITH near AS MATERIALIZED (
			SELECT %[1]s, %[2]s OPERATOR(%[3]s.%[4]s) %[5]s::%[3]s.vector AS a FROM %[6]s WHERE %[2]s IS NOT NULL AND %[7]s ORDER BY a LIMIT %[8]d),
		got AS MATERIALIZED (SELECT path, a FROM (SELECT * FROM near ORDER BY a OFFSET 0) n
			CROSS JOIN LATERAL (SELECT * FROM %[9]s WHERE path = %[1]s OFFSET 0) d
			WHERE %[10]s ORDER BY %[11]s LIMIT %[12]d)
		SELECT (SELECT count(*) FROM near), (SELECT max(a) FROM near),
			(SELECT coalesce(array_agg(path), '{}') FROM got), (SELECT max(a) FROM got),
			(SELECT coalesce(array_agg(%[1]s), '{}') FROM (SELECT %[1]s FROM %[6]s WHERE %[2]s IS NULL AND %[7]s LIMIT %[13]d) o)`,
		arrayPath, vectorCopy, schema, op, b.arg("["+strings.Join(vec, ",")+"]"), ArrayTable(table, ix), in, out.Reach,
		table, strings.Join(p.where, "\n  AND "), strings.Join(append([]string{"a"}, p.order...), ", "), out.Limit, maxOdd+1)
	out.Args = b.args
	return out, nil
}
