package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestRetriedTransactionsUnderFailures runs increments the way Firestore's
// transaction runners do: read, commit, and on a conflict run the whole
// function again. A commit whose outcome is unknown (a timeout, a lost
// connection, a 504) is repeated with the same idempotency key until it
// settles, as the Firestore service does before it answers the SDK. Under
// the same faults as TestWritesUnderFailures, every increment that settled
// as committed is in the counter exactly once, and nothing else is: a
// runner that re-ran the function after an unknown outcome without the key
// would apply some twice.
//
// It does the same for blind increments (an increment transform, no
// precondition), where nothing else would catch a double apply.
func TestRetriedTransactionsUnderFailures(t *testing.T) {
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
	// Few retries inside the log, so more commits end with an unknown
	// outcome for the runner to settle.
	l := &commitlog.Log{JS: js, Scope: scope, Timeout: 300 * time.Millisecond, Retries: 2}
	api := &API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default"}
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}

	start := post("alice", "private", false)
	start["title"], start["body"] = "0", 0.0
	for _, path := range []string{"posts/txn", "posts/blindinc"} {
		if _, err := api.Create(ctx, alice, path, start, ""); err != nil {
			t.Fatal(err)
		}
	}

	var txnDone, blindDone, unsettled, reruns, repeats atomic.Int64
	// settle repeats req with its key until the outcome is known: done,
	// refused (a conflict or another definite error), or out of time.
	settle := func(req CommitRequest) (bool, error) {
		deadline := time.Now().Add(90 * time.Second)
		for {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := api.Commit(opCtx, alice, req)
			cancel()
			if err == nil {
				return true, nil
			}
			definite := errors.Is(err, ErrConflict) || errors.Is(err, ErrNotCommitted) || errors.Is(err, ErrBadInput) || errors.Is(err, ErrDenied)
			if definite {
				return false, err
			}
			if time.Now().After(deadline) {
				return false, err
			}
			repeats.Add(1)
			if os.Getenv("FLYERBASE_FAULTS_NO_KEY") != "" {
				req.IdempotencyKey = event.NewID() // what a runner without the key does
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	runCtx, stop := context.WithTimeout(ctx, dur)
	defer stop()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []string
	for w := range 5 {
		seed := rng.Uint64()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(w)))
			var seen uint64
			for runCtx.Err() == nil {
				var req CommitRequest
				blind := r.IntN(2) == 0
				if blind {
					req = CommitRequest{Writes: []BatchWrite{{Op: "update", Path: "posts/blindinc",
						Transforms: []Transform{{Field: "body", Op: TransformIncrement, Value: 1.0}}}}}
				} else {
					opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					d, err := api.Get(opCtx, alice, "posts/txn", seen)
					cancel()
					if err != nil {
						continue
					}
					seen = max(seen, d.Version)
					n, _ := strconv.Atoi(d.Data["title"].(string))
					req = CommitRequest{
						Reads:  []ReadVersion{{Path: "posts/txn", Version: d.Version}},
						Writes: []BatchWrite{{Op: "update", Path: "posts/txn", Data: map[string]any{"title": strconv.Itoa(n + 1)}, UpdateMask: []string{"title"}}},
					}
				}
				req.IdempotencyKey = event.NewID()
				ok, err := settle(req)
				switch {
				case ok && blind:
					blindDone.Add(1)
				case ok:
					txnDone.Add(1)
				case errors.Is(err, ErrConflict) || errors.Is(err, ErrNotCommitted):
					reruns.Add(1) // run the function again
				default:
					unsettled.Add(1)
					mu.Lock()
					if len(errs) < 10 {
						errs = append(errs, fmt.Sprintf("never settled: %v", err))
					}
					mu.Unlock()
				}
			}
		}()
	}
	nemesisDone := make(chan struct{})
	go func() { defer close(nemesisDone); apiNemesis(runCtx, t, rng, c, admin, proxies) }()
	<-nemesisDone
	for _, p := range proxies {
		p.Down(false)
	}
	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)
	wg.Wait()

	readLog := func(path string) map[string]any {
		e, _, _, err := (&commitlog.Log{JS: admin, Scope: scope}).Latest(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		var dd event.DocumentData
		if err := json.Unmarshal(e.Data, &dd); err != nil {
			t.Fatal(err)
		}
		return dd.New
	}
	n, _ := strconv.Atoi(readLog("posts/txn")["title"].(string))
	likes, _ := readLog("posts/blindinc")["body"].(float64)
	t.Logf("transactions: counter %d, %d committed, %d re-run after a conflict; blind increments: %v, %d committed; %d repeats to settle, %d never settled",
		n, txnDone.Load(), reruns.Load(), likes, blindDone.Load(), repeats.Load(), unsettled.Load())
	for _, e := range errs {
		t.Error(e)
	}
	if unsettled.Load() == 0 {
		if int64(n) != txnDone.Load() {
			t.Errorf("transaction counter is %d, but %d increments committed: some were applied twice or lost", n, txnDone.Load())
		}
		if int64(likes) != blindDone.Load() {
			t.Errorf("blind counter is %v, but %d increments committed: some were applied twice or lost", likes, blindDone.Load())
		}
	}
	if txnDone.Load() < 10 || blindDone.Load() < 10 {
		t.Errorf("only %d transactions and %d blind increments committed; too few to prove anything", txnDone.Load(), blindDone.Load())
	}
}
