package projection

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A batch whose rest is late (a cut connection, a new consumer leader) is
// not applied in part: only a remainder that the stream no longer holds,
// as after compaction, lets the materializer apply what it has.
func TestTxPending(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	var ws []commitlog.Write
	for _, p := range []string{"posts/t1", "posts/t2", "posts/t3"} {
		e, _ := event.New(event.DocumentCreated, "documents/"+p, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"title": p}})
		e.TransactionID, e.TransactionSize = "tx", 3
		ws = append(ws, commitlog.Write{Path: p, Expect: 0, Event: e})
	}
	if _, err := l.AppendBatch(ctx, "tx", ws, nil); err != nil {
		t.Fatal(err)
	}
	write(t, l, event.DocumentCreated, "posts/after", 0, map[string]any{"title": "x"})

	m := &Materializer{JS: js, Scope: scope, Gen: 1}
	cons, err := js.OrderedConsumer(ctx, scope.Stream(), jetstream.OrderedConsumerConfig{FilterSubjects: []string{m.prefix() + ".>"}})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := cons.Fetch(4, jetstream.FetchMaxWait(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var msgs []jetstream.Msg
	for msg := range batch.Messages() {
		msgs = append(msgs, msg)
	}
	if len(msgs) != 4 {
		t.Fatalf("fetched %d messages, want 4", len(msgs))
	}
	if txRemaining(msgs[:2]) != 1 {
		t.Fatalf("txRemaining = %d, want 1", txRemaining(msgs[:2]))
	}
	if pending, err := m.txPending(ctx, msgs[:2]); err != nil || !pending {
		t.Fatalf("two of three delivered, the third in the stream: pending = %v, %v; want true", pending, err)
	}
	if pending, err := m.txPending(ctx, msgs[:3]); err != nil || pending {
		t.Fatalf("whole batch delivered: pending = %v, %v; want false", pending, err)
	}
	// The third member gone, as compaction removes an overwritten event.
	md, _ := msgs[2].Metadata()
	s, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMsg(ctx, md.Sequence.Stream); err != nil {
		t.Fatal(err)
	}
	if pending, err := m.txPending(ctx, msgs[:2]); err != nil || pending {
		t.Fatalf("third member deleted: pending = %v, %v; want false", pending, err)
	}
}

// A materializer that cannot set up its consumer (here the stream does not
// exist yet; under faults, the lookup times out during a leader election)
// keeps trying rather than leave the projection behind for good.
func TestMaterializerOutlivesConsumerSetupFailure(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	run(t, &Materializer{JS: js, Scope: scope, Store: st, Gen: 1})
	time.Sleep(200 * time.Millisecond)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	seq := write(t, l, event.DocumentCreated, "posts/late", 0, map[string]any{"title": "x"})
	waitApplied(t, st, 1, seq)
}

// losesResets loses the first resets of a consumer, as a cluster does now and
// then: no answer comes.
type losesResets struct {
	jetstream.JetStream
	lost, asked atomic.Int32
}

func (l *losesResets) ResetConsumerToSequence(ctx context.Context, stream, consumer string, seq uint64) (*jetstream.ConsumerResetResponse, error) {
	if l.asked.Add(1) <= l.lost.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return l.JetStream.ResetConsumerToSequence(ctx, stream, consumer, seq)
}

// A materializer whose reset got lost asks again soon. It doesn't wait for as
// long as the client would, and doesn't start its turn again for that.
func TestLostResetIsAskedAgain(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	seq := write(t, l, event.DocumentCreated, "posts/a", 0, map[string]any{"title": "x"})
	lossy := &losesResets{JetStream: js}
	lossy.lost.Store(1)
	run(t, &Materializer{JS: lossy, Scope: scope, Store: st, Gen: 1})
	waitApplied(t, st, 1, seq)
	if n := lossy.asked.Load(); n != 2 {
		t.Errorf("asked for a reset %d times, want 2", n)
	}
}
