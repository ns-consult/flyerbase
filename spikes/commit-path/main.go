// Command commit-path is the phase 0 spike for issue #8: the Flyerbase write
// path on NATS JetStream, with optimistic concurrency per document and a
// materializer into Postgres.
//
// Modes:
//
//	bench     closed-loop writers, report commit and commit-to-readable latency
//	conflict  two writers race on the same version; exactly one must win
//	failover  bench while the stream leader and the materializer are killed
//	rebuild   replay the stream from sequence 1 into a new projection and compare
//
// See README.md for how to run it and the results.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	streamName = "FB_ACME_DEV_DB_DEFAULT"
	subjPrefix = "fb.acme.dev.db.default.doc."
)

var (
	mode     = flag.String("mode", "bench", "bench | conflict | failover | rebuild")
	natsURL  = flag.String("nats", "nats://127.0.0.1:4222,nats://127.0.0.1:4223,nats://127.0.0.1:4224", "NATS servers")
	pgURL    = flag.String("pg", "postgres://postgres:pg@localhost/fb", "Postgres URL")
	writers  = flag.Int("writers", 16, "concurrent writers")
	docs     = flag.Int("docs", 1000, "documents per writer")
	duration = flag.Duration("duration", 20*time.Second, "how long writers run")
	replicas = flag.Int("replicas", 3, "stream replicas")
	rate     = flag.Int("rate", 0, "target writes per second across all writers; 0 = as fast as possible")
	reset    = flag.Bool("reset", true, "recreate the stream and tables first")
)

// Event is a trimmed CloudEvent; the full envelope is issue #10.
type Event struct {
	ID          string         `json:"id"`
	Type        string         `json:"type"`
	Source      string         `json:"source"`
	Subject     string         `json:"subject"`
	Time        time.Time      `json:"time"`
	AuthID      string         `json:"authid"`
	Correlation string         `json:"correlationid"`
	Data        map[string]any `json:"data"`
}

// timings joins writer-side and materializer-side clocks by stream sequence.
type timings struct {
	mu      sync.Mutex
	start   map[uint64]time.Time
	commit  []time.Duration
	visible []time.Duration
}

func newTimings() *timings { return &timings{start: map[uint64]time.Time{}} }

func (t *timings) committed(seq uint64, start time.Time, d time.Duration) {
	t.mu.Lock()
	t.start[seq] = start
	t.commit = append(t.commit, d)
	t.mu.Unlock()
}

func (t *timings) applied(seqs []uint64, at time.Time) {
	t.mu.Lock()
	for _, s := range seqs {
		if st, ok := t.start[s]; ok {
			t.visible = append(t.visible, at.Sub(st))
			delete(t.start, s)
		}
	}
	t.mu.Unlock()
}

func main() {
	flag.Parse()
	ctx := context.Background()

	nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1), nats.ReconnectWait(100*time.Millisecond))
	must(err)
	defer nc.Close()
	js, err := jetstream.New(nc)
	must(err)
	pool, err := pgxpool.New(ctx, *pgURL)
	must(err)
	defer pool.Close()

	if *reset {
		setup(ctx, js, pool)
	}
	switch *mode {
	case "bench":
		runBench(ctx, js, pool, false)
	case "failover":
		runBench(ctx, js, pool, true)
	case "conflict":
		runConflict(ctx, js)
	case "rebuild":
		runRebuild(ctx, js, pool)
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
}

func setup(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool) {
	_ = js.DeleteStream(ctx, streamName)
	_, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name:       streamName,
		Subjects:   []string{subjPrefix + ">"},
		Storage:    jetstream.FileStorage,
		Replicas:   *replicas,
		Duplicates: 2 * time.Minute, // dedupe window for retried publishes
		// Per-subject history is the document's version history. Keep it all;
		// trimming to the latest only would make the log a key-value store.
		MaxMsgsPerSubject: -1,
	})
	must(err)
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS documents, documents_gen2, materializer_state;
		CREATE TABLE documents (
			path text PRIMARY KEY,
			data jsonb,
			seq  bigint NOT NULL,
			deleted boolean NOT NULL DEFAULT false
		);
		CREATE TABLE materializer_state (name text PRIMARY KEY, applied bigint NOT NULL);`)
	must(err)
}

// ---------------------------------------------------------------- writers

type writerStats struct {
	ok, conflicts, retries, errs, dupAcks atomic.Int64
	acked                                 sync.Map // event id -> seq, for the no-loss check
}

func runBench(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool, chaos bool) {
	tm := newTimings()
	st := &writerStats{}

	mctx, stopMat := context.WithCancel(ctx)
	matDone := startMaterializer(mctx, js, pool, "documents", "materializer", tm)

	wctx, stop := context.WithTimeout(ctx, *duration)
	defer stop()
	var wg sync.WaitGroup
	for w := range *writers {
		wg.Add(1)
		go func() { defer wg.Done(); writer(wctx, js, w, st, tm) }()
	}

	if chaos {
		go chaosMonkey(ctx, js, pool, tm, &stopMat, &matDone)
	}
	t0 := time.Now()
	wg.Wait()
	elapsed := time.Since(t0)

	// Wait for the projection to catch up, then verify.
	waitCaughtUp(ctx, js, pool, "materializer", 60*time.Second)
	stopMat()
	<-matDone

	fmt.Printf("\nmode=%s writers=%d rate=%d replicas=%d duration=%s\n", *mode, *writers, *rate, *replicas, elapsed.Round(time.Millisecond))
	fmt.Printf("writes ok=%d (%.0f/s) conflicts=%d retries=%d duplicate-acks=%d errors=%d\n",
		st.ok.Load(), float64(st.ok.Load())/elapsed.Seconds(), st.conflicts.Load(), st.retries.Load(), st.dupAcks.Load(), st.errs.Load())
	report("commit (append acked)", tm.commit)
	report("commit to readable in Postgres", tm.visible)
	verify(ctx, js, pool, st)
}

// writer owns a disjoint set of documents, so conflicts here only come from
// lost acks being retried. Real contention is the conflict mode.
func writer(ctx context.Context, js jetstream.JetStream, w int, st *writerStats, tm *timings) {
	version := make(map[int]uint64) // doc -> last seq this writer saw acked
	var tick *time.Ticker
	if *rate > 0 {
		tick = time.NewTicker(time.Duration(float64(time.Second) * float64(*writers) / float64(*rate)))
		defer tick.Stop()
	}
	for ctx.Err() == nil {
		if tick != nil {
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
		d := rand.IntN(*docs)
		path := fmt.Sprintf("posts.w%d-d%d", w, d)
		ev := Event{
			ID: nats.NewInbox()[7:], Type: "dev.flyerbase.document.v1.written",
			Source:  "//flyerbase/projects/acme/envs/dev/databases/default",
			Subject: "documents/" + strings.ReplaceAll(path, ".", "/"), Time: time.Now().UTC(),
			AuthID: fmt.Sprintf("user-%d", w), Correlation: "bench",
			Data: map[string]any{"new": map[string]any{"title": "hello", "n": rand.Int(), "ownerId": fmt.Sprintf("user-%d", w)}},
		}
		body, _ := json.Marshal(ev)
		start := time.Now()
		seq, dup, err := appendWithRetry(ctx, js, subjPrefix+path, body, ev.ID, version[d], st)
		switch {
		case err == nil:
			version[d] = seq
			st.ok.Add(1)
			if dup {
				st.dupAcks.Add(1)
			}
			st.acked.Store(ev.ID, seq)
			tm.committed(seq, start, time.Since(start))
		case isWrongSeq(err):
			// Someone (or our own lost-ack attempt) moved the doc on: re-read.
			st.conflicts.Add(1)
			if m, gerr := lastFor(ctx, js, subjPrefix+path); gerr == nil {
				version[d] = m
			} else {
				version[d] = 0
			}
		default:
			st.errs.Add(1)
		}
	}
}

// appendWithRetry publishes with an expected per-subject sequence and a
// message id. Retries reuse the id, so a publish that committed but whose ack
// was lost comes back as a duplicate ack instead of a second event.
func appendWithRetry(ctx context.Context, js jetstream.JetStream, subj string, body []byte, id string, expect uint64, st *writerStats) (uint64, bool, error) {
	var lastErr error
	for attempt := range 50 {
		if attempt > 0 {
			st.retries.Add(1)
			time.Sleep(time.Duration(min(attempt*50, 500)) * time.Millisecond)
		}
		// Not derived from ctx: a publish in flight when the run ends must
		// still get its ack, or the no-loss check counts it as missing.
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ack, err := js.Publish(pctx, subj, body,
			jetstream.WithMsgID(id),
			jetstream.WithExpectLastSequencePerSubject(expect))
		cancel()
		if err == nil {
			return ack.Sequence, ack.Duplicate, nil
		}
		if isWrongSeq(err) {
			// Did our own earlier attempt land? Then this is success.
			if attempt > 0 {
				if m, gerr := js.(interface {
					Stream(context.Context, string) (jetstream.Stream, error)
				}).Stream(ctx, streamName); gerr == nil {
					if raw, gerr := m.GetLastMsgForSubject(ctx, subj); gerr == nil && raw.Header.Get(nats.MsgIdHdr) == id {
						return raw.Sequence, true, nil
					}
				}
			}
			return 0, false, err
		}
		lastErr = err
	}
	return 0, false, lastErr
}

func isWrongSeq(err error) bool {
	var apiErr *jetstream.APIError
	// 10071 is the stream-wide check; 10164 is the per-subject check
	// (Nats-Expected-Last-Subject-Sequence), which is the one we use.
	return errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == 10164)
}

func lastFor(ctx context.Context, js jetstream.JetStream, subj string) (uint64, error) {
	s, err := js.Stream(ctx, streamName)
	if err != nil {
		return 0, err
	}
	m, err := s.GetLastMsgForSubject(ctx, subj)
	if err != nil {
		return 0, err
	}
	return m.Sequence, nil
}

// ------------------------------------------------------------ materializer

// startMaterializer runs a durable pull consumer that applies events to a
// projection table in batches. Each batch is one Postgres transaction that
// also records the applied sequence; acks go out only after commit, so a
// crash replays at most one batch, and the seq guard makes replays no-ops.
func startMaterializer(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool, table, durable string, tm *timings) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		cons, err := js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
			Durable:       durable,
			AckPolicy:     jetstream.AckAllPolicy,
			DeliverPolicy: jetstream.DeliverAllPolicy,
			MaxAckPending: 20000,
			AckWait:       30 * time.Second,
		})
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("materializer: %v", err)
			}
			return
		}
		// One multi-row upsert per batch; the seq guard makes replays no-ops.
		// DISTINCT ON keeps only the newest event per document in the batch.
		upsert := fmt.Sprintf(`INSERT INTO %s (path, data, seq)
			SELECT DISTINCT ON (path) path, data, seq
			FROM unnest($1::text[], $2::jsonb[], $3::bigint[]) AS t(path, data, seq)
			ORDER BY path, seq DESC
			ON CONFLICT (path) DO UPDATE SET data = excluded.data, seq = excluded.seq
			WHERE %s.seq < excluded.seq`, table, table)

		in := make(chan jetstream.Msg, 8192)
		cc, err := cons.Consume(func(m jetstream.Msg) { in <- m },
			jetstream.PullMaxMessages(4096))
		if err != nil {
			log.Printf("materializer: %v", err)
			return
		}
		defer cc.Stop()

		for ctx.Err() == nil {
			// Block for the first message, then take whatever else is queued.
			var msgs []jetstream.Msg
			select {
			case m := <-in:
				msgs = append(msgs, m)
			case <-ctx.Done():
				return
			}
		drain:
			for len(msgs) < 2000 {
				select {
				case m := <-in:
					msgs = append(msgs, m)
				default:
					break drain
				}
			}
			paths := make([]string, 0, len(msgs))
			datas := make([]string, 0, len(msgs))
			seqs := make([]int64, 0, len(msgs))
			var last uint64
			for _, m := range msgs {
				md, err := m.Metadata()
				if err != nil {
					continue
				}
				var ev Event
				if json.Unmarshal(m.Data(), &ev) != nil {
					continue
				}
				data, _ := json.Marshal(ev.Data["new"])
				paths = append(paths, strings.TrimPrefix(m.Subject(), subjPrefix))
				datas = append(datas, string(data))
				seqs = append(seqs, int64(md.Sequence.Stream))
				last = max(last, md.Sequence.Stream)
			}
			var pb pgx.Batch
			pb.Queue(upsert, paths, datas, seqs)
			pb.Queue(`INSERT INTO materializer_state (name, applied) VALUES ($1, $2)
				ON CONFLICT (name) DO UPDATE SET applied = GREATEST(materializer_state.applied, excluded.applied)`, durable, int64(last))
			if err := applyBatch(ctx, pool, &pb); err != nil {
				// Not acked: JetStream redelivers after AckWait. Nak to retry now.
				for _, m := range msgs {
					_ = m.Nak()
				}
				continue
			}
			if tm != nil {
				u := make([]uint64, len(seqs))
				for i, q := range seqs {
					u[i] = uint64(q)
				}
				tm.applied(u, time.Now())
			}
			_ = msgs[len(msgs)-1].Ack() // AckAll: acks the whole batch
		}
	}()
	return done
}

func applyBatch(ctx context.Context, pool *pgxpool.Pool, pb *pgx.Batch) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	if err := tx.SendBatch(ctx, pb).Close(); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func waitCaughtUp(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool, durable string, limit time.Duration) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		s, err := js.Stream(ctx, streamName)
		if err == nil {
			info, err := s.Info(ctx)
			if err == nil {
				var applied int64
				_ = pool.QueryRow(ctx, `SELECT coalesce(max(applied),0) FROM materializer_state WHERE name=$1`, durable).Scan(&applied)
				if uint64(applied) >= info.State.LastSeq {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Printf("WARNING: materializer did not catch up within %s", limit)
}

// ---------------------------------------------------------------- checks

func verify(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool, st *writerStats) {
	s, err := js.Stream(ctx, streamName)
	must(err)
	info, err := s.Info(ctx)
	must(err)

	acked := 0
	st.acked.Range(func(_, _ any) bool { acked++; return true })
	fmt.Printf("stream messages=%d acked unique events=%d -> %s\n", info.State.Msgs, acked,
		verdict(info.State.Msgs == uint64(acked), "no lost or duplicated events", "MISMATCH"))

	// Every document in Postgres must sit at the last sequence for its subject.
	rows, err := pool.Query(ctx, `SELECT path, seq FROM documents`)
	must(err)
	proj := map[string]uint64{}
	for rows.Next() {
		var p string
		var q int64
		must(rows.Scan(&p, &q))
		proj[p] = uint64(q)
	}
	rows.Close()
	bad := 0
	for p, q := range proj {
		m, err := s.GetLastMsgForSubject(ctx, subjPrefix+p)
		if err != nil || m.Sequence != q {
			bad++
		}
	}
	subjects := len(info.State.Subjects)
	if subjects == 0 {
		subjects = int(info.State.NumSubjects)
	}
	fmt.Printf("projection docs=%d stream subjects=%d stale docs=%d -> %s\n", len(proj), subjects, bad,
		verdict(bad == 0 && len(proj) == subjects, "projection matches the log", "MISMATCH"))
}

func runConflict(ctx context.Context, js jetstream.JetStream) {
	rounds, bothWon, noneWon := 1000, 0, 0
	for r := range rounds {
		subj := fmt.Sprintf("%sposts.race-%d", subjPrefix, r)
		ack, err := js.Publish(ctx, subj, []byte(`{"v":0}`))
		must(err)
		var wins atomic.Int32
		var wg sync.WaitGroup
		for w := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := js.Publish(ctx, subj, []byte(fmt.Sprintf(`{"writer":%d}`, w)),
					jetstream.WithExpectLastSequencePerSubject(ack.Sequence))
				if err == nil {
					wins.Add(1)
				} else if !isWrongSeq(err) {
					log.Printf("unexpected error: %v", err)
				}
			}()
		}
		wg.Wait()
		switch wins.Load() {
		case 2:
			bothWon++
		case 0:
			noneWon++
		}
	}
	fmt.Printf("conflict rounds=%d both-won=%d none-won=%d -> %s\n", rounds, bothWon, noneWon,
		verdict(bothWon == 0 && noneWon == 0, "exactly one writer wins every race", "FAILED"))
}

func runRebuild(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool) {
	// Fill the log first, with the normal materializer.
	*duration = 10 * time.Second
	runBench(ctx, js, pool, false)

	_, err := pool.Exec(ctx, `CREATE TABLE documents_gen2 (LIKE documents INCLUDING ALL)`)
	must(err)
	s, _ := js.Stream(ctx, streamName)
	info, _ := s.Info(ctx)
	t0 := time.Now()
	mctx, stop := context.WithCancel(ctx)
	done := startMaterializer(mctx, js, pool, "documents_gen2", "gen2", nil)
	waitCaughtUp(ctx, js, pool, "gen2", 5*time.Minute)
	took := time.Since(t0)
	stop()
	<-done
	var a, b string
	must(pool.QueryRow(ctx, `SELECT md5(string_agg(path||seq||data::text, ',' ORDER BY path)) FROM documents`).Scan(&a))
	must(pool.QueryRow(ctx, `SELECT md5(string_agg(path||seq||data::text, ',' ORDER BY path)) FROM documents_gen2`).Scan(&b))
	fmt.Printf("rebuild events=%d took=%s (%.0f events/s) -> %s\n", info.State.Msgs, took.Round(time.Millisecond),
		float64(info.State.Msgs)/took.Seconds(), verdict(a == b, "generation 2 identical to generation 1", "MISMATCH"))
}

// ---------------------------------------------------------------- chaos

// chaosMonkey kills the stream leader at 1/3 of the run and restarts it at
// 2/3; it also kills the materializer at 1/2 and restarts it 2 s later.
func chaosMonkey(ctx context.Context, js jetstream.JetStream, pool *pgxpool.Pool, tm *timings, stopMat *context.CancelFunc, matDone *chan struct{}) {
	d := *duration
	time.Sleep(d / 3)
	s, err := js.Stream(ctx, streamName)
	if err != nil {
		log.Printf("chaos: %v", err)
		return
	}
	info, err := s.Info(ctx)
	if err != nil || info.Cluster == nil {
		log.Printf("chaos: no cluster info: %v", err)
		return
	}
	leader := info.Cluster.Leader
	n := strings.TrimPrefix(leader, "n")
	log.Printf("chaos: kill -9 stream leader %s", leader)
	t0 := time.Now()
	if out, err := exec.Command("./cluster.sh", "kill", n).CombinedOutput(); err != nil {
		log.Printf("chaos: kill failed: %v %s", err, out)
	}
	go func() {
		for {
			i, err := s.Info(ctx)
			if err == nil && i.Cluster != nil && i.Cluster.Leader != "" && i.Cluster.Leader != leader {
				log.Printf("chaos: new leader %s after %s", i.Cluster.Leader, time.Since(t0).Round(time.Millisecond))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	time.Sleep(d/2 - d/3)
	log.Printf("chaos: stop materializer")
	(*stopMat)()
	<-*matDone
	time.Sleep(2 * time.Second)
	mctx, cancel := context.WithCancel(ctx)
	*stopMat = cancel
	*matDone = startMaterializer(mctx, js, pool, "documents", "materializer", tm)
	log.Printf("chaos: materializer restarted")

	time.Sleep(2*d/3 - d/2 - 2*time.Second)
	log.Printf("chaos: restart %s", leader)
	_ = exec.Command("./cluster.sh", "restart", n).Start()
}

// ---------------------------------------------------------------- helpers

func report(name string, ds []time.Duration) {
	if len(ds) == 0 {
		fmt.Printf("%-32s no samples\n", name)
		return
	}
	slices.Sort(ds)
	p := func(q float64) time.Duration { return ds[min(len(ds)-1, int(q*float64(len(ds))))] }
	fmt.Printf("%-32s n=%d p50=%s p90=%s p99=%s p99.9=%s max=%s\n", name, len(ds),
		r(p(.5)), r(p(.9)), r(p(.99)), r(p(.999)), r(ds[len(ds)-1]))
}

func r(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 2, 64) + "ms"
}

func verdict(ok bool, good, bad string) string {
	if ok {
		return "OK: " + good
	}
	return bad
}

func must(err error) {
	if err != nil {
		log.Output(2, err.Error())
		os.Exit(1)
	}
}
