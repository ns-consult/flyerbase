package firestoreapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// fill writes n documents d0000, d0001 and so on, and waits until queries
// have them.
func fill(ctx context.Context, t *testing.T, s stack, c *firestore.Client, coll string, n int) {
	t.Helper()
	for i := 0; i < n; i += 500 {
		b := c.Batch() //nolint:staticcheck // one commit, so the seeding is quick
		for j := i; j < min(i+500, n); j++ {
			b.Set(c.Collection(coll).Doc(fmt.Sprintf("d%04d", j)), map[string]any{"n": j})
		}
		if _, err := b.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for got := 0; got < n; time.Sleep(20 * time.Millisecond) {
		if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM documents").Scan(&got); err != nil {
			t.Fatal(err)
		}
	}
}

// A listener on a query without a limit has every match, however many pages
// that is, and follows all of them.
func TestListenEveryMatch(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const total = 2500
	fill(ctx, t, s, c, "notes", total)

	coll := c.Collection("notes")
	it := coll.OrderBy("n", firestore.Asc).Snapshots(ctx)
	defer it.Stop()
	next := func() *firestore.QuerySnapshot {
		t.Helper()
		snap, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	if snap := next(); snap.Size != total {
		t.Fatalf("first snapshot has %d documents, want %d", snap.Size, total)
	}
	for _, step := range []struct {
		do       func() error
		kind     firestore.DocumentChangeKind
		id       string
		old, now int
		size     int
	}{
		{func() error { _, err := coll.Doc("d2400").Set(ctx, map[string]any{"n": 2400, "x": 1}); return err }, firestore.DocumentModified, "d2400", 2400, 2400, total},
		{func() error { _, err := coll.Doc("d2300").Set(ctx, map[string]any{"n": -1}); return err }, firestore.DocumentModified, "d2300", 2300, 0, total},
		{func() error { _, err := coll.Doc("d2200").Delete(ctx); return err }, firestore.DocumentRemoved, "d2200", 2201, -1, total - 1},
		{func() error { _, err := coll.Doc("new").Set(ctx, map[string]any{"n": 1999.5}); return err }, firestore.DocumentAdded, "new", -1, 2001, total},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		snap := next()
		if len(snap.Changes) != 1 || snap.Size != step.size {
			t.Fatalf("%s: %d changes, %d documents", step.id, len(snap.Changes), snap.Size)
		}
		if ch := snap.Changes[0]; ch.Kind != step.kind || ch.Doc.Ref.ID != step.id || ch.OldIndex != step.old || ch.NewIndex != step.now {
			t.Fatalf("%s: got %+v", step.id, ch)
		}
	}
}

// watchAll opens a raw Listen stream on every document of a collection.
func watchAll(ctx context.Context, t *testing.T, g pb.FirestoreClient, coll string, token []byte) watch {
	t.Helper()
	st, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	db := "projects/" + testProject + "/databases/(default)"
	if err := st.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
		TargetId: 1,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{Parent: db + "/documents", QueryType: &pb.Target_QueryTarget_StructuredQuery{
			StructuredQuery: &pb.StructuredQuery{From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}}}}}},
		ResumeType: &pb.Target_ResumeToken{ResumeToken: token},
	}}}); err != nil {
		t.Fatal(err)
	}
	return watch{t, st}
}

// An SDK that comes back with a token from when a target held only its
// first 1000 documents gets all of them. One with a newer token doesn't.
func TestListenOldTokenStartsOver(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fill(ctx, t, s, c, "notes", 3)
	g := grpcClient(t, s)
	owner := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	rs := watchAll(owner, t, g, "notes", nil).until(isCurrent)
	tok := rs[len(rs)-1].GetTargetChange().GetResumeToken()
	old, ok := strings.CutPrefix(string(tok), "all:")
	if !ok {
		t.Fatalf("token %q", tok)
	}
	if r, d := kinds(watchAll(owner, t, g, "notes", tok).until(isCurrent)); r != 0 || d != 0 {
		t.Errorf("newer token: %d resets, %d documents", r, d)
	}
	if r, d := kinds(watchAll(owner, t, g, "notes", []byte(old)).until(isCurrent)); r != 1 || d != 3 {
		t.Errorf("old token: %d resets, %d documents, want 1 and 3", r, d)
	}
}

// Past the most a listener holds it ends with an error that says so, when
// it opens and when a write brings it there.
func TestListenTooMany(t *testing.T) {
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, maxDocuments: 5})
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fill(ctx, t, s, c, "notes", 5)
	coll := c.Collection("notes")
	refused := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "5") {
			t.Fatalf("%s: got %v", what, err)
		}
	}
	first := func(q firestore.Query) (int, error) {
		it := q.Snapshots(ctx)
		defer it.Stop()
		snap, err := it.Next()
		if err != nil {
			return 0, err
		}
		return snap.Size, nil
	}

	it := coll.Snapshots(ctx)
	defer it.Stop()
	if snap, err := it.Next(); err != nil || snap.Size != 5 {
		t.Fatalf("at the most: %v, %v", snap, err)
	}
	if _, err := coll.Doc("sixth").Set(ctx, map[string]any{"n": 6}); err != nil {
		t.Fatal(err)
	}
	snap, err := it.Next()
	if err == nil {
		t.Fatalf("a sixth document: a snapshot of %d", snap.Size)
	}
	refused("a sixth document", err)
	_, err = first(coll.Query)
	refused("six from the start", err)
	if n, err := first(coll.Limit(5)); err != nil || n != 5 {
		t.Fatalf("limit 5: %d, %v", n, err)
	}
}

// A limit above a page is served up to the most a listener holds, and
// refused with that number past it.
func TestListenLimitAboveAPage(t *testing.T) {
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, maxDocuments: 1200})
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fill(ctx, t, s, c, "notes", 1300)
	q := c.Collection("notes").OrderBy("n", firestore.Asc)
	it := q.Limit(1100).Snapshots(ctx)
	defer it.Stop()
	if snap, err := it.Next(); err != nil || snap.Size != 1100 {
		t.Fatalf("limit 1100: %v, %v", snap, err)
	}
	// One leaves, and the next in order takes its place.
	if _, err := c.Doc("notes/d0000").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := it.Next()
	if err != nil {
		t.Fatal(err)
	}
	if docs, _ := snap.Documents.GetAll(); len(docs) != 1100 || docs[1099].Ref.ID != "d1100" {
		t.Fatalf("after a delete: %d documents", len(docs))
	}
	over := q.Limit(1201).Snapshots(ctx)
	defer over.Stop()
	if _, err := over.Next(); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "1200") {
		t.Fatalf("limit 1201: %v", err)
	}
}

// Changes to documents whose order value is an array, which only the
// database orders, reach a listener too.
func TestListenOrderedByArrays(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	coll := c.Collection("notes")
	set := func(id string, n int, a ...int) {
		t.Helper()
		if _, err := coll.Doc(id).Set(ctx, map[string]any{"n": n, "a": a}); err != nil {
			t.Fatal(err)
		}
	}
	set("one", 1, 1)
	set("two", 1, 2)
	for name, q := range map[string]firestore.Query{"no limit": coll.OrderBy("a", firestore.Asc), "limit": coll.OrderBy("a", firestore.Asc).Limit(10)} {
		t.Run(name, func(t *testing.T) {
			set("one", 1, 1)
			it := q.Snapshots(ctx)
			defer it.Stop()
			if snap, err := it.Next(); err != nil || snap.Size != 2 {
				t.Fatalf("%v, %v", snap, err)
			}
			set("one", 7, 3)
			nctx, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			got := make(chan string, 1)
			go func() {
				snap, err := it.Next()
				if err != nil {
					got <- err.Error()
					return
				}
				docs, _ := snap.Documents.GetAll()
				got <- fmt.Sprint(len(docs), docs[len(docs)-1].Ref.ID, docs[len(docs)-1].Data()["n"])
			}()
			select {
			case g := <-got:
				if want := fmt.Sprint(2, "one", 7); g != want {
					t.Fatalf("got %s, want %s", g, want)
				}
			case <-nctx.Done():
				t.Fatal("the change never came")
			}
		})
	}
}

// A gateway from before documents=all would leave documents out: the
// service waits for a newer one.
func TestListenOlderGateway(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "id: 1\nevent: snapshot\ndata: {}\n\n")
	}))
	defer old.Close()
	c := &fbClient{rt: old.URL, http: old.Client()}
	events := 0
	fn := func(sseEvent) error { events++; return nil }
	if err := c.listen(t.Context(), "", "", &fbQuery{Collection: "notes"}, "", fn); !errors.Is(err, errReconnect) || events != 0 {
		t.Errorf("no limit: %v, %d events", err, events)
	}
	if err := c.listen(t.Context(), "", "", &fbQuery{Collection: "notes", Limit: 10}, "", fn); err != nil || events != 1 {
		t.Errorf("limit 10: %v, %d events", err, events)
	}
}
