package firestoreapi

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// When a stream's token runs out, the stream ends, so that the SDK opens
// another with a new token and goes on with its listeners there. Removing
// the target would end the app's listener. A token that was never good
// fails the target, with the reason.
func TestListenTokenRunsOut(t *testing.T) {
	var old atomic.Bool
	asked := make(chan string, 10)
	rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("Authorization")
		if tok == "Bearer bad" || (tok == "Bearer first" && old.Load()) {
			http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
			return
		}
		asked <- tok + " " + r.Header.Get("Last-Event-ID")
		_, _ = fmt.Fprint(w, "id: 7\nevent: snapshot\ndata: {\"documents\":[],\"readAt\":7}\n\n")
		if tok == "Bearer first" {
			old.Store(true)
			_, _ = fmt.Fprint(w, "id: 7\nevent: expired\ndata: {}\n\n")
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(rt.Close)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	New(Config{Flyerbase: rt.URL}).Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	c := grpcClient(t, stack{grpcAddr: lis.Addr().String()})
	as := func(tok string) watch {
		return listenTo(metadata.NewOutgoingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+tok)), t, c, "notes/n", nil)
	}

	w := as("first")
	w.until(isCurrent)
	for {
		r, err := w.st.Recv()
		if err != nil {
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("the stream ended with %v", err)
			}
			break
		}
		if r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_REMOVE {
			t.Fatalf("the listener fails for good: %v", r)
		}
	}
	if got := <-asked; got != "Bearer first " {
		t.Fatalf("the gateway was asked with %q", got)
	}
	as("second").until(isCurrent)

	last := as("bad").until(func(r *pb.ListenResponse) bool {
		return r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_REMOVE
	})
	if got := codes.Code(last[len(last)-1].GetTargetChange().GetCause().GetCode()); got != codes.Unauthenticated {
		t.Fatalf("a bad token fails the target with %v", got)
	}
}
