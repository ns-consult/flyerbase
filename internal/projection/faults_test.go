package projection

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestMaterializerUnderFailures checks the projection's promises while its
// materializer crashes and restarts, its Postgres connections are cut or
// refused, its NATS connections are cut and the stream leader dies, all
// while writers append single events and atomic batches.
//
// Throughout, from consistent snapshots of the projection, it checks that
//   - the applied sequence never goes backwards;
//   - every acknowledged write at or below the applied sequence is visible
//     (what WaitFor and read-your-writes rely on);
//   - an atomic batch is visible whole or not at all.
//
// After the faults heal, the projection must equal the log: each document
// at its last event's version and data.
func TestMaterializerUnderFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("fault test")
	}
	faults.EachSeed(t, materializerSeeds, 4*time.Second, materializerUnderFailures)
}

// No seed has found a bug here yet.
var materializerSeeds = []uint64{1, 2, 3}

func materializerUnderFailures(t *testing.T, rng *rand.Rand, dur time.Duration) {
	direct := testenv.Postgres(t)
	ctx := context.Background()
	st := &Store{Pool: direct}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	pgProxy, faulty := proxiedPool(t, direct)

	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	l := &commitlog.Log{JS: admin, Scope: scope, Timeout: time.Second, Retries: 10}
	if err := l.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	natsProxies := faults.Proxies(t, c)

	runCtx, stop := context.WithTimeout(ctx, dur)
	defer stop()
	var healed atomic.Bool // set once the final checks are done

	// Writers.
	var mu sync.Mutex
	var acked []ackedWrite
	var batches [][]ackedWrite
	var wg sync.WaitGroup
	for w := range 3 {
		seed := rng.Uint64()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(w)))
			for runCtx.Err() == nil {
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if r.IntN(4) == 0 {
					ws := batchWrites(t, r, 3)
					seqs, err := l.AppendBatch(wctx, ws[0].Event.TransactionID, ws, nil)
					cancel()
					if err != nil {
						continue
					}
					var b []ackedWrite
					for i, wr := range ws {
						b = append(b, ackedWrite{path: wr.Path, seq: seqs[i], id: wr.Event.ID})
					}
					mu.Lock()
					acked = append(acked, b...)
					batches = append(batches, b)
					mu.Unlock()
					continue
				}
				path := fmt.Sprintf("posts/d%d", r.IntN(30))
				e := docEvent(t, path)
				seq, err := l.Append(wctx, path, commitlog.Any, e)
				cancel()
				if err != nil {
					continue
				}
				mu.Lock()
				acked = append(acked, ackedWrite{path: path, seq: seq, id: e.ID})
				mu.Unlock()
				time.Sleep(time.Duration(r.IntN(3)) * time.Millisecond)
			}
		}()
	}

	// Two materializers, as two flyerbase-data pods run them, each restarted
	// whenever it stops or is crashed.
	const pods = 2
	crash := make([]func(), pods)
	var crashMu sync.Mutex
	var matWG sync.WaitGroup
	for pod := range pods {
		_, mjs := faults.ConnectVia(t, natsProxies)
		matWG.Add(1)
		go func() {
			defer matWG.Done()
			for runCtx.Err() == nil || !healed.Load() {
				mctx, cancel := context.WithCancel(ctx)
				crashMu.Lock()
				crash[pod] = cancel
				crashMu.Unlock()
				m := &Materializer{JS: mjs, Scope: scope, Store: &Store{Pool: faulty}, Gen: 1, MaxBatch: 50,
					// Short, so a batch held back by a fault outlasts the wait.
					TxWait: 100 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)}
				if err := m.Run(mctx); err != nil {
					time.Sleep(50 * time.Millisecond)
				}
				cancel()
			}
		}()
	}
	crashMaterializer := func(pod int) {
		crashMu.Lock()
		defer crashMu.Unlock()
		if crash[pod] != nil {
			crash[pod]()
		}
	}

	// Observer: consistent snapshots of the projection.
	obsDone := make(chan struct{})
	var prevApplied uint64
	var snapshots int
	go func() {
		defer close(obsDone)
		for runCtx.Err() == nil {
			mu.Lock()
			ws := append([]ackedWrite(nil), acked...)
			bs := append([][]ackedWrite(nil), batches...)
			mu.Unlock()
			applied, docs, err := snapshot(ctx, direct)
			if err != nil {
				t.Errorf("snapshot: %v", err)
				return
			}
			snapshots++
			if applied < prevApplied {
				t.Errorf("applied sequence went back from %d to %d", prevApplied, applied)
			}
			prevApplied = applied
			checkSnapshot(t, applied, docs, ws, bs)
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Nemesis.
	pause := func(lo, hi int) {
		select {
		case <-runCtx.Done():
		case <-time.After(time.Duration(lo+rng.IntN(hi-lo)) * time.Millisecond):
		}
	}
	for runCtx.Err() == nil {
		pause(150, 500)
		switch rng.IntN(5) {
		case 0:
			pod := rng.IntN(pods)
			t.Logf("fault: materializer %d crashes", pod)
			crashMaterializer(pod)
		case 1:
			t.Log("fault: cut postgres connections")
			pgProxy.Cut()
		case 2:
			t.Log("fault: postgres unreachable")
			pgProxy.Down(true)
			pause(200, 1000)
			pgProxy.Down(false)
		case 3:
			t.Log("fault: cut nats connections")
			for _, p := range natsProxies {
				p.Cut()
			}
		case 4:
			if i := c.StreamLeader(ctx, admin, scope.Stream()); i >= 0 {
				t.Logf("fault: kill leader %s", c.Name(i))
				c.Kill(i)
				pause(300, 1200)
				c.Restart(i)
			}
		}
	}
	wg.Wait()
	<-obsDone

	// Heal and let the projection catch up.
	pgProxy.Down(false)
	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)
	s, err := admin.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WaitFor(ctx, info.State.LastSeq, 60*time.Second); err != nil {
		t.Fatalf("projection did not catch up to %d: %v", info.State.LastSeq, err)
	}
	healed.Store(true)
	for pod := range pods {
		crashMaterializer(pod)
	}
	matWG.Wait()

	applied, docs, err := snapshot(ctx, direct)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	checkSnapshot(t, applied, docs, acked, batches)
	// The projection is the log, folded.
	last := map[string]ackedWrite{}
	for _, w := range acked {
		if w.seq > last[w.path].seq {
			last[w.path] = w
		}
	}
	for path := range last {
		e, v, _, err := l.Latest(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		d, ok := docs[path]
		switch {
		case !ok:
			t.Errorf("%s is in the log at %d but not in the projection", path, v)
		case d.seq != v || d.id != e.ID:
			t.Errorf("%s: projection has %s at %d, log has %s at %d", path, d.id, d.seq, e.ID, v)
		}
	}
	t.Logf("%d acknowledged writes (%d batches), %d snapshots checked, applied %d", len(acked), len(batches), snapshots, applied)
	if len(acked) < 50 {
		t.Errorf("only %d writes were acknowledged; too little to prove anything", len(acked))
	}
}

type ackedWrite struct {
	path string
	seq  uint64
	id   string
}

type projected struct {
	seq uint64
	id  string
}

func docEvent(t *testing.T, path string) *event.Event {
	e, err := event.New(event.DocumentUpdated, "documents/"+path,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	// The data names the event, so the projection shows which write it has.
	e.Data = []byte(`{"new":{"id":"` + e.ID + `"}}`)
	return e
}

func batchWrites(t *testing.T, r *rand.Rand, n int) []commitlog.Write {
	tx := event.NewID()
	seen := map[string]bool{}
	var ws []commitlog.Write
	for len(ws) < n {
		path := fmt.Sprintf("posts/d%d", r.IntN(30))
		if seen[path] {
			continue
		}
		seen[path] = true
		e := docEvent(t, path)
		e.TransactionID, e.TransactionSize = tx, n
		ws = append(ws, commitlog.Write{Path: path, Expect: commitlog.Any, Event: e})
	}
	return ws
}

// snapshot reads the applied sequence and every document in one
// repeatable-read transaction, as a reader would see them at one moment.
func snapshot(ctx context.Context, pool *pgxpool.Pool) (uint64, map[string]projected, error) {
	var applied uint64
	docs := map[string]projected{}
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var a int64
		if err := tx.QueryRow(ctx, `SELECT applied FROM projection_generations WHERE gen = 1`).Scan(&a); err != nil {
			return err
		}
		applied = uint64(a)
		rows, err := tx.Query(ctx, `SELECT path, seq, data->>'id' FROM `+Table(1))
		if err != nil {
			return err
		}
		for rows.Next() {
			var path string
			var seq int64
			var id *string
			if err := rows.Scan(&path, &seq, &id); err != nil {
				return err
			}
			p := projected{seq: uint64(seq)}
			if id != nil {
				p.id = *id
			}
			docs[path] = p
		}
		return rows.Err()
	})
	return applied, docs, err
}

func checkSnapshot(t *testing.T, applied uint64, docs map[string]projected, acked []ackedWrite, batches [][]ackedWrite) {
	t.Helper()
	bad := 0
	for _, w := range acked {
		if w.seq <= applied && docs[w.path].seq < w.seq {
			bad++
			if bad <= 5 {
				t.Errorf("applied is %d but %s shows version %d, not the acknowledged write at %d", applied, w.path, docs[w.path].seq, w.seq)
			}
		}
	}
	for _, b := range batches {
		n := 0
		for _, w := range b {
			if docs[w.path].seq >= w.seq {
				n++
			}
		}
		if n != 0 && n != len(b) {
			bad++
			if bad <= 5 {
				t.Errorf("batch %v is partly visible: %d of %d writes", b, n, len(b))
			}
		}
	}
}

// proxiedPool opens a second pool on the same database and schema as pool,
// through a fault proxy.
func proxiedPool(t *testing.T, pool *pgxpool.Pool) (*faults.Proxy, *pgxpool.Pool) {
	t.Helper()
	cfg := pool.Config().Copy()
	cc := cfg.ConnConfig
	p := faults.NewProxy(t, net.JoinHostPort(cc.Host, strconv.Itoa(int(cc.Port))))
	host, port, err := net.SplitHostPort(p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(port)
	cc.Host, cc.Port = host, uint16(n)
	cc.Fallbacks, cc.TLSConfig = nil, nil // the proxy is local; skip TLS negotiation
	cc.ConnectTimeout = time.Second
	cfg.MaxConns = 4
	faulty, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(faulty.Close)
	return p, faulty
}
