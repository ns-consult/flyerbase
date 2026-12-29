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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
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
	faults.EachSeed(t, retrySeeds, 4*time.Second, retriedTransactionsUnderFailures)
}

// Seeds that found a bug (docs/consistency.md), and two more.
var retrySeeds = []uint64{
	1798020880277309935, // a transaction applied but reported as not committed
	1, 2,
}

func retriedTransactionsUnderFailures(t *testing.T, rng *rand.Rand, dur time.Duration) {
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
	matLog := &lastLines{n: 20}
	mctx, stopMat := context.WithCancel(ctx)
	matDone := make(chan struct{})
	go func() {
		defer close(matDone)
		_ = (&projection.Materializer{JS: admin, Scope: scope, Store: st, Gen: 1, Logger: slog.New(matLog)}).Run(mctx)
	}()
	t.Cleanup(func() { stopMat(); <-matDone })
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	proxies := faults.Proxies(t, c)
	_, js := faults.ConnectVia(t, proxies)
	// Few retries inside the log, so more commits end with an unknown
	// outcome for the runner to settle.
	l := &commitlog.Log{JS: js, Scope: scope, Timeout: 300 * time.Millisecond, Retries: 2}
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
	api := &API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default"}
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}

	start := post("alice", "private", false)
	start["title"], start["body"] = "0", 0.0
	for _, path := range []string{"posts/txn", "posts/blindinc"} {
		if _, err := api.Create(ctx, alice, path, start, ""); err != nil {
			t.Fatal(err)
		}
	}
	waitProjection(t, st, admin, matLog)

	var txnDone, blindDone, unsettled, reruns, repeats atomic.Int64
	// settle repeats req with its key until the outcome is known: done,
	// refused (a conflict or another definite error), or out of time.
	var attemptsMu sync.Mutex
	attempts := map[string][]string{} // transaction key -> each attempt's outcome
	settle := func(req CommitRequest) (bool, error) {
		deadline := time.Now().Add(90 * time.Second)
		for {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			began := time.Now()
			_, err := api.Commit(opCtx, alice, req)
			cancel()
			if len(req.Reads) > 0 {
				attemptsMu.Lock()
				attempts[req.IdempotencyKey] = append(attempts[req.IdempotencyKey], fmt.Sprintf("%s-%s %v", began.Format("15:04:05.000"), time.Now().Format("15:04:05.000"), err))
				attemptsMu.Unlock()
			}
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
	running := untilEnough(runCtx, 30*time.Second)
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
			for running(func() bool { return txnDone.Load() >= 10 && blindDone.Load() >= 10 }) {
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
					// As the SDKs do: read at least the version the commit
					// lost to, rather than the same stale one again while
					// the projection is behind, and back off a little.
					if vc := (*VersionConflict)(nil); !blind && errors.As(err, &vc) {
						seen = max(seen, vc.Version)
					}
					time.Sleep(time.Duration(r.IntN(10)) * time.Millisecond)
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
	duringFaults := txnDone.Load()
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
	t.Logf("%d transactions committed while faults ran", duringFaults)
	t.Logf("transactions: counter %d, %d committed, %d re-run after a conflict; blind increments: %v, %d committed; %d repeats to settle, %d never settled",
		n, txnDone.Load(), reruns.Load(), likes, blindDone.Load(), repeats.Load(), unsettled.Load())
	for _, e := range errs {
		t.Error(e)
	}
	if unsettled.Load() == 0 {
		if int64(n) != txnDone.Load() {
			t.Errorf("transaction counter is %d, but %d increments committed: some were applied twice or lost", n, txnDone.Load())
			explainTxnCounter(ctx, t, admin, alice, attempts)
		}
		if int64(likes) != blindDone.Load() {
			t.Errorf("blind counter is %v, but %d increments committed: some were applied twice or lost", likes, blindDone.Load())
		}
	}
	if txnDone.Load() < 10 || blindDone.Load() < 10 {
		t.Errorf("only %d transactions and %d blind increments committed; too few to prove anything", txnDone.Load(), blindDone.Load())
	}
}

// explainTxnCounter prints each transaction the log holds on posts/txn
// whose runner was not told it committed, with every attempt's outcome.
func explainTxnCounter(ctx context.Context, t *testing.T, js jetstream.JetStream, p Principal, attempts map[string][]string) {
	subj, err := scope.Document("posts/txn")
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.OrderedConsumer(ctx, scope.Stream(), jetstream.OrderedConsumerConfig{FilterSubjects: []string{subj}})
	if err != nil {
		t.Fatal(err)
	}
	byMsgID := map[string]string{}
	for key := range attempts {
		byMsgID[keyedMsgID(p, key, 0)] = key
	}
	info, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	last := info.CachedInfo().State.LastSeq
	for {
		m, err := cons.Next(jetstream.FetchMaxWait(2 * time.Second))
		if err != nil {
			t.Logf("reading posts/txn: %v", err)
			return
		}
		md, _ := m.Metadata()
		key, ok := byMsgID[m.Headers().Get(nats.MsgIdHdr)]
		if ok {
			tries := attempts[key]
			if len(tries) == 0 || !strings.HasSuffix(tries[len(tries)-1], " <nil>") {
				t.Logf("seq %d committed key %s, whose runner was not told so:", md.Sequence.Stream, key)
				for _, a := range tries {
					t.Logf("  attempt %s", a)
				}
			}
		}
		if md.Sequence.Stream >= last || md.NumPending == 0 {
			return
		}
	}
}
