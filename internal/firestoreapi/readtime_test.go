package firestoreapi

import (
	"context"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/metadata"
)

// A Listen stream's read time is one point in the log for all its current
// targets: never past one's own position (its last resume token), and with a
// write to one document only, the idle target's progress brings the read
// time up to the write at once (the test gateway's heartbeat is an hour).
func TestListenReadTimeAcrossTargets(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, d := range []string{"notes/x", "notes/y"} {
		if _, err := c.Doc(d).Set(ctx, map[string]any{"n": 0}); err != nil {
			t.Fatal(err)
		}
	}
	g := grpcClient(t, s)
	st, err := g.Listen(metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner")))
	if err != nil {
		t.Fatal(err)
	}
	db := "projects/" + testProject + "/databases/(default)"
	for id, d := range map[int32]string{1: "notes/x", 2: "notes/y"} {
		err := st.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
			TargetId:   id,
			TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{db + "/documents/" + d}}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	at := map[int32]uint64{}
	var readAt, changed uint64 // the last document change's version
	// recv reads until done holds after a read time, checking every read
	// time against the current targets' positions.
	recv := func(done func() bool) {
		t.Helper()
		for {
			r, err := st.Recv()
			if err != nil {
				t.Fatalf("read time %d, targets %v: %v", readAt, at, err)
			}
			if d := r.GetDocumentChange().GetDocument(); d != nil {
				changed = timeVersion(d.GetUpdateTime())
			}
			tc := r.GetTargetChange()
			if tc == nil {
				continue
			}
			if len(tc.GetTargetIds()) == 0 && tc.GetReadTime() != nil {
				readAt = timeVersion(tc.GetReadTime())
				for id, p := range at {
					if readAt > p {
						t.Fatalf("read time %d past target %d at %d", readAt, id, p)
					}
				}
				if done() {
					return
				}
				continue
			}
			for _, id := range tc.GetTargetIds() {
				if len(tc.GetResumeToken()) > 0 {
					at[id] = mustSeq(t, tc.GetResumeToken())
				}
			}
		}
	}
	recv(func() bool { return len(at) == 2 && readAt >= min(at[1], at[2]) })
	for i := 1; i <= 3; i++ {
		before := changed
		if _, err := c.Doc("notes/x").Set(ctx, map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
		recv(func() bool { return changed > before && readAt >= changed })
	}
}
