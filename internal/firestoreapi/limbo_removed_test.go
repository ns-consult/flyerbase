package firestoreapi

import (
	"context"
	"slices"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

// The SDKs remove a limbo target after its refusal too. That isn't answered, as on
// Firestore: the target has ended already, and the SDKs count the answers. The
// removal of any other target is answered, also right after a refusal: an SDK
// that hasn't seen the refusal yet waits for it.
func TestRemovedAfterRefusal(t *testing.T) {
	s := start(t)
	c := client(t, s)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.Doc("notes/there").Set(ctx, map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	refused := ctx // the rules let nobody read without a token
	owner := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	limbo := map[string]string{"goog-listen-tags": "limbo-document"}

	for _, tc := range []struct {
		name     string
		ctx      context.Context
		id       int32
		labels   map[string]string
		answered bool
	}{
		{"refused limbo target", refused, 21, limbo, false},
		{"refused limbo target without a label", refused, 23, nil, false},
		{"refused listener", refused, 24, nil, true},
		{"limbo target", owner, 25, limbo, true},
		{"listener", owner, 26, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := g.Listen(tc.ctx)
			if err != nil {
				t.Fatal(err)
			}
			w := watch{t, st}
			send := func(r *pb.ListenRequest) {
				t.Helper()
				r.Database = testDB
				if err := st.Send(r); err != nil {
					t.Fatal(err)
				}
			}
			// Twice, as an id may come again.
			for range 2 {
				send(&pb.ListenRequest{Labels: tc.labels, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
					TargetId:   tc.id,
					TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{testDB + "/documents/notes/there"}}},
				}}})
				w.until(func(r *pb.ListenResponse) bool {
					if tc.ctx == owner {
						return isCurrent(r)
					}
					return codes.Code(r.GetTargetChange().GetCause().GetCode()) == codes.PermissionDenied //nolint:gosec // a gRPC code
				})
				send(&pb.ListenRequest{TargetChange: &pb.ListenRequest_RemoveTarget{RemoveTarget: tc.id}})
				// A target that was never there is answered, so what comes
				// before that is all that the removal above brought.
				const never = 98
				send(&pb.ListenRequest{TargetChange: &pb.ListenRequest_RemoveTarget{RemoveTarget: never}})
				answered := false
				w.until(func(r *pb.ListenResponse) bool {
					ch := r.GetTargetChange()
					if ch.GetTargetChangeType() != pb.TargetChange_REMOVE {
						return false
					}
					answered = answered || slices.Contains(ch.GetTargetIds(), tc.id)
					return slices.Contains(ch.GetTargetIds(), never)
				})
				if answered != tc.answered {
					t.Errorf("removal answered: %v, want %v", answered, tc.answered)
				}
			}
		})
	}
}
