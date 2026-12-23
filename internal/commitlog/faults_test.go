package commitlog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
)

// TestAppendUnderFailures is a Jepsen-style check of the commit log's
// promises while the cluster fails: a three-node JetStream cluster has its
// stream leader killed and stepped down, and clients have connections cut
// and acks swallowed, while concurrent clients write a few contended
// documents with compare-and-set.
//
// After the faults heal it checks that
//   - every acknowledged append is in the log, at the version it was
//     acknowledged with, exactly once;
//   - no append reported as a conflict is in the log;
//   - no event is in the log twice (retries after a lost ack are deduped);
//   - the history of appends and log reads is linearizable as a per-document
//     compare-and-set register (faults.RegisterModel).
//
// FLYERBASE_FAULTS_DURATION makes it a soak; FLYERBASE_FAULTS_SEED replays a
// fault schedule.
func TestAppendUnderFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("fault test")
	}
	faults.EachSeed(t, appendSeeds, 4*time.Second, appendUnderFailures)
}

// No seed has found a bug here yet.
var appendSeeds = []uint64{1, 2, 3}

func appendUnderFailures(t *testing.T, rng *rand.Rand, dur time.Duration) {
	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	ctx := context.Background()
	setup := &Log{JS: admin, Scope: scope}
	if err := setup.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	proxies := faults.Proxies(t, c)

	const clients = 6
	docs := []string{"posts/a", "posts/b", "posts/c"}
	h := faults.NewHistory()
	written := map[string]*faults.Op{}       // event id -> its append
	var replicaReads []faults.RegisterOutput // reads any replica answered
	var mu sync.Mutex

	runCtx, stop := context.WithTimeout(ctx, dur)
	defer stop()
	var wg sync.WaitGroup
	for id := range clients {
		_, js := faults.ConnectVia(t, shuffled(rng, proxies))
		l := &Log{JS: js, Scope: scope, Timeout: 500 * time.Millisecond, Retries: 6}
		seed := rng.Uint64()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(id)))
			for runCtx.Err() == nil {
				doc := docs[r.IntN(len(docs))]
				// Read the current version from the log, as the Data API does
				// before a read-modify-write: half the time from any replica
				// (Current, may trail), half from the leader (Latest, must be
				// linearizable).
				leader := r.IntN(2) == 0
				var rd *faults.Op
				if leader {
					rd = h.Invoke(id, faults.RegisterInput{Key: doc, Read: true})
				}
				rctx, cancel := context.WithTimeout(ctx, time.Second)
				read := l.Current
				if leader {
					read = l.Latest
				}
				e, v, _, err := read(rctx, doc)
				cancel()
				if err != nil {
					if rd != nil {
						rd.Fail()
					}
					continue
				}
				val := ""
				if e != nil {
					val = e.ID
				}
				if rd != nil {
					rd.Ok(faults.RegisterOutput{Version: v, Value: val})
				} else {
					mu.Lock()
					replicaReads = append(replicaReads, faults.RegisterOutput{Version: v, Value: val})
					mu.Unlock()
				}

				expect := v
				if r.IntN(10) == 0 {
					expect = Any
				}
				ev := newEvent(t, doc)
				in := faults.RegisterInput{Key: doc, Expect: expect, Value: ev.ID}
				if expect == Any {
					in.Expect = faults.AnyVersion
				}
				op := h.Invoke(id, in)
				mu.Lock()
				written[ev.ID] = op
				mu.Unlock()
				actx, cancel := context.WithTimeout(ctx, 5*time.Second)
				seq, err := l.Append(actx, doc, expect, ev)
				cancel()
				switch {
				case err == nil:
					op.Ok(faults.RegisterOutput{Version: seq})
				case errors.Is(err, ErrConflict):
					op.Ok(faults.RegisterOutput{Conflict: true})
				default:
					op.Indeterminate()
				}
			}
		}()
	}

	faultsDone := make(chan struct{})
	go func() {
		defer close(faultsDone)
		nemesis(runCtx, t, rng, c, admin, proxies)
	}()
	wg.Wait()
	<-faultsDone

	// Heal: every node up, every proxy passing, the stream settled.
	for _, p := range proxies {
		p.DropReplies(false)
		p.Down(false)
	}
	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)

	inLog := readLog(t, admin, scope.Stream())
	var acked, conflicts, unknown int
	for id, op := range written {
		seqs := inLog[id]
		if len(seqs) > 1 {
			t.Errorf("event %s is in the log %d times (seqs %v)", id, len(seqs), seqs)
		}
		switch {
		case op.Unknown:
			unknown++
			if len(seqs) == 0 {
				op.Resolve(false, nil)
			} else {
				op.Resolve(true, faults.RegisterOutput{Version: seqs[0].seq})
			}
		case op.Output.(faults.RegisterOutput).Conflict:
			conflicts++
			if len(seqs) > 0 {
				t.Errorf("append of %s was reported as a conflict but is in the log at %d", id, seqs[0].seq)
			}
		default:
			acked++
			want := op.Output.(faults.RegisterOutput).Version
			if len(seqs) == 0 {
				t.Errorf("acknowledged append of %s at %d is not in the log", id, want)
			} else if seqs[0].seq != want {
				t.Errorf("append of %s was acknowledged at %d but is in the log at %d", id, want, seqs[0].seq)
			}
		}
	}
	checkChains(t, written, inLog)
	// A replica may trail, but must never show a version that was not
	// written, or the wrong event at a version.
	for _, rd := range replicaReads {
		if rd.Version == 0 {
			continue
		}
		if es := inLog[rd.Value]; len(es) == 0 || es[0].seq != rd.Version {
			t.Errorf("a replica read %s at version %d, which the log does not have", rd.Value, rd.Version)
		}
	}
	t.Logf("%d appends: %d acknowledged, %d conflicts, %d unknown; %d events in the log", len(written), acked, conflicts, unknown, len(inLog))
	if acked < 20 {
		t.Errorf("only %d appends were acknowledged; the workload made too little progress to prove anything", acked)
	}
	h.Linearizable(t, faults.RegisterModel, time.Minute)
}

func newEvent(t *testing.T, doc string) *event.Event {
	e, err := event.New(event.DocumentUpdated, "documents/"+doc,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": 1}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func shuffled(r *rand.Rand, ps []*faults.Proxy) []*faults.Proxy {
	out := append([]*faults.Proxy(nil), ps...)
	r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// nemesis injects one fault at a time until ctx is done, keeping a quorum of
// the cluster up throughout.
func nemesis(ctx context.Context, t *testing.T, r *rand.Rand, c *faults.Cluster, admin jetstream.JetStream, ps []*faults.Proxy) {
	pause := func(lo, hi int) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Duration(lo+r.IntN(hi-lo)) * time.Millisecond):
			return true
		}
	}
	stream := scope.Stream()
	for pause(200, 600) {
		switch f := r.IntN(5); f {
		case 0: // kill the stream leader, bring it back later
			if l := c.StreamLeader(ctx, admin, stream); l >= 0 {
				t.Logf("fault: kill leader %s", c.Name(l))
				c.Kill(l)
				pause(300, 1500)
				c.Restart(l)
			}
		case 1: // leader steps down
			t.Log("fault: leader step-down")
			_ = faults.StepDown(adminConn(admin), stream)
		case 2: // acks lost: the server applies, the client never hears
			p := ps[r.IntN(len(ps))]
			t.Logf("fault: drop replies via %s", p.Addr())
			p.DropReplies(true)
			pause(200, 1000)
			p.Cut()
			p.DropReplies(false)
		case 3: // every client connection drops at once
			t.Log("fault: cut all connections")
			for _, p := range ps {
				p.Cut()
			}
		case 4: // kill a follower
			l := c.StreamLeader(ctx, admin, stream)
			i := r.IntN(c.Size())
			if i != l {
				t.Logf("fault: kill follower %s", c.Name(i))
				c.Kill(i)
				pause(300, 1500)
				c.Restart(i)
			}
		}
	}
}

func adminConn(js jetstream.JetStream) *nats.Conn { return js.Conn() }

type logEntry struct {
	seq  uint64
	subj string
}

// readLog returns where each event id is in the stream.
func readLog(t *testing.T, js jetstream.JetStream, stream string) map[string][]logEntry {
	t.Helper()
	ctx := context.Background()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]logEntry{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && info.State.Msgs > 0; seq++ {
		m, err := s.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			t.Fatalf("get %d: %v", seq, err)
		}
		id := m.Header.Get(nats.MsgIdHdr)
		if id == "" {
			t.Fatalf("message %d has no id", seq)
		}
		out[id] = append(out[id], logEntry{seq: seq, subj: m.Subject})
	}
	if len(out) == 0 {
		t.Fatal(fmt.Errorf("log %s is empty", stream))
	}
	return out
}

// checkChains replays each document's log in order: every compare-and-set
// append in it must have expected the version just before it, or two
// writers both won from the same version and one update was lost.
func checkChains(t *testing.T, written map[string]*faults.Op, inLog map[string][]logEntry) {
	t.Helper()
	type entry struct {
		seq uint64
		op  *faults.Op
		id  string
	}
	bySubj := map[string][]entry{}
	for id, es := range inLog {
		op := written[id]
		if op == nil {
			t.Errorf("event %s is in the log but no client wrote it", id)
			continue
		}
		bySubj[es[0].subj] = append(bySubj[es[0].subj], entry{es[0].seq, op, id})
	}
	bad := 0
	for subj, es := range bySubj {
		slices.SortFunc(es, func(a, b entry) int { return cmp.Compare(a.seq, b.seq) })
		prev := uint64(0)
		for _, e := range es {
			in := e.op.Input.(faults.RegisterInput)
			if in.Expect != faults.AnyVersion && in.Expect != prev {
				bad++
				if bad <= 10 {
					t.Errorf("%s: event %s landed at %d after %d but expected version %d (lost update)", subj, e.id, e.seq, prev, in.Expect)
				}
			}
			prev = e.seq
		}
	}
}
