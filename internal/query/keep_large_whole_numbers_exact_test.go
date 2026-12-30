package query_test

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

func exactIntRandLarge(neg bool) int64 {
	// Odd number strictly above 2^53 (or below -2^53), so float64 cannot represent it exactly.
	const lo = int64(1)<<53 + 1
	const span = math.MaxInt64 - lo - 10
	n := lo + rand.Int64N(span)
	if n%2 == 0 {
		n++
	}
	if neg {
		return -n
	}
	return n
}

func TestKeepLargeWholeNumbersExactQueryMatchAndOrder(t *testing.T) {
	pos := exactIntRandLarge(false)
	neg := exactIntRandLarge(true)

	type repr struct {
		name string
		wrap func(int64) any
	}
	reprs := []repr{
		{"int64", func(n int64) any { return n }},
		{"json.Number", func(n int64) any { return json.Number(strconv.FormatInt(n, 10)) }},
	}

	mustNorm := func(q query.Query) query.Query {
		t.Helper()
		nq, err := q.Normalize()
		if err != nil {
			t.Fatalf("normalize %+v: %v", q, err)
		}
		return nq
	}

	for _, dr := range reprs {
		for _, fr := range reprs {
			t.Run(dr.name+"_vs_"+fr.name, func(t *testing.T) {
				doc := func(id string, n int64) query.Document {
					return query.Document{Path: "items/" + id, Data: map[string]any{"n": dr.wrap(n)}}
				}

				pairs := [][2]int64{
					{9007199254740992, 9007199254740993},
					{9007199254740993, 9007199254740994},
					{-9007199254740993, -9007199254740992},
					{math.MaxInt64 - 1, math.MaxInt64},
					{math.MinInt64, math.MinInt64 + 1},
					{pos - 1, pos},
					{neg, neg + 1},
				}

				for _, pair := range pairs {
					lo, hi := pair[0], pair[1]
					dLo, dHi := doc("lo", lo), doc("hi", hi)

					qEqHi := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: fr.wrap(hi)}}})
					if !query.Match(qEqHi, dHi) {
						t.Fatalf("where n == %d did not match %d", hi, hi)
					}
					if query.Match(qEqHi, dLo) {
						t.Fatalf("where n == %d wrongly matched %d", hi, lo)
					}

					qNeHi := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpNe, Value: fr.wrap(hi)}}})
					if query.Match(qNeHi, dHi) || !query.Match(qNeHi, dLo) {
						t.Fatalf("where n != %d wrong for (%d, %d)", hi, lo, hi)
					}

					qLtHi := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpLt, Value: fr.wrap(hi)}}})
					if !query.Match(qLtHi, dLo) || query.Match(qLtHi, dHi) {
						t.Fatalf("where n < %d wrong for (%d, %d)", hi, lo, hi)
					}

					qLeLo := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpLe, Value: fr.wrap(lo)}}})
					if !query.Match(qLeLo, dLo) || query.Match(qLeLo, dHi) {
						t.Fatalf("where n <= %d wrong for (%d, %d)", lo, lo, hi)
					}

					qGtLo := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpGt, Value: fr.wrap(lo)}}})
					if query.Match(qGtLo, dLo) || !query.Match(qGtLo, dHi) {
						t.Fatalf("where n > %d wrong for (%d, %d)", lo, lo, hi)
					}

					qGeHi := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpGe, Value: fr.wrap(hi)}}})
					if query.Match(qGeHi, dLo) || !query.Match(qGeHi, dHi) {
						t.Fatalf("where n >= %d wrong for (%d, %d)", hi, lo, hi)
					}

					qIn := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpIn, Value: []any{fr.wrap(hi)}}}})
					if !query.Match(qIn, dHi) || query.Match(qIn, dLo) {
						t.Fatalf("where n in [%d] wrong for (%d, %d)", hi, lo, hi)
					}

					qNotIn := mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpNotIn, Value: []any{fr.wrap(hi)}}}})
					if query.Match(qNotIn, dHi) || !query.Match(qNotIn, dLo) {
						t.Fatalf("where n not-in [%d] wrong for (%d, %d)", hi, lo, hi)
					}
				}

				// array-contains and array-contains-any on lists and maps inside lists.
				arrDoc := query.Document{Path: "items/arr", Data: map[string]any{
					"ids":   []any{dr.wrap(9007199254740993), dr.wrap(math.MinInt64)},
					"items": []any{map[string]any{"id": dr.wrap(pos)}},
				}}
				if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "ids", Op: query.OpArrayContains, Value: fr.wrap(9007199254740993)}}}), arrDoc) {
					t.Fatal("array-contains missed 9007199254740993")
				}
				if query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "ids", Op: query.OpArrayContains, Value: fr.wrap(9007199254740992)}}}), arrDoc) {
					t.Fatal("array-contains matched 9007199254740992 against 9007199254740993")
				}
				if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "items", Op: query.OpArrayContains, Value: map[string]any{"id": fr.wrap(pos)}}}}), arrDoc) {
					t.Fatalf("array-contains missed map in list with %d", pos)
				}
				if query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "items", Op: query.OpArrayContains, Value: map[string]any{"id": fr.wrap(pos - 1)}}}}), arrDoc) {
					t.Fatalf("array-contains matched map in list with %d against %d", pos-1, pos)
				}
				if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "ids", Op: query.OpArrayContainsAny, Value: []any{fr.wrap(math.MinInt64)}}}}), arrDoc) {
					t.Fatal("array-contains-any missed MinInt64")
				}
				if query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "ids", Op: query.OpArrayContainsAny, Value: []any{fr.wrap(math.MinInt64 + 1)}}}}), arrDoc) {
					t.Fatal("array-contains-any matched MinInt64+1 against MinInt64")
				}
			})
		}
	}

	// Cross-type comparisons between exact integers and float64 (including 2^63, -2^63, 5.0, NaN, infinities).
	t.Run("cross_type_with_float64", func(t *testing.T) {
		doc93 := query.Document{Path: "items/a", Data: map[string]any{"n": int64(9007199254740993)}}
		doc92 := query.Document{Path: "items/b", Data: map[string]any{"n": int64(9007199254740992)}}
		docMax := query.Document{Path: "items/max", Data: map[string]any{"n": int64(math.MaxInt64)}}
		docMin := query.Document{Path: "items/min", Data: map[string]any{"n": int64(math.MinInt64)}}
		doc5 := query.Document{Path: "items/five", Data: map[string]any{"n": int64(5)}}

		if query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: float64(9007199254740992)}}}), doc93) {
			t.Fatal("int64(9007199254740993) == float64(9007199254740992) must be false")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpGt, Value: float64(9007199254740992)}}}), doc93) {
			t.Fatal("int64(9007199254740993) > float64(9007199254740992) must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: float64(9007199254740992)}}}), doc92) {
			t.Fatal("int64(9007199254740992) == float64(9007199254740992) must be true")
		}
		// float64(1<<63) = 9223372036854775808 is strictly greater than math.MaxInt64.
		pow63 := math.Ldexp(1, 63)
		if query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: pow63}}}), docMax) {
			t.Fatal("MaxInt64 == float64(2^63) must be false")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpLt, Value: pow63}}}), docMax) {
			t.Fatal("MaxInt64 < float64(2^63) must be true")
		}
		// -2^63 is exact in float64 and equals MinInt64.
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: -pow63}}}), docMin) {
			t.Fatal("MinInt64 == float64(-2^63) must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: 5.0}}}), doc5) {
			t.Fatal("int64(5) == 5.0 must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpGt, Value: math.Inf(-1)}}}), docMin) {
			t.Fatal("MinInt64 > -Inf must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpLt, Value: math.Inf(1)}}}), docMax) {
			t.Fatal("MaxInt64 < +Inf must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpLt, Value: json.Number("9223372036854775808")}}}), docMax) {
			t.Fatal("MaxInt64 < json.Number(2^63) must be true")
		}
		if !query.Match(mustNorm(query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpGt, Value: json.Number("4.5")}}}), doc5) {
			t.Fatal("int64(5) > json.Number(4.5) must be true")
		}
	})

	// Exact ordering with query.Compare (ascending and descending).
	t.Run("compare_order", func(t *testing.T) {
		ordered := []query.Document{
			{Path: "items/z-nan", Data: map[string]any{"n": "NaN"}, Types: map[string]string{"n": "double"}},
			{Path: "items/y-ninf", Data: map[string]any{"n": "-Infinity"}, Types: map[string]string{"n": "double"}},
			{Path: "items/x-min", Data: map[string]any{"n": int64(math.MinInt64)}},
			{Path: "items/w-min1", Data: map[string]any{"n": json.Number(strconv.FormatInt(math.MinInt64+1, 10))}},
			{Path: "items/v-neg93", Data: map[string]any{"n": int64(-9007199254740993)}},
			{Path: "items/u-neg92", Data: map[string]any{"n": int64(-9007199254740992)}},
			{Path: "items/t-92", Data: map[string]any{"n": int64(9007199254740992)}},
			{Path: "items/s-93", Data: map[string]any{"n": json.Number("9007199254740993")}},
			{Path: "items/r-94", Data: map[string]any{"n": int64(9007199254740994)}},
			{Path: "items/q-max1", Data: map[string]any{"n": int64(math.MaxInt64 - 1)}},
			{Path: "items/p-max", Data: map[string]any{"n": json.Number(strconv.FormatInt(math.MaxInt64, 10))}},
			{Path: "items/o-pow63", Data: map[string]any{"n": math.Ldexp(1, 63)}},
			{Path: "items/n-inf", Data: map[string]any{"n": "Infinity"}, Types: map[string]string{"n": "double"}},
		}
		qAsc := mustNorm(query.Query{Collection: "items", OrderBy: []query.Order{{Field: "n", Direction: "asc"}}})
		qDesc := mustNorm(query.Query{Collection: "items", OrderBy: []query.Order{{Field: "n", Direction: "desc"}}})

		got := slices.Clone(ordered)
		rand.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
		slices.SortFunc(got, func(a, b query.Document) int {
			c, ok := query.Compare(qAsc, a, b)
			if !ok {
				t.Fatalf("Compare returned ok=false for %s vs %s", a.Path, b.Path)
			}
			return c
		})
		for i := range ordered {
			if got[i].Path != ordered[i].Path {
				t.Fatalf("asc order mismatch at %d: got %s, want %s", i, got[i].Path, ordered[i].Path)
			}
		}
		slices.SortFunc(got, func(a, b query.Document) int {
			c, ok := query.Compare(qDesc, a, b)
			if !ok {
				t.Fatalf("Compare desc returned ok=false for %s vs %s", a.Path, b.Path)
			}
			return c
		})
		for i := range ordered {
			want := ordered[len(ordered)-1-i].Path
			if got[i].Path != want {
				t.Fatalf("desc order mismatch at %d: got %s, want %s", i, got[i].Path, want)
			}
		}
	})

	// Compiled SQL arguments and cursors keep exact decimal numbers.
	t.Run("compile_args_and_cursor", func(t *testing.T) {
		wantStr := strconv.FormatInt(pos, 10)
		cur := query.Cursor{Path: "items/a"}
		cur.Add("n", json.RawMessage(wantStr), nil)

		c, err := query.Compile(query.Query{
			Collection: "items",
			Where: []query.Filter{
				{Field: "n", Op: query.OpGe, Value: json.Number(wantStr)},
				{Field: "m", Op: query.OpEq, Value: int64(math.MinInt64)},
				{Field: "k", Op: query.OpIn, Value: []any{json.Number("9007199254740993"), int64(1)}},
			},
			OrderBy:    []query.Order{{Field: "n", Direction: "asc"}},
			StartAfter: cur.Encode(),
		}, "documents", nil)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		var joined strings.Builder
		for _, a := range c.Args {
			fmt.Fprintf(&joined, "%v ", a)
		}
		argsText := joined.String()
		if !strings.Contains(argsText, wantStr) {
			t.Fatalf("compiled SQL args lost exact %s: %v", wantStr, c.Args)
		}
		if !strings.Contains(argsText, "-9223372036854775808") {
			t.Fatalf("compiled SQL args lost MinInt64: %v", c.Args)
		}
		if !strings.Contains(argsText, "9007199254740993") {
			t.Fatalf("compiled SQL args lost in-list 9007199254740993: %v", c.Args)
		}
		cNotIn, err := query.Compile(query.Query{
			Collection: "items",
			Where:      []query.Filter{{Field: "p", Op: query.OpNotIn, Value: []any{int64(9007199254740992)}}},
		}, "documents", nil)
		if err != nil {
			t.Fatalf("Compile not-in: %v", err)
		}
		var notInArgs strings.Builder
		for _, a := range cNotIn.Args {
			fmt.Fprintf(&notInArgs, "%v ", a)
		}
		if !strings.Contains(notInArgs.String(), "9007199254740992") {
			t.Fatalf("compiled SQL args lost not-in 9007199254740992: %v", cNotIn.Args)
		}
	})
}
