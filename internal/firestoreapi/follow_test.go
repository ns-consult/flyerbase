package firestoreapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
)

type discard struct{ pb.Firestore_ListenServer }

func (discard) Send(*pb.ListenResponse) error { return nil }

// A gateway that ends every listener as soon as it has begun isn't asked
// again without a pause.
func TestFollowPausesBetweenShortRounds(t *testing.T) {
	for _, end := range []string{"expired", "reset", ""} {
		t.Run("ends with "+end, func(t *testing.T) {
			var rounds atomic.Int32
			rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rounds.Add(1)
				_, _ = fmt.Fprint(w, "id: 7\nevent: sync\ndata: {}\n\n")
				if end != "" {
					_, _ = fmt.Fprintf(w, "id: 7\nevent: %s\ndata: {}\n\n", end)
				}
			}))
			defer rt.Close()
			l := &listenStream{
				s:  &server{fb: &fbClient{rt: rt.URL, http: rt.Client()}},
				st: discard{}, targets: map[int32]context.CancelFunc{1: func() {}}, at: map[int32]uint64{},
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			l.follow(ctx, "projects/p/databases/(default)", 1, "notes/a", nil, false, nil, "7")
			// At most at 0, 50, 150, 350 and 750 ms.
			if n := rounds.Load(); n < 2 || n > 5 {
				t.Errorf("%d rounds in a second, want 2 to 5", n)
			}
		})
	}
}

func TestNextPause(t *testing.T) {
	var got []time.Duration
	var p time.Duration
	for range 9 {
		p = nextPause(p, time.Millisecond)
		got = append(got, p)
	}
	if got[0] != minPause || got[1] != 2*minPause || got[8] != maxPause {
		t.Errorf("pauses %v", got)
	}
	if p = nextPause(p, settledRound); p != 0 {
		t.Errorf("a wait of %v after a round that lasted", p)
	}
}
