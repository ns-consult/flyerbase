package firestoreapi

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

// A document without fields exists: listeners report it, and one whose last
// field goes stays in its queries (#558).
func TestListenEmptyDocument(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ref := c.Doc("notes/empty")
	doc := ref.Snapshots(ctx)
	defer doc.Stop()
	coll := c.Collection("notes").Snapshots(ctx)
	defer coll.Stop()
	// next checks the next snapshot of each listener: the document's number
	// of fields, or -1 when it is missing.
	next := func(want int) {
		t.Helper()
		d, err := doc.Next()
		if err != nil {
			t.Fatal(err)
		}
		if d.Exists() != (want >= 0) || len(d.Data()) != max(want, 0) {
			t.Fatalf("document: exists %v with %v, want %d fields", d.Exists(), d.Data(), want)
		}
		q, err := coll.Next()
		if err != nil {
			t.Fatal(err)
		}
		if q.Size != min(want+1, 1) {
			t.Fatalf("query: %d documents, want %d fields in one", q.Size, want)
		}
	}
	next(-1)
	for _, data := range []map[string]any{{}, {"a": 1}, {}} {
		if _, err := ref.Set(ctx, data); err != nil {
			t.Fatal(err)
		}
		next(len(data))
	}
	if _, err := ref.Update(ctx, []firestore.Update{{Path: "a", Value: 1}, {Path: "b", Value: 2}}); err != nil {
		t.Fatal(err)
	}
	next(2)
	if _, err := ref.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	next(-1)
}
