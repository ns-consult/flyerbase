package archive

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func put(t *testing.T, l *commitlog.Log, path, typ string, expect uint64, n int) uint64 {
	t.Helper()
	e, err := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": n}})
	if err != nil {
		t.Fatal(err)
	}
	seq, err := l.Append(context.Background(), path, expect, e)
	if err != nil {
		t.Fatalf("%s %s: %v", typ, path, err)
	}
	return seq
}

type stored struct {
	Subject, Data string
}

// contents is every message of a stream by its sequence.
func contents(t *testing.T, js jetstream.JetStream, stream string) map[uint64]stored {
	t.Helper()
	ctx := context.Background()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	st := s.CachedInfo().State
	out := map[uint64]stored{}
	for seq := st.FirstSeq; seq <= st.LastSeq && len(out) < int(st.Msgs); seq++ {
		m, err := s.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[seq] = stored{m.Subject, string(m.Data)}
	}
	return out
}

// restored is what a restore wrote back, without the mark that ends it.
func restored(t *testing.T, js jetstream.JetStream, r Restored) map[uint64]stored {
	t.Helper()
	out := contents(t, js, r.Stream)
	if m := out[r.Next-1]; !subject.IsRestoredMark(m.Subject) {
		t.Errorf("the restored stream ends in %+v at %d, want the mark", m, r.Next-1)
	}
	delete(out, r.Next-1)
	return out
}

func only(in map[uint64]stored, keep func(uint64, stored) bool) map[uint64]stored {
	out := map[uint64]stored{}
	for seq, m := range in {
		if keep(seq, m) {
			out[seq] = m
		}
	}
	return out
}

func archiveAll(t *testing.T, js jetstream.JetStream, st Store, sh subject.Shard, upTo uint64) {
	t.Helper()
	stop, segs := runArchiver(t, &Archiver{JS: js, Scope: scope, Shard: sh, Store: st, Prefix: "log", MaxRecords: 7, MaxAge: 100 * time.Millisecond})
	defer stop()
	for {
		select {
		case s := <-segs:
			if s.Last >= upTo {
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the archiver didn't get there")
		}
	}
}

// pastWrites writes documents with updates, a delete and a transaction with a
// read check, and returns the last sequence.
func pastWrites(t *testing.T, l *commitlog.Log) uint64 {
	t.Helper()
	a := put(t, l, "posts/a", event.DocumentCreated, 0, 1)
	b := put(t, l, "posts/b", event.DocumentCreated, 0, 1)
	put(t, l, "posts/c", event.DocumentCreated, 0, 1)
	for i := 2; i < 12; i++ {
		a = put(t, l, "posts/a", event.DocumentUpdated, a, i)
	}
	put(t, l, "posts/b", event.DocumentDeleted, b, 0)
	ev, _ := event.New(event.DocumentUpdated, "documents/posts/a", event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": 12}})
	c, err := l.Version(context.Background(), "posts/c")
	if err != nil {
		t.Fatal(err)
	}
	seqs, err := l.AppendBatch(context.Background(), "tx1", []commitlog.Write{{Path: "posts/a", Expect: a, Event: ev}},
		[]commitlog.Read{{Path: "posts/c", Version: c}})
	if err != nil {
		t.Fatal(err)
	}
	return seqs[len(seqs)-1]
}

func TestRestoreLostStream(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	// One trigger has handled four events, one is new and has handled none,
	// and the projection's consumer starts again by itself.
	durable := func(name string, p jetstream.AckPolicy, d jetstream.DeliverPolicy) jetstream.Consumer {
		c, err := s.CreateConsumer(ctx, jetstream.ConsumerConfig{Durable: name, AckPolicy: p, DeliverPolicy: d,
			FilterSubject: scope.Prefix() + ".>", MaxDeliver: 7, AckWait: 42 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	half := durable("half", jetstream.AckExplicitPolicy, jetstream.DeliverAllPolicy)
	durable("projection-g1", jetstream.AckAllPolicy, jetstream.DeliverAllPolicy)
	last := pastWrites(t, l)
	durable("fresh", jetstream.AckExplicitPolicy, jetstream.DeliverNewPolicy)
	b, err := half.Fetch(4)
	if err != nil {
		t.Fatal(err)
	}
	for m := range b.Messages() {
		if err := m.DoubleAck(ctx); err != nil {
			t.Fatal(err)
		}
	}
	st := &memStore{}
	archiveAll(t, js, st, subject.Shard{}, last)
	before := contents(t, js, scope.Stream())
	// Two writes that never reach the archive.
	lost := put(t, l, "posts/lost", event.DocumentCreated, 0, 1)
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}

	r := &Restore{JS: js, Scope: scope, Store: st, Prefix: "log", Replicas: 1, Margin: 5000}
	planned, err := r.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.Stream(ctx, scope.Stream()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Fatalf("planning made the stream: %v", err)
	}
	got, err := r.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, planned) {
		t.Errorf("planned %+v, did %+v", planned, got)
	}
	if since := time.Since(got.AsOf); since < 0 || since > 5*time.Minute {
		t.Errorf("the documents are as of %v", got.AsOf)
	}
	if got.LastArchived != last || got.Next <= lost || got.Next < last+5000 || !reflect.DeepEqual(got.Consumers, []string{"fresh", "half"}) || got.NoPositions {
		t.Errorf("restored %+v", got)
	}
	docs := func(_ uint64, m stored) bool { return m.Subject != scope.ReadCheckPrefix() }
	if after := restored(t, js, got); !reflect.DeepEqual(after, only(before, docs)) {
		t.Errorf("restored stream holds\n%v\nwant\n%v", after, only(before, docs))
	}

	// The services start: they set the stream up again and write.
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	ev, _ := event.New(event.DocumentCreated, "documents/posts/c", event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": 9}})
	if _, err := l.Append(ctx, "posts/c", 0, ev); !errors.Is(err, commitlog.ErrConflict) {
		t.Errorf("a create over a restored document: %v", err)
	}
	next := put(t, l, "posts/c", event.DocumentUpdated, 3, 2)
	if next != got.Next {
		t.Errorf("the first new event is at %d, want %d", next, got.Next)
	}

	// The triggers go on where they stood.
	seqsOf := func(name string, n int) (seqs []uint64) {
		c, err := js.Consumer(ctx, scope.Stream(), name)
		if err != nil {
			t.Fatal(err)
		}
		if c.CachedInfo().Config.MaxDeliver != 7 || c.CachedInfo().Config.AckWait != 42*time.Second {
			t.Errorf("%s lost its settings: %+v", name, c.CachedInfo().Config)
		}
		b, err := c.Fetch(n, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		for m := range b.Messages() {
			md, _ := m.Metadata()
			seqs = append(seqs, md.Sequence.Stream)
		}
		return seqs
	}
	if seqs := seqsOf("fresh", 10); !reflect.DeepEqual(seqs, []uint64{got.Next - 1, next}) {
		t.Errorf("fresh got %v, want only the mark and %d", seqs, next)
	}
	var want []uint64
	for seq := uint64(5); seq <= last; seq++ {
		if m, ok := before[seq]; ok && docs(seq, m) {
			want = append(want, seq)
		}
	}
	want = append(want, got.Next-1, next)
	if seqs := seqsOf("half", 100); !reflect.DeepEqual(seqs, want) {
		t.Errorf("half got %v, want %v", seqs, want)
	}
	if _, err := js.Consumer(ctx, scope.Stream(), "projection-g1"); !errors.Is(err, jetstream.ErrConsumerNotFound) {
		t.Errorf("the projection's consumer: %v, want none", err)
	}

	// The archiver goes on, and the archive has no gap.
	archiveAll(t, js, st, subject.Shard{}, next)
	segs, err := Segments(ctx, st, "log", scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	if hw := HighWater(segs); hw != next {
		t.Errorf("archived up to %d, want %d", hw, next)
	}
	var tail uint64
	if err := ReadFrom(ctx, st, "log", scope.Stream(), 1, func(r Record) error { tail = uint64(r.Seq); return nil }); err != nil || tail != next {
		t.Errorf("read the archive to %d, %v", tail, err)
	}
	// Lost again: the second restore works like the first.
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	if again, err := r.Run(ctx); err != nil || again.LastArchived != next {
		t.Errorf("second restore: %+v, %v", again, err)
	}
	if v, err := l.Version(ctx, "posts/c"); err != nil || v != next {
		t.Errorf("version of posts/c is %d, %v, want %d", v, err, next)
	}
}

func TestRestoreKeepsWhatCompactionKeeps(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := pastWrites(t, l)
	st := &memStore{}
	archiveAll(t, js, st, subject.Shard{}, last)
	time.Sleep(20 * time.Millisecond)
	cut := time.Now()
	c := &Compactor{JS: js, Scope: scope, Store: st, Prefix: "log", Keep: time.Nanosecond}
	if _, err := c.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	compacted := contents(t, js, scope.Stream())
	if len(compacted) != 3 {
		t.Fatalf("compacted to %v", compacted)
	}
	// Newer history stays whole.
	v, _ := l.Version(ctx, "posts/c")
	for i := range 3 {
		v = put(t, l, "posts/c", event.DocumentUpdated, v, 100+i)
	}
	archiveAll(t, js, st, subject.Shard{}, v)
	want := contents(t, js, scope.Stream())
	delete(want, 3) // posts/c's old event, which the next pass would remove
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	r := &Restore{JS: js, Scope: scope, Store: st, Prefix: "log", Replicas: 1, Margin: 10, Keep: time.Since(cut)}
	got, err := r.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after := restored(t, js, got); !reflect.DeepEqual(after, want) || got.Events != len(want) {
		t.Errorf("restored %d events\n%v\nwant\n%v", got.Events, after, want)
	}
}

func TestRestoreErasedAndSharded(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	st := &memStore{}
	logs, err := commitlog.NewSharded(js, scope, 4, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	versions := map[string]commitlog.Version{}
	for i := range 30 {
		p := fmt.Sprintf("people/p%d", i)
		e, _ := event.New(event.DocumentCreated, "documents/"+p, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"secret": p}})
		if versions[p], err = logs.Append(ctx, p, 0, e); err != nil {
			t.Fatal(err)
		}
	}
	var stats []Restored
	erased := map[string]bool{}
	for k, l := range logs.Logs {
		sh := subject.Shard{Scope: scope, K: k, N: 4}
		s, err := js.Stream(ctx, sh.Stream())
		if err != nil {
			t.Fatal(err)
		}
		last := s.CachedInfo().State.LastSeq
		archiveAll(t, js, st, sh, last)
		// An erasure takes the shard's last event, at the end of a segment.
		gone, _, err := func() (string, uint64, error) {
			m, err := s.GetMsg(ctx, last)
			if err != nil {
				return "", 0, err
			}
			_, p, err := subject.ParseDocument(m.Subject)
			return p, last, err
		}()
		if err != nil {
			t.Fatal(err)
		}
		erased[gone] = true
		if n, err := RewriteStream(ctx, delStore{st}, "log", sh.Stream(), last, func(r Record) bool { return r.Path == gone }, nil); err != nil || n != 1 {
			t.Fatalf("rewrote %d, %v", n, err)
		}
		if err := s.SecureDeleteMsg(ctx, last); err != nil {
			t.Fatal(err)
		}
		next := put(t, l, gone, event.DocumentErased, event0(t, l, gone), 0)
		archiveAll(t, js, st, sh, next)
		if err := js.DeleteStream(ctx, sh.Stream()); err != nil {
			t.Fatal(err)
		}
		got, err := (&Restore{JS: js, Scope: scope, Shard: sh, Store: st, Prefix: "log", Replicas: 1, Margin: 10}).Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stats = append(stats, got)
		for seq, m := range contents(t, js, sh.Stream()) {
			if strings.Contains(m.Data, `"secret":"`+gone+`"`) {
				t.Errorf("shard %d: erased data came back at %d: %s", k, seq, m.Data)
			}
		}
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for p, v := range versions {
		l, err := logs.Log(p)
		if err != nil {
			t.Fatal(err)
		}
		at, err := l.Version(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if !erased[p] && at != v.Seq {
			t.Errorf("%s is at %d, want %d (%+v)", p, at, v.Seq, stats)
		}
	}
}

func event0(t *testing.T, l *commitlog.Log, path string) uint64 {
	t.Helper()
	v, err := l.Version(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// delStore is a memStore that can delete.
type delStore struct{ *memStore }

func (d delStore) Delete(_ context.Context, key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.objs, key)
	return nil
}

func TestRestoreGoesOnWhenCutShort(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := writeN(t, l, 0, 30)
	st := &memStore{}
	archiveAll(t, js, st, subject.Shard{}, last)
	want := contents(t, js, scope.Stream())
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	r := &Restore{JS: js, Scope: scope, Store: st, Prefix: "log", Replicas: 1, Margin: 200_000}
	// Stop it once it has written something, wherever that is.
	cut, cancel := context.WithCancel(ctx)
	go func() {
		for cut.Err() == nil {
			if s, err := js.Stream(ctx, scope.Stream()); err == nil && s.CachedInfo().State.LastSeq > last {
				cancel()
			}
		}
	}()
	if _, err := r.Run(cut); err == nil {
		t.Fatal("the first run wasn't cut short")
	}
	s, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	at := s.CachedInfo().State.LastSeq
	// Until it is done, the archiver keeps out.
	if err := (&Archiver{JS: js, Scope: scope, Store: st, Prefix: "log"}).Run(ctx); !errors.Is(err, ErrBehindArchive) {
		t.Errorf("the archiver ran on a half restored stream: %v", err)
	}
	got, err := r.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after := restored(t, js, got); !reflect.DeepEqual(after, want) || got.Next != last+200_001 || at >= got.Next {
		t.Errorf("cut at %d; restored %+v with %d events, want %d", at, got, len(after), len(want))
	}
	// A restored stream isn't restored again by mistake.
	if _, err := r.Run(ctx); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("a second run: %v", err)
	}
	// Somebody else's write in the middle is noticed.
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	go func() {
		defer close(stop)
		for {
			s, err := js.Stream(ctx, scope.Stream())
			if err == nil && s.CachedInfo().State.LastSeq > last {
				_, _ = js.Publish(ctx, mustDoc(t, "posts/intruder"), []byte(`{}`))
				return
			}
		}
	}()
	if _, err := r.Run(ctx); !errors.Is(err, ErrOtherWriter) {
		t.Errorf("with another writer: %v", err)
	}
	<-stop
	// An empty stream that a service made is no obstacle; one with events is.
	r.Replace = true
	r.Margin = 5
	if got, err = r.Run(ctx); err != nil {
		t.Fatalf("replacing it: %v", err)
	}
	if after := restored(t, js, got); !reflect.DeepEqual(after, want) {
		t.Errorf("replaced stream holds %d events, want %d", len(after), len(want))
	}
}

func mustDoc(t *testing.T, p string) string {
	s, err := scope.Document(p)
	if err != nil {
		t.Error(err)
	}
	return s
}

func TestArchiverRefusesALostStream(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := writeN(t, l, 0, 5)
	st := &memStore{}
	archiveAll(t, js, st, subject.Shard{}, last)
	pos, ok, err := ReadPositions(ctx, st, "log", scope.Stream())
	if err != nil || !ok || pos.LastSeq != last {
		t.Fatalf("positions %+v, %v, %v", pos, ok, err)
	}
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	a := &Archiver{JS: js, Scope: scope, Store: st, Prefix: "log"}
	if err := a.Run(ctx); !errors.Is(err, ErrBehindArchive) {
		t.Errorf("the archiver took an empty stream for its own: %v", err)
	}
	if now, _, _ := ReadPositions(ctx, st, "log", scope.Stream()); !reflect.DeepEqual(now, pos) {
		t.Errorf("it replaced the positions: %+v", now)
	}
	// The empty stream a service made doesn't stand in the way.
	if _, err := (&Restore{JS: js, Scope: scope, Store: st, Prefix: "log", Replicas: 1, Margin: 5}).Run(ctx); err != nil {
		t.Error(err)
	}
}

func TestRestoreGaps(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := writeN(t, l, 0, 21)
	st := &memStore{}
	archiveAll(t, js, st, subject.Shard{}, last)
	segs, _ := Segments(ctx, st, "log", scope.Stream())
	lost := segs[1]
	delete(st.objs, lost.Key)
	if err := js.DeleteStream(ctx, scope.Stream()); err != nil {
		t.Fatal(err)
	}
	r := &Restore{JS: js, Scope: scope, Store: st, Prefix: "log", Replicas: 1, Margin: 5}
	if _, err := r.Run(ctx); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("lacks the events %d to %d", lost.First, lost.Last)) {
		t.Errorf("a gap: %v", err)
	}
	if _, err := js.Stream(ctx, scope.Stream()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("it made a stream anyway: %v", err)
	}
	r.AllowGaps = true
	got, err := r.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Gaps, [][2]uint64{{lost.First, lost.Last}}) {
		t.Errorf("gaps %v", got.Gaps)
	}
	archiveAll(t, js, st, subject.Shard{}, got.Next-1)
	segs, _ = Segments(ctx, st, "log", scope.Stream())
	if hw := HighWater(segs); hw != got.Next-1 {
		t.Errorf("the archive still has a gap: %d, want %d", hw, got.Next-1)
	}
	if v, err := l.Version(ctx, "posts/p20"); err != nil || v != last {
		t.Errorf("posts/p20 at %d, %v", v, err)
	}
}

func TestRecordMessage(t *testing.T) {
	for _, data := range []string{`{"specversion":"1.0","id":"x"}`, `not json`, `"quoted"`, `{"id":5}`} {
		r, _ := toRecord("s", []byte(data), 1)
		if got, err := r.message(); err != nil || string(got) != data {
			t.Errorf("%s came back as %s, %v", data, got, err)
		}
	}
}
