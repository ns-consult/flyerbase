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

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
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
	faults.EachSeed(t, writesSeeds, 4*time.Second, writesUnderFailures)
}

// Seeds that found a bug (docs/consistency.md), and one more.
var writesSeeds = []uint64{
	1798003321340682534, // an unknown outcome reported as a conflict
	1798004458537291388, // half a transaction visible after a slow delivery
	1798016772322577024, // reads that waited out their deadline after a lost reply
	1,
}

func writesUnderFailures(t *testing.T, rng *rand.Rand, dur time.Duration) {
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
	l := &commitlog.Log{JS: js, Scope: scope, Timeout: 500 * time.Millisecond, Retries: 6}
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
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
	waitProjection(t, st, admin, matLog)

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

	// What each worker did, for a run that makes too little progress.
	type workerLog struct {
		mu    sync.Mutex
		ops   map[string]int    // step: how often it was done
		fails map[string]int    // step: how often it failed
		last  map[string]string // step: its last error
		now   string            // the step under way, and since when
	}
	logs := make([]*workerLog, workers)
	for i := range logs {
		logs[i] = &workerLog{ops: map[string]int{}, fails: map[string]int{}, last: map[string]string{}}
	}
	step := func(w int, name string) func(error) {
		wl := logs[w]
		wl.mu.Lock()
		wl.now = name + " since " + time.Now().Format("15:04:05.000")
		wl.mu.Unlock()
		return func(err error) {
			wl.mu.Lock()
			defer wl.mu.Unlock()
			wl.ops[name]++
			wl.now = ""
			if err != nil {
				wl.fails[name]++
				wl.last[name] = time.Now().Format("15:04:05.000 ") + err.Error()
			}
		}
	}

	var gapMu sync.Mutex
	lastAck, maxGap, gapFrom := time.Now(), time.Duration(0), time.Time{}

	runCtx, stop := context.WithTimeout(ctx, dur)
	defer stop()
	running := untilEnough(runCtx, 30*time.Second)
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
			for running(func() bool { return acked.Load() >= 20 }) {
				opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				switch r.IntN(3) {
				case 0: // increment the shared counter: read, then If-Match
					done := step(w, "get counter")
					d, err := api.Get(opCtx, alice, "posts/counter", seen)
					done(err)
					if err != nil {
						break
					}
					n, _ := strconv.Atoi(d.Data["title"].(string))
					done = step(w, "increment")
					res, err := api.Update(opCtx, alice, "posts/counter", map[string]any{"title": strconv.Itoa(n + 1)}, nil, d.Version, "")
					done(err)
					switch {
					case err == nil:
						acked.Add(1)
						seen = res.Version
						gapMu.Lock()
						if now := time.Now(); now.Sub(lastAck) > maxGap {
							maxGap, gapFrom = now.Sub(lastAck), lastAck
						}
						lastAck = time.Now()
						gapMu.Unlock()
						// The version read is now overwritten, by this very
						// write: a transaction that relied on it must fail.
						_, err := api.Commit(opCtx, alice, CommitRequest{Reads: []ReadVersion{{Path: "posts/counter", Version: d.Version}}})
						if err == nil {
							staleCommits.Add(1)
							report("read-only transaction at overwritten version %d (now %d): %v", d.Version, res.Version, err)
						}
					case errors.Is(err, ErrConflict):
						retries.Add(1)
						if vc := (*VersionConflict)(nil); errors.As(err, &vc) {
							seen = max(seen, vc.Version) // as the SDKs' transactions do
						}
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
					done := step(w, "own write")
					res, err := api.Update(opCtx, alice, own, map[string]any{"title": event.NewID()}, nil, ownVersion, "")
					done(err)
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
					done := step(w, "blind write")
					_, err := api.Update(opCtx, alice, "posts/blind", map[string]any{"title": event.NewID()}, nil, commitlog.Any, "")
					done(err)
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
	gapMu.Lock()
	if d := time.Since(lastAck); d > maxGap {
		maxGap, gapFrom = d, lastAck
	}
	t.Logf("longest stretch without an acknowledged increment: %s, from %s", maxGap.Round(time.Millisecond), gapFrom.Format("15:04:05.000"))
	gapMu.Unlock()
	if acked.Load() < 20 || os.Getenv("FLYERBASE_FAULTS_VERBOSE") != "" {
		if acked.Load() < 20 {
			t.Errorf("only %d increments were acknowledged; too little to prove anything", acked.Load())
		}
		applied, _ := st.Applied(ctx, 1)
		head, _ := (&commitlog.Log{JS: admin, Scope: scope}).Head(ctx)
		t.Logf("projection applied %d of log head %d", applied, head)
		for _, line := range matLog.lines() {
			t.Logf("materializer: %s", line)
		}
		for i, wl := range logs {
			wl.mu.Lock()
			t.Logf("worker %d: done %v, failed %v, now %q", i, wl.ops, wl.fails, wl.now)
			for name, e := range wl.last {
				t.Logf("worker %d: last %s error: %s", i, name, e)
			}
			wl.mu.Unlock()
		}
	}
}

// untilEnough returns a loop condition for workers: true while faults run
// (until runCtx ends), and after that until enough says so, for at most
// grace. Reads come from the projection, so a run whose faults kept it
// behind the log the whole time commits little until they stop. Once they
// stop, writes must get through again.
func untilEnough(runCtx context.Context, grace time.Duration) func(enough func() bool) bool {
	end, _ := runCtx.Deadline()
	end = end.Add(grace)
	return func(enough func() bool) bool {
		return runCtx.Err() == nil || (!enough() && time.Now().Before(end))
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
				t.Logf("%s fault: kill leader %s", time.Now().Format("15:04:05.000"), c.Name(l))
				c.Kill(l)
				pause(300, 1500)
				c.Restart(l)
				t.Logf("%s restarted %s", time.Now().Format("15:04:05.000"), c.Name(l))
			}
		case 1:
			t.Logf("%s fault: leader step-down", time.Now().Format("15:04:05.000"))
			_ = faults.StepDown(admin.Conn(), stream)
		case 2:
			p := ps[r.IntN(len(ps))]
			t.Logf("%s fault: drop replies via %s", time.Now().Format("15:04:05.000"), p.Addr())
			p.DropReplies(true)
			pause(200, 1000)
			p.Cut()
			p.DropReplies(false)
		case 3:
			t.Logf("%s fault: cut all connections", time.Now().Format("15:04:05.000"))
			for _, p := range ps {
				p.Cut()
			}
		}
	}
}

// lastLines is a slog handler that keeps the last n records, to show what
// the materializer said when a run goes wrong.
type lastLines struct {
	mu  sync.Mutex
	n   int
	buf []string
}

func (h *lastLines) Enabled(context.Context, slog.Level) bool { return true }

func (h *lastLines) Handle(_ context.Context, r slog.Record) error {
	line := r.Time.Format("15:04:05.000 ") + r.Level.String() + " " + r.Message
	r.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buf = append(h.buf, line)
	if len(h.buf) > h.n {
		h.buf = h.buf[len(h.buf)-h.n:]
	}
	return nil
}

func (h *lastLines) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *lastLines) WithGroup(string) slog.Handler      { return h }

func (h *lastLines) lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.buf...)
}

// waitProjection waits, before any fault, until the projection has applied
// everything in the log, so a run measures the system under faults rather
// than a materializer still starting up on a loaded machine.
func waitProjection(t *testing.T, st *projection.Store, js jetstream.JetStream, matLog *lastLines) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for {
		head, herr := (&commitlog.Log{JS: js, Scope: scope}).Head(ctx)
		applied, aerr := st.Applied(ctx, 1)
		if herr == nil && aerr == nil && applied >= head {
			return
		}
		if time.Now().After(deadline) {
			for _, line := range matLog.lines() {
				t.Logf("materializer: %s", line)
			}
			t.Fatalf("before any fault, the projection applied %d of log head %d in 30s (%v, %v)", applied, head, herr, aerr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
