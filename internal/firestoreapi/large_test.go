package firestoreapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The unchanged Go SDK creates a document of the largest size, changes it to
// another one, listens to it and deletes it. A larger one is refused as
// Firestore refuses it.
func TestLargestDocument(t *testing.T) {
	c := client(t, start(t))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	doc := c.Doc("cities/large")
	// Name, field name, and 32 bytes for the document: see
	// https://firebase.google.com/docs/firestore/storage-size.
	const largest = 1<<20 - (len("cities/large") + 1 + 16) - len("text") - 1 - 32 - 1
	fill := func(s string, n int) map[string]any {
		return map[string]any{"text": strings.Repeat(s, n/len(s)+1)[:n]}
	}
	a, b := fill("a \"quoted\" line\n", largest), fill("<b>é</b> ", largest)
	b["text"] = strings.ToValidUTF8(b["text"].(string), "x")
	if _, err := doc.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	it := doc.Snapshots(ctx)
	defer it.Stop()
	next := func(want map[string]any) {
		t.Helper()
		s, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if s.Data()["text"] != want["text"] {
			t.Fatal("the listener got another text")
		}
	}
	next(a)
	if _, err := doc.Set(ctx, b); err != nil {
		t.Fatal(err)
	}
	next(b)
	start := time.Now()
	_, err := doc.Set(ctx, fill("x", largest+1))
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "exceeds the maximum allowed size of 1048576 bytes") {
		t.Errorf("above the limit: %.300v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("refused after %s", d)
	}
	if _, err := doc.Delete(ctx); err != nil {
		t.Fatal(err)
	}
}
