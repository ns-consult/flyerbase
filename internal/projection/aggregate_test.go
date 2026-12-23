package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

func TestAggregate(t *testing.T) {
	st := seedQuery(t)
	ctx := context.Background()
	count := query.Aggregation{Alias: "n", Op: "count"}
	sum := query.Aggregation{Alias: "total", Op: "sum", Field: "pop"}
	avg := query.Aggregation{Alias: "mean", Op: "avg", Field: "pop"}
	f := func(field, op string, v any) query.Filter { return query.Filter{Field: field, Op: op, Value: v} }
	cases := []struct {
		name  string
		q     query.Query
		aggs  []query.Aggregation
		extra query.Pred
		want  map[string]any
	}{
		// tok's pop is a string: counted, but not summed or averaged.
		{"all", query.Query{Collection: "cities"}, []query.Aggregation{count, sum, avg}, nil,
			map[string]any{"n": int64(6), "total": json.Number("27085000.5"), "mean": 5417000.1}},
		{"integers stay exact", query.Query{Collection: "cities", Where: []query.Filter{f("state", "==", "CA")}}, []query.Aggregation{sum}, nil,
			map[string]any{"total": json.Number("4770000")}},
		{"up to", query.Query{Collection: "cities"}, []query.Aggregation{{Op: "count", UpTo: 3}}, nil,
			map[string]any{"aggregate_0": int64(3)}},
		{"nothing to sum", query.Query{Collection: "cities"}, []query.Aggregation{{Alias: "s", Op: "sum", Field: "`no such`"}, {Alias: "a", Op: "avg", Field: "nope"}}, nil,
			map[string]any{"s": json.Number("0"), "a": nil}},
		{"limit takes the first in order", query.Query{Collection: "cities", Limit: 2, OrderBy: []query.Order{{Field: "pop", Direction: "desc"}}},
			[]query.Aggregation{count, sum}, nil, map[string]any{"n": int64(2), "total": json.Number("21500000")}},
		{"or", query.Query{Collection: "cities", Where: []query.Filter{{Or: []query.Filter{f("state", "==", "TX"), f("capital", "==", true)}}}},
			[]query.Aggregation{count}, nil, map[string]any{"n": int64(2)}},
		{"extra predicate (rules)", query.Query{Collection: "cities"}, []query.Aggregation{count}, query.Cmp("state", "==", "CA"),
			map[string]any{"n": int64(2)}},
		// Summing a field reads only the documents that have it, as Firestore does.
		{"aggregated fields must be present", query.Query{Collection: "cities"}, []query.Aggregation{count, {Alias: "s", Op: "sum", Field: "meta.rank"}}, nil,
			map[string]any{"n": int64(5), "s": json.Number("15")}},
		{"collection group", query.Query{CollectionGroup: "landmarks"}, []query.Aggregation{count}, nil, map[string]any{"n": int64(1)}},
		{"beyond the page limit", query.Query{Collection: "cities", Limit: 5000}, []query.Aggregation{count}, nil, map[string]any{"n": int64(6)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := st.Aggregate(ctx, c.q, c.aggs, c.extra)
			if err != nil {
				t.Fatal(err)
			}
			if r.ReadAt != 99 || len(r.Values) != len(c.want) {
				t.Fatalf("%+v", r)
			}
			for k, v := range c.want {
				if r.Values[k] != v {
					t.Errorf("%s = %#v, want %#v", k, r.Values[k], v)
				}
			}
		})
	}
	for _, bad := range [][]query.Aggregation{
		nil,
		{count, count},
		{{Op: "max", Field: "pop"}},
		{{Op: "sum"}},
		{{Op: "count", Field: "pop"}},
		{{Op: "sum", Field: "pop", UpTo: 2}},
		{{Op: "avg", Field: "__name__"}},
		{count, sum, avg, {Op: "count"}, {Op: "count"}, {Op: "count"}},
	} {
		if _, err := st.Aggregate(ctx, query.Query{Collection: "cities"}, bad, nil); !errors.Is(err, query.ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

// Sums and averages treat NaN and the infinities, which documents spell as
// strings typed double, and results out of a double's range as Firestore does.
func TestAggregateDoubles(t *testing.T) {
	st := seedQuery(t)
	ctx := context.Background()
	const huge = "1.7976931348623157e308"
	for i, d := range []struct{ coll, data, types string }{
		{"nan", `{"x": 5}`, ``}, {"nan", `{"x": "NaN"}`, `{"x": "double"}`},
		{"inf", `{"x": 5}`, ``}, {"inf", `{"x": "Infinity"}`, `{"x": "double"}`},
		{"both", `{"x": "-Infinity"}`, `{"x": "double"}`}, {"both", `{"x": "Infinity"}`, `{"x": "double"}`},
		{"text", `{"x": 5}`, ``}, {"text", `{"x": "NaN"}`, ``}, {"text", `{"x": "Infinity"}`, `{"y": "double"}`},
		{"huge", `{"x": ` + huge + `}`, ``}, {"huge", `{"x": ` + huge + `}`, ``},
		{"tiny", `{"x": 5e-324}`, ``}, {"tiny", `{"x": 0}`, ``},
		{"deep", `{"m": {"it's a": "NaN"}}`, "{\"m.`it's a`\": \"double\"}"},
	} {
		var types any
		if d.types != "" {
			types = d.types
		}
		if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq, types) VALUES ($1, $2, $3::jsonb, $4, $5::jsonb)`,
			fmt.Sprintf("%s/%d", d.coll, i), d.coll, d.data, 100+i, types); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		coll, field string
		sum, avg    any
	}{
		{"nan", "x", "NaN", "NaN"},
		{"inf", "x", "Infinity", "Infinity"},
		{"both", "x", "NaN", "NaN"},
		{"text", "x", json.Number("5"), 5.0},
		{"huge", "x", nil, "Infinity"}, // the sum is exact, far past a double
		{"tiny", "x", nil, 0.0},
		{"deep", "m.`it's a`", "NaN", "NaN"},
	} {
		r, err := st.Aggregate(ctx, query.Query{Collection: c.coll}, []query.Aggregation{
			{Alias: "s", Op: "sum", Field: c.field}, {Alias: "a", Op: "avg", Field: c.field}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.sum != nil && r.Values["s"] != c.sum || r.Values["a"] != c.avg {
			t.Errorf("%s: %v, want sum %v and avg %v", c.coll, r.Values, c.sum, c.avg)
		}
		if c.coll == "huge" && !strings.HasPrefix(fmt.Sprint(r.Values["s"]), "35953862697246314") {
			t.Errorf("huge: sum %v", r.Values["s"])
		}
	}
}
