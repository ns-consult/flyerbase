package firestoreapi

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

// NaN and the infinities order, filter and bound a query among the numbers,
// as in Firestore, and not among the strings that spell them.
func TestSpecialDoublesInQueries(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	nan, inf := math.NaN(), math.Inf(1)
	for id, v := range map[string]any{
		"z-nan": nan, "y-ninf": -inf, "x-neg": -2.5, "w-zero": 0, "v-inf": inf, "u-str": "Infinity", "t-str": "NaN",
	} {
		if _, err := c.Doc("notes/"+id).Set(ctx, map[string]any{"n": v}); err != nil {
			t.Fatal(err)
		}
	}
	notes := c.Collection("notes")
	asc := notes.OrderBy("n", firestore.Asc)
	ids := func(ds []*firestore.DocumentSnapshot) string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Ref.ID)
		}
		return strings.Join(out, " ")
	}
	for name, q := range map[string]struct {
		q    firestore.Query
		want string
	}{
		"asc":             {asc, "z-nan y-ninf x-neg w-zero v-inf u-str t-str"},
		"desc":            {notes.OrderBy("n", firestore.Desc), "t-str u-str v-inf w-zero x-neg y-ninf z-nan"},
		"< 0":             {notes.Where("n", "<", 0), "y-ninf x-neg"},
		"< inf":           {notes.Where("n", "<", inf), "y-ninf x-neg w-zero"},
		"> -inf":          {notes.Where("n", ">", -inf), "x-neg w-zero v-inf"},
		"== inf":          {notes.Where("n", "==", inf), "v-inf"},
		"== string":       {notes.Where("n", "==", "Infinity"), "u-str"},
		"== nan":          {notes.Where("n", "==", nan), "z-nan"},
		"!= nan":          {notes.Where("n", "!=", nan), "y-ninf x-neg w-zero v-inf u-str t-str"},
		"in":              {notes.Where("n", "in", []any{inf, 0, "NaN"}).OrderBy("n", firestore.Asc), "w-zero v-inf t-str"},
		"in nan":          {notes.Where("n", "in", []any{nan, 0}), "w-zero"},
		"not-in nan":      {notes.Where("n", "not-in", []any{nan, "NaN"}).OrderBy("n", firestore.Asc), "z-nan y-ninf x-neg w-zero v-inf u-str"},
		"start at nan":    {asc.StartAt(nan).Limit(2), "z-nan y-ninf"},
		"start after nan": {asc.StartAfter(nan).Limit(2), "y-ninf x-neg"},
		"start after inf": {asc.StartAfter(inf), "u-str t-str"},
		"end at -inf":     {asc.EndAt(-inf), "z-nan y-ninf"},
		"end before inf":  {asc.EndBefore(inf), "z-nan y-ninf x-neg w-zero"},
	} {
		ds, err := q.q.Documents(ctx).GetAll()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if got := ids(ds); got != q.want {
			t.Errorf("%s: %s, want %s", name, got, q.want)
		}
	}

	// A listener orders changes in memory, and refills its window from the
	// last document's value.
	it := notes.Where("n", "!=", 5).OrderBy("n", firestore.Asc).Limit(2).Snapshots(ctx)
	defer it.Stop()
	next := func(want string) {
		t.Helper()
		for {
			snap, err := it.Next()
			if err != nil {
				t.Fatalf("want %s: %v", want, err)
			}
			ds, err := snap.Documents.GetAll()
			if err != nil {
				t.Fatal(err)
			}
			if ids(ds) == want {
				return
			}
		}
	}
	next("z-nan y-ninf")
	if _, err := c.Doc("notes/x-neg").Set(ctx, map[string]any{"n": nan}); err != nil {
		t.Fatal(err)
	}
	next("x-neg z-nan")
	if _, err := c.Doc("notes/x-neg").Set(ctx, map[string]any{"n": "NaN"}); err != nil {
		t.Fatal(err)
	}
	next("z-nan y-ninf")
	if _, err := c.Doc("notes/y-ninf").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	next("z-nan w-zero")

	// Whether a change belongs to the query depends on its type too.
	below := notes.Where("n", "<=", inf).OrderBy("n", firestore.Asc).Snapshots(ctx)
	defer below.Stop()
	it = below
	next("w-zero v-inf")
	if _, err := c.Doc("notes/a-ninf").Set(ctx, map[string]any{"n": -inf}); err != nil {
		t.Fatal(err)
	}
	next("a-ninf w-zero v-inf")
	if _, err := c.Doc("notes/w-zero").Set(ctx, map[string]any{"n": nan}); err != nil {
		t.Fatal(err)
	}
	next("a-ninf v-inf")
}
