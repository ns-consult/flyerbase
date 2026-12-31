package query

import (
	"fmt"
	"math"
	"strings"
)

// Distance measures of a Nearest.
const (
	Euclidean  = "euclidean"
	Cosine     = "cosine"
	DotProduct = "dot_product"
)

// MaxDimensions is the longest vector that a Nearest takes, as in Firestore.
const MaxDimensions = 2048

// Nearest orders a query's documents by the distance of a stored vector to Vector,
// nearest first, as Firestore's findNearest. A stored vector is what the SDKs' vector
// type writes: {"__type__": "__vector__", "value": [...]}. Documents without one of
// Vector's length in Field aren't in the result. The query's orders break ties.
//
// The distance is computed for every document that the filters match.
type Nearest struct {
	Field  string    `json:"field"`
	Vector []float64 `json:"vector"`
	// Measure is Euclidean, Cosine or DotProduct. By the last, the nearest have the
	// largest distance.
	Measure string `json:"measure"`
	// Threshold leaves out documents that are further away.
	Threshold *float64 `json:"threshold,omitempty"`
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// normalizeNearest checks q.Nearest and makes its field canonical.
func (q *Query) normalizeNearest() error {
	if q.Nearest == nil {
		return nil
	}
	n := *q.Nearest
	var err error
	if n.Field, err = canonicalField(n.Field); err != nil {
		return err
	}
	switch {
	case q.AllDescendants:
		return errAllByName
	case n.Field == DocumentID:
		return fmt.Errorf("%w: %s holds no vector", ErrInvalid, DocumentID)
	case q.StartAt+q.StartAfter != "":
		return fmt.Errorf("%w: a nearest query takes no cursor", ErrInvalid)
	case len(n.Vector) == 0 || len(n.Vector) > MaxDimensions:
		return fmt.Errorf("%w: nearest needs a vector of 1 to %d numbers", ErrInvalid, MaxDimensions)
	case n.Measure != Euclidean && n.Measure != Cosine && n.Measure != DotProduct:
		return fmt.Errorf("%w: nearest measure %q: use %s, %s or %s", ErrInvalid, n.Measure, Euclidean, Cosine, DotProduct)
	case n.Threshold != nil && !finite(*n.Threshold):
		return fmt.Errorf("%w: the threshold must be a finite number", ErrInvalid)
	}
	for _, f := range n.Vector {
		if !finite(f) {
			return fmt.Errorf("%w: nearest needs finite numbers", ErrInvalid)
		}
	}
	q.Nearest = &n
	return nil
}

// Columns of a nearest query's SQL: a document's vector, and its distance.
const (
	vectorColumn   = "fb_vector"
	distanceColumn = "fb_distance"
)

// Postgres fails a query whose floating point numbers overflow or underflow, and one
// document must not fail the queries of all. Numbers outside these bounds count as 0 or
// as infinite, so that no product, sum or quotient below leaves a double's range.
const (
	tiny = 1e-70
	huge = 1e75
)

func bounded(f float64) float64 {
	switch a := math.Abs(f); {
	case a < tiny:
		return 0
	case a > huge:
		return math.Inf(int(math.Copysign(1, f)))
	}
	return f
}

// from is the table of a nearest query: the documents that match where and have a
// vector of the right length, with their distance.
func (n Nearest) from(b *builder, table string, where []string) (string, error) {
	x, err := fieldExpr(n.Field)
	if err != nil {
		return "", err
	}
	v := make([]float64, len(n.Vector))
	for i, f := range n.Vector {
		v[i] = bounded(f)
	}
	// A large document is unpacked wherever its data is named, so that is done once.
	value := vectorColumn + " -> 'value'"
	isVector := []string{
		vectorColumn + " ->> '__type__' = '__vector__'",
		fmt.Sprintf("CASE jsonb_typeof(%[1]s) WHEN 'array' THEN jsonb_array_length(%[1]s) = %[2]d ELSE false END", value, len(v)),
	}
	calc := map[string]string{
		Euclidean:  "sqrt(sum((x - y) * (x - y)))",
		Cosine:     "1 - sum(x * y) / nullif(sqrt(sum(x * x)) * sqrt(sum(y * y)), 0)",
		DotProduct: "sum(x * y)",
	}[n.Measure]
	// A vector with NaN or an infinity in it, which JSON holds as strings, has no
	// distance, and neither has the null vector by its angle. A number's text has no
	// exponent, so only one with a long run of digits can be out of bounds. Its first
	// 300 characters are enough, and always a double.
	args := b.arg(v)
	d := fmt.Sprintf(`coalesce(CASE
		WHEN (%[1]s)::text !~ '^[[][-0-9., ]*[]]$' THEN NULL
		WHEN (%[1]s)::text !~ '[0-9]{60}' THEN (SELECT %[2]s FROM (
			SELECT t::float8 AS x, y FROM ROWS FROM (jsonb_array_elements_text(%[1]s), unnest(%[3]s::float8[])) AS e(t, y) OFFSET 0) e)
		ELSE (SELECT %[2]s FROM (
			SELECT CASE WHEN abs(r) < %[4]g THEN 0 WHEN abs(r) > %[5]g THEN sign(r) * 'Infinity'::float8 ELSE r END AS x, y
			FROM (SELECT left(t, 300)::float8 AS r, y FROM ROWS FROM (jsonb_array_elements_text(%[1]s), unnest(%[3]s::float8[])) AS e(t, y) OFFSET 0) e OFFSET 0) e)
		END, 'NaN')`,
		value, calc, args, tiny, huge)
	// OFFSET 0 keeps Postgres from merging the levels, and computing it again wherever it is named.
	docs := fmt.Sprintf("SELECT *, %s AS %s FROM %s WHERE %s OFFSET 0", x, vectorColumn, table, strings.Join(where, "\n  AND "))
	return fmt.Sprintf("(SELECT *, %s AS %s FROM (%s) docs WHERE %s OFFSET 0) nearest", d, distanceColumn, docs, strings.Join(isVector, " AND ")), nil
}

// within is the condition of the threshold.
func (n Nearest) within(b *builder) string {
	switch {
	case n.Threshold == nil:
		return "true"
	case n.Measure == DotProduct:
		return distanceColumn + " <> 'NaN' AND " + distanceColumn + " >= " + b.arg(*n.Threshold) + "::float8"
	}
	return distanceColumn + " <= " + b.arg(*n.Threshold) + "::float8" // NaN is above every number
}

// order are the keys that come before the query's own. What has no distance is last.
func (n Nearest) order() []string {
	if n.Measure == DotProduct {
		return []string{"(" + distanceColumn + " = 'NaN')", distanceColumn + " DESC"}
	}
	return []string{distanceColumn}
}

// has reports whether a document has a vector that n can measure.
func (n Nearest) has(d Document) bool {
	v, _ := d.value(n.Field)
	m, _ := v.(map[string]any)
	list, _ := m["value"].([]any)
	return m["__type__"] == "__vector__" && len(list) == len(n.Vector)
}
