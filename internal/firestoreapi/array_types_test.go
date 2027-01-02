package firestoreapi

import (
	"context"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

// A timestamp in a list stays one when something is added to the list or
// removed from it, whether that is a plain value or has a time itself.
func TestListsKeepTheirTimes(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	when := time.Date(2026, 12, 23, 1, 2, 3, 4000, time.UTC)
	entry := map[string]any{"text": "hello", "at": when}
	doc := c.Doc("notes/listtimes")
	if _, err := doc.Set(ctx, map[string]any{"log": []any{when, entry}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		change any
		want   []any
	}{
		{firestore.ArrayUnion("x"), []any{when, entry, "x"}},
		{firestore.ArrayUnion(map[string]any{"at": when}, entry), []any{when, entry, "x", map[string]any{"at": when}}},
		{firestore.ArrayRemove("x"), []any{when, entry, map[string]any{"at": when}}},
		{firestore.ArrayRemove(when), []any{entry, map[string]any{"at": when}}},
	} {
		if _, err := doc.Update(ctx, []firestore.Update{{Path: "log", Value: step.change}}); err != nil {
			t.Fatal(err)
		}
		snap, err := doc.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Data()["log"]; !reflect.DeepEqual(got, step.want) {
			t.Fatalf("log %v, want %v", got, step.want)
		}
	}
}
