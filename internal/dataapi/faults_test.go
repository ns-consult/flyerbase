package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestWritesUnderFailures drives the Data API the way apps do while the
// commit log's cluster fails (leader kills and step-downs, dropped acks, cut
// connections), and checks the guarantees apps build on:
//
//   - read-modify-write with If-Match never loses an increment: a shared
//     counter ends between the acknowledged increments and those plus the
//     ones whose outcome was unknown;
//   - If-Match with the version a client's own write returned succeeds when
//     nobody else writes the document (no spurious 409);
//   - a write without If-Match never fails with a conflict;
//   - a read-only transaction that claims a version the client has since
//     overwritten never commits.
func TestWritesUnderFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("fault test")
	}
	dur := faults.Duration(t, 8*time.Second)
	rng := faults.Rand(t)
	pool := testenv.Postgres(t)
	ctx := context.Background()
	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	if err := (&commitlog.Log{JS: admin, Scope: scope}).Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mctx, stopMat := context.WithCancel(ctx)
	matDone := make(chan struct{})
	go func() {
		defer close(matDone)
		_ = (&projection.Materializer{JS: admin, Scope: scope, Store: st, Gen: 1, Logger: slog.New(slog.DiscardHandler)}).Run(mctx)
	}()
	t.Cleanup(func() { stopMat(); <-matDone })

	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = projection.RulesLoader{Store: st, Collections: map[string]string{"Post": "posts"}}
	proxies := faults.Proxies(t, c)
	_, js := faults.ConnectVia(t, proxies)
	l := &commitlog.Log{JS: js, Scope: scope, Timeout: 500 * time.Millisecond, Retries: 6}
	api := &API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default"}
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}

	const workers = 5
	for _, path := range []string{"posts/counter", "posts/blind"} {
		if _, err := api.Create(ctx, alice, path, post("alice", "private", false), ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := range workers {
		if _, err := api.Create(ctx, alice, fmt.Sprintf("posts/own%d", i), post("alice", "private", false), ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := api.Update(ctx, alice, "posts/counter", map[string]any{"title": "0"}, nil, commitlog.Any, ""); err != nil {
		t.Fatal(err)
	}

	var acked, unknown, retries, spurious, blindConflicts, staleCommits atomic.Int64
	var mu sync.Mutex
	var errs []string
	report := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(errs) < 10 {
			errs = append(errs, fmt.Sprintf(format, args...))
		}
	}

	runCtx, stop := context.WithTimeout(ctx, dur)
	defer stop()
	var wg sync.WaitGroup
	for w := range workers {
		seed := rng.Uint64()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(w)))
			own := fmt.Sprintf("posts/own%d", w)
			var ownVersion uint64 // 0: unknown, look it up
			var seen uint64       // highest counter version this worker saw
			for runCtx.Err() == nil {
				opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				switch r.IntN(3) {
				case 0: // increment the shared counter: read, then If-Match
					d, err := api.Get(opCtx, alice, "posts/counter", seen)
					if err != nil {
						break
					}
					n, _ := strconv.Atoi(d.Data["title"].(string))
					res, err := api.Update(opCtx, alice, "posts/counter", map[string]any{"title": strconv.Itoa(n + 1)}, nil, d.Version, "")
					switch {
					case err == nil:
						acked.Add(1)
						seen = res.Version
						// The version read is now overwritten, by this very
						// write: a transaction that relied on it must fail.
						_, err := api.Commit(opCtx, alice, CommitRequest{Reads: []ReadVersion{{Path: "posts/counter", Version: d.Version}}})
						if err == nil {
							staleCommits.Add(1)
							report("read-only transaction at overwritten version %d (now %d): %v", d.Version, res.Version, err)
						}
					case errors.Is(err, ErrConflict):
						retries.Add(1)
					default:
						unknown.Add(1)
					}
				case 1: // a document only this worker writes, If-Match its own last version
					if ownVersion == 0 {
						_, v, _, err := l.Latest(opCtx, own)
						if err != nil {
							break
						}
						ownVersion = v
					}
					res, err := api.Update(opCtx, alice, own, map[string]any{"title": event.NewID()}, nil, ownVersion, "")
					switch {
					case err == nil:
						ownVersion = res.Version
					case errors.Is(err, ErrConflict):
						spurious.Add(1)
						report("If-Match %d on %s, which only this client writes: %v", ownVersion, own, err)
						ownVersion = 0
					default:
						ownVersion = 0 // it may have landed
					}
				case 2: // a write without If-Match
					_, err := api.Update(opCtx, alice, "posts/blind", map[string]any{"title": event.NewID()}, nil, commitlog.Any, "")
					if errors.Is(err, ErrConflict) {
						blindConflicts.Add(1)
						report("write without If-Match: %v", err)
					}
				}
				cancel()
			}
		}()
	}
	nemesisDone := make(chan struct{})
	go func() {
		defer close(nemesisDone)
		apiNemesis(runCtx, t, rng, c, admin, proxies)
	}()
	wg.Wait()
	<-nemesisDone

	for _, p := range proxies {
		p.DropReplies(false)
		p.Down(false)
	}
	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)

	e, _, _, err := l.Latest(ctx, "posts/counter")
	if err != nil {
		t.Fatal(err)
	}
	var dd event.DocumentData
	if err := json.Unmarshal(e.Data, &dd); err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(dd.New["title"].(string))
	t.Logf("counter %d: %d increments acknowledged, %d unknown, %d retried after a conflict; %d spurious If-Match conflicts, %d conflicts without If-Match, %d stale read-only commits",
		n, acked.Load(), unknown.Load(), retries.Load(), spurious.Load(), blindConflicts.Load(), staleCommits.Load())
	for _, e := range errs {
		t.Error(e)
	}
	if lo, hi := acked.Load(), acked.Load()+unknown.Load(); int64(n) < lo || int64(n) > hi {
		t.Errorf("counter is %d; with %d acknowledged and %d unknown increments it must be in [%d, %d]: increments were lost or doubled", n, lo, unknown.Load(), lo, hi)
	}
	if acked.Load() < 20 {
		t.Errorf("only %d increments were acknowledged; too little to prove anything", acked.Load())
	}
}

// apiNemesis injects one fault at a time until ctx is done.
func apiNemesis(ctx context.Context, t *testing.T, r *rand.Rand, c *faults.Cluster, admin jetstream.JetStream, ps []*faults.Proxy) {
	pause := func(lo, hi int) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(lo+r.IntN(hi-lo)) * time.Millisecond):
		}
	}
	stream := scope.Stream()
	for ctx.Err() == nil {
		pause(200, 600)
		switch r.IntN(4) {
		case 0:
			if l := c.StreamLeader(ctx, admin, stream); l >= 0 {
				t.Logf("fault: kill leader %s", c.Name(l))
				c.Kill(l)
				pause(300, 1500)
				c.Restart(l)
			}
		case 1:
			t.Log("fault: leader step-down")
			_ = faults.StepDown(admin.Conn(), stream)
		case 2:
			p := ps[r.IntN(len(ps))]
			t.Logf("fault: drop replies via %s", p.Addr())
			p.DropReplies(true)
			pause(200, 1000)
			p.Cut()
			p.DropReplies(false)
		case 3:
			t.Log("fault: cut all connections")
			for _, p := range ps {
				p.Cut()
			}
		}
	}
}
