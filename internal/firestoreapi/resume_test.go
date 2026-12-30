package firestoreapi

import (
	"context"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// watch is one raw Listen stream with one target.
type watch struct {
	t  *testing.T
	st pb.Firestore_ListenClient
}

func listenTo(ctx context.Context, t *testing.T, g pb.FirestoreClient, doc string, token []byte) watch {
	t.Helper()
	return watchTarget(ctx, t, g, &pb.Target{
		TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{testDB + "/documents/" + doc}}},
		ResumeType: &pb.Target_ResumeToken{ResumeToken: token},
	})
}

// listenToFirst listens to the first ten documents of a collection.
func listenToFirst(ctx context.Context, t *testing.T, g pb.FirestoreClient, coll string, token []byte) watch {
	t.Helper()
	return watchTarget(ctx, t, g, &pb.Target{
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{Parent: testDB + "/documents",
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From:  []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
				Limit: wrapperspb.Int32(10),
			}}}},
		ResumeType: &pb.Target_ResumeToken{ResumeToken: token},
	})
}

const testDB = "projects/" + testProject + "/databases/(default)"

func watchTarget(ctx context.Context, t *testing.T, g pb.FirestoreClient, target *pb.Target) watch {
	t.Helper()
	st, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target.TargetId = 1
	if err := st.Send(&pb.ListenRequest{Database: testDB, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: target}}); err != nil {
		t.Fatal(err)
	}
	return watch{t, st}
}

// until reads responses until one satisfies ok, and returns those read.
func (w watch) until(ok func(*pb.ListenResponse) bool) []*pb.ListenResponse {
	w.t.Helper()
	var got []*pb.ListenResponse
	for {
		r, err := w.st.Recv()
		if err != nil {
			w.t.Fatalf("after %v: %v", got, err)
		}
		got = append(got, r)
		if ok(r) {
			return got
		}
	}
}

func mustSeq(t *testing.T, tok []byte) uint64 {
	t.Helper()
	n, ok := eventSeq(string(tok))
	if !ok {
		t.Fatalf("token %q is not a position", tok)
	}
	return n
}

func isCurrent(r *pb.ListenResponse) bool {
	return r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_CURRENT
}

func kinds(rs []*pb.ListenResponse) (resets, docs int) {
	for _, r := range rs {
		if r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_RESET {
			resets++
		}
		if r.GetDocumentChange() != nil {
			docs++
		}
	}
	return resets, docs
}

// A query target added with a resume token continues from it: with nothing
// missed it is current at once, with no reset and no documents resent
// (the test gateway's heartbeat is an hour, so this needs the gateway's
// sync on resume); a missed write arrives as a change; every change moves
// the token on; and a token the gateway can't read starts over.
func TestListenResumeTokens(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := c.Doc("notes/r").Set(ctx, map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	g := grpcClient(t, s)
	owner := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))

	first, cancelFirst := context.WithCancel(owner)
	w := listenToFirst(first, t, g, "notes", nil)
	// The document comes in the snapshot, or after it as a change if the
	// projection lags; either way a token follows once it is current.
	var tok []byte
	gotDoc, current := false, false
	w.until(func(r *pb.ListenResponse) bool {
		if r.GetDocumentChange() != nil {
			gotDoc = true
		}
		tc := r.GetTargetChange()
		if isCurrent(r) {
			current = true
			if len(tc.GetResumeToken()) == 0 {
				t.Fatal("CURRENT carried no resume token")
			}
		}
		if len(tc.GetResumeToken()) > 0 {
			tok = tc.GetResumeToken()
		}
		return gotDoc && current && tok != nil && (isCurrent(r) || len(tc.GetResumeToken()) > 0)
	})
	cancelFirst()

	// Nothing missed.
	second, cancelSecond := context.WithCancel(owner)
	w = listenToFirst(second, t, g, "notes", tok)
	rs := w.until(isCurrent)
	if r, d := kinds(rs); r != 0 || d != 0 {
		t.Fatalf("resume with nothing missed: %d resets, %d documents: %v", r, d, rs)
	}
	// A write while listening moves the token on.
	if _, err := c.Doc("notes/r").Set(ctx, map[string]any{"n": 2}); err != nil {
		t.Fatal(err)
	}
	rs = w.until(func(r *pb.ListenResponse) bool {
		tc := r.GetTargetChange()
		return tc.GetTargetChangeType() == pb.TargetChange_NO_CHANGE && len(tc.GetTargetIds()) == 1 && len(tc.GetResumeToken()) > 0
	})
	tok2 := rs[len(rs)-1].GetTargetChange().GetResumeToken()
	if string(tok2) == string(tok) {
		t.Fatalf("token did not move: %s", tok2)
	}
	cancelSecond()

	// A write missed while away arrives on resume.
	if _, err := c.Doc("notes/r").Set(ctx, map[string]any{"n": 3}); err != nil {
		t.Fatal(err)
	}
	third, cancelThird := context.WithCancel(owner)
	w = listenToFirst(third, t, g, "notes", tok2)
	// If the projection has not applied it yet, the gateway resumes with
	// nothing to replay: the target is current at once, at the token, and
	// the write follows as a change. Otherwise it comes in a snapshot,
	// before CURRENT. Either way both arrive.
	gotDoc, current = false, false
	w.until(func(r *pb.ListenResponse) bool {
		if r.GetDocumentChange().GetDocument().GetFields()["n"].GetIntegerValue() == 3 {
			gotDoc = true
		}
		if isCurrent(r) {
			current = true
			if rt := r.GetTargetChange().GetReadTime(); rt != nil && timeVersion(rt) < timeVersion(versionTime(mustSeq(t, tok2))) {
				t.Fatalf("CURRENT at %v, before the token %s", rt.AsTime(), tok2)
			}
		}
		return gotDoc && current
	})
	cancelThird()

	// A token from elsewhere: a fresh view, after a reset.
	w = listenToFirst(owner, t, g, "notes", []byte("not-a-token"))
	rs = w.until(isCurrent)
	if r, d := kinds(rs); r != 1 || d != 1 {
		t.Fatalf("bad token: %d resets, %d documents: %v", r, d, rs)
	}
}

// A document target starts over with the document also when nothing was missed:
// the SDK keeps the token of a document that it has dropped from its cache.
func TestListenResumeDocument(t *testing.T) {
	s := start(t)
	c := client(t, s)
	if _, err := c.Doc("notes/r").Set(t.Context(), map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Doc("notes/r").Get(t.Context()); err != nil {
		t.Fatal(err)
	}
	g := grpcClient(t, s)
	owner := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("authorization", "Bearer owner"))
	rs := listenTo(owner, t, g, "notes/r", nil).until(isCurrent)
	tok := rs[len(rs)-1].GetTargetChange().GetResumeToken()
	rs = listenTo(owner, t, g, "notes/r", tok).until(isCurrent)
	if r, d := kinds(rs); r != 1 || d != 1 {
		t.Fatalf("resumed at %q: %d resets, %d documents: %v", tok, r, d, rs)
	}
}
