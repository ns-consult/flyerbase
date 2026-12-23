package firestoreapi

import (
	"context"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

// A listened query with an end cursor holds only the documents before it,
// as they move across it, with and without a limit.
func TestListenEndCursor(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	coll := c.Collection("cities")
	for id, n := range map[string]int{"a": 1, "b": 2, "c": 3, "d": 4} {
		if _, err := coll.Doc(id).Set(ctx, map[string]any{"n": n}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		q    firestore.Query
		want [][]string // the snapshots after each step below
	}{
		{"endAt", coll.OrderBy("n", firestore.Asc).EndAt(2),
			[][]string{{"a", "b"}, {"b"}, {"e", "b"}, {"e", "c", "b"}}},
		{"endBefore with limit", coll.OrderBy("n", firestore.Asc).EndBefore(3).Limit(2),
			[][]string{{"a", "b"}, {"b"}, {"e", "b"}, {"e", "c"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for id, n := range map[string]int{"a": 1, "b": 2, "c": 3} {
				if _, err := coll.Doc(id).Set(ctx, map[string]any{"n": n}); err != nil {
					t.Fatal(err)
				}
			}
			_, _ = coll.Doc("e").Delete(ctx)
			it := tc.q.Snapshots(ctx)
			defer it.Stop()
			steps := []func(){
				func() {},
				func() { _, _ = coll.Doc("a").Set(ctx, map[string]any{"n": 9}) },   // moves past the end
				func() { _, _ = coll.Doc("e").Set(ctx, map[string]any{"n": 0}) },   // comes in before it
				func() { _, _ = coll.Doc("c").Set(ctx, map[string]any{"n": 1.5}) }, // moves in from past it
			}
			for i, step := range steps {
				step()
				want := tc.want[i]
				for {
					snap, err := it.Next()
					if err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
					docs, err := snap.Documents.GetAll()
					if err != nil {
						t.Fatal(err)
					}
					var got []string
					for _, d := range docs {
						got = append(got, d.Ref.ID)
					}
					if slices.Equal(got, want) {
						break
					}
					for _, id := range got {
						if id == "d" {
							t.Fatalf("step %d: %v holds d, past the end", i, got)
						}
					}
				}
			}
		})
	}
}
