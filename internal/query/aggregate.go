package query

import (
	"fmt"
	"strings"
)

// Aggregation operators.
const (
	AggCount = "count"
	AggSum   = "sum"
	AggAvg   = "avg"
)

// MaxAggregations is Firestore's limit on aggregations in one request.
const MaxAggregations = 5

// Aggregation is one result of an aggregation query, computed over the
// documents the query matches, as Firestore's count(), sum() and average():
//
//   - count counts them, stopping at UpTo when it is set;
//   - sum adds the field's numeric values, ignoring documents where it is
//     missing or not a number; with none it is 0;
//   - avg is their sum as a double divided by their number, null with none.
//     A sum too large for a double makes it infinite, as in Firestore.
//
// NaN and the infinities, stored as strings typed double (ADR-0016), are
// numbers here and add as doubles do.
//
// As in Firestore, a request that sums or averages a field only reads the
// documents that have the field (null or not a number included), so a
// count in the same request counts only those too.
type Aggregation struct {
	Alias string `json:"alias,omitempty"`
	Op    string `json:"op"`
	Field string `json:"field,omitempty"`
	UpTo  int    `json:"upTo,omitempty"`
}

// NormalizeAggregations validates aggs and fills in default aliases
// (aggregate_0, aggregate_1, ...), returning a copy.
func NormalizeAggregations(aggs []Aggregation) ([]Aggregation, error) {
	if len(aggs) == 0 || len(aggs) > MaxAggregations {
		return nil, fmt.Errorf("%w: give 1 to %d aggregations", ErrInvalid, MaxAggregations)
	}
	out := make([]Aggregation, len(aggs))
	seen := map[string]bool{}
	for i, a := range aggs {
		if a.Alias == "" {
			a.Alias = fmt.Sprintf("aggregate_%d", i)
		}
		if seen[a.Alias] {
			return nil, fmt.Errorf("%w: alias %q used twice", ErrInvalid, a.Alias)
		}
		seen[a.Alias] = true
		switch a.Op {
		case AggCount:
			if a.Field != "" {
				return nil, fmt.Errorf("%w: count takes no field", ErrInvalid)
			}
			if a.UpTo < 0 {
				return nil, fmt.Errorf("%w: upTo must be positive", ErrInvalid)
			}
		case AggSum, AggAvg:
			if a.UpTo != 0 {
				return nil, fmt.Errorf("%w: upTo is for count", ErrInvalid)
			}
			f, err := canonicalField(a.Field)
			if err != nil {
				return nil, err
			}
			if f == DocumentID {
				return nil, fmt.Errorf("%w: %s cannot aggregate %s", ErrInvalid, a.Op, DocumentID)
			}
			a.Field = f
		default:
			return nil, fmt.Errorf("%w: aggregation %q (count, sum or avg)", ErrInvalid, a.Op)
		}
		out[i] = a
	}
	return out, nil
}

// CompileAggregate turns an aggregation over q into SQL over table, with
// extra ANDed in as for Compile. q.Limit, if set, aggregates only the first
// that many documents in the query's order; 0 means every document, and it
// may exceed MaxLimit. The single row has one column per aggregation, in
// order: count as bigint, sum as exact numeric text (or NaN, Infinity or
// -Infinity), avg as "<sum> <count>" or null.
func CompileAggregate(q Query, aggs []Aggregation, table string, extra Pred) (Compiled, error) {
	limit := q.Limit
	if limit < 0 {
		return Compiled{}, fmt.Errorf("%w: limit must not be negative", ErrInvalid)
	}
	q.Limit = 1 // Normalize's page limit does not apply
	q, err := q.Normalize()
	if err != nil {
		return Compiled{}, err
	}
	aggs, err = NormalizeAggregations(aggs)
	if err != nil {
		return Compiled{}, err
	}
	p, err := compileParts(q, extra)
	if err != nil {
		return Compiled{}, err
	}
	// As in Firestore, aggregating a field reads only documents that have
	// it, as ordering by it does, for every aggregation of the request.
	for _, a := range aggs {
		if a.Field != "" {
			x, err := fieldExpr(a.Field)
			if err != nil {
				return Compiled{}, err
			}
			p.where = append(p.where, x+" IS NOT NULL")
		}
	}
	if q.Nearest != nil {
		if table, err = p.nearest(*q.Nearest, table); err != nil {
			return Compiled{}, err
		}
	}
	base := fmt.Sprintf("SELECT data, types FROM %s WHERE %s", table, strings.Join(p.where, "\n  AND "))
	if limit > 0 {
		base += fmt.Sprintf(" ORDER BY %s LIMIT %d", strings.Join(p.order, ", "), limit)
	}
	cols := make([]string, len(aggs))
	for i, a := range aggs {
		switch a.Op {
		case AggCount:
			if a.UpTo > 0 {
				cols[i] = fmt.Sprintf("(SELECT count(*) FROM (SELECT 1 FROM base LIMIT %d) u)", a.UpTo)
			} else {
				cols[i] = "(SELECT count(*) FROM base)"
			}
		case AggSum, AggAvg:
			x, err := fieldExpr(a.Field)
			if err != nil {
				return Compiled{}, err
			}
			segs, err := FieldPath(a.Field)
			if err != nil {
				return Compiled{}, err
			}
			num := fmt.Sprintf(`CASE WHEN jsonb_typeof(%[1]s) = 'number' THEN %[1]s::numeric
				WHEN types ->> %[2]s = 'double' AND %[1]s #>> '{}' IN ('NaN', 'Infinity', '-Infinity') THEN (%[1]s #>> '{}')::numeric END`,
				x, p.b.arg(FormatTypePath(segs)))
			if a.Op == AggSum {
				cols[i] = fmt.Sprintf("(SELECT coalesce(sum(%s), 0)::text FROM base)", num)
			} else {
				cols[i] = fmt.Sprintf("(SELECT sum(%[1]s)::text || ' ' || count(%[1]s) FROM base)", num)
			}
		}
	}
	sql := fmt.Sprintf("WITH base AS (%s)\nSELECT %s", base, strings.Join(cols, ", "))
	return Compiled{SQL: sql, Args: p.b.args}, nil
}
