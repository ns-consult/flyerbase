package commitlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

func TestAppendBatchAllOrNothing(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	w := func(path string, expect uint64) Write {
		return Write{Path: path, Expect: expect, Event: ev(t, event.DocumentCreated)}
	}
	seqs, err := l.AppendBatch(ctx, "b1", []Write{w("posts/a", 0), w("posts/b", 0), w("posts/c", 0)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 3 || seqs[0] != 1 || seqs[2] != 3 {
		t.Fatalf("%v", seqs)
	}
	for i, p := range []string{"posts/a", "posts/b", "posts/c"} {
		if v, _ := l.Version(ctx, p); v != seqs[i] {
			t.Errorf("%s at %d, want %d", p, v, seqs[i])
		}
	}

	// One stale precondition fails the whole batch.
	_, err = l.AppendBatch(ctx, "b2", []Write{w("posts/a", 1), w("posts/b", 1), w("posts/d", 0)}, nil)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if v, _ := l.Version(ctx, "posts/a"); v != 1 {
		t.Fatalf("posts/a moved to %d: batch was not atomic", v)
	}
	if v, _ := l.Version(ctx, "posts/d"); v != 0 {
		t.Fatal("posts/d was written")
	}

	// Read checks: a batch commits only if the documents it read are
	// unchanged, and other documents may move meanwhile.
	if _, err := l.Append(ctx, "posts/z", 0, ev(t, event.DocumentCreated)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendBatch(ctx, "b3", []Write{w("posts/e", 0)}, []Read{{"posts/a", 1}, {"posts/none", 0}}); err != nil {
		t.Fatalf("unrelated write made a read check fail: %v", err)
	}
	if _, err := l.AppendBatch(ctx, "b4", []Write{w("posts/f", 0)}, []Read{{"posts/b", 1}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict on a stale read, got %v", err)
	}
	if v, _ := l.Version(ctx, "posts/f"); v != 0 {
		t.Fatal("posts/f was written despite a stale read")
	}
	if _, err := l.AppendBatch(ctx, "b5", []Write{w("posts/f", 0)}, []Read{{"posts/none", 0}, {"posts/z", 0}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict when a document read as missing exists, got %v", err)
	}
	seqs, err = l.AppendBatch(ctx, "b6", []Write{w("posts/f", 0), w("posts/g", 0)}, []Read{{"posts/b", 2}})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := l.Version(ctx, "posts/g"); v != seqs[1] || seqs[1] != seqs[0]+1 {
		t.Fatalf("seqs %v, posts/g at %d", seqs, v)
	}
	if _, err := l.AppendBatch(ctx, "b7", []Write{w("posts/h", 0)}, []Read{{"posts/h", 0}}); !errors.Is(err, ErrBatch) {
		t.Fatalf("read and write of one path: %v", err)
	}

	// Shape errors.
	for _, bad := range [][]Write{nil, {w("posts/x", 0), w("posts/x", 0)}} {
		if _, err := l.AppendBatch(ctx, "b5", bad, nil); !errors.Is(err, ErrBatch) {
			t.Errorf("%v", err)
		}
	}
}

func TestAppendBatchRetryIsIdempotent(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	writes := []Write{{Path: "posts/a", Expect: 0, Event: ev(t, event.DocumentCreated)}, {Path: "posts/b", Expect: 0, Event: ev(t, event.DocumentCreated)}}
	first, err := l.AppendBatch(ctx, "b1", writes, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The same batch again, as after a lost ack: recognized as landed.
	if landed, ok, err := l.batchLanded(ctx, writes); err != nil || !ok || landed[1] != first[1] {
		t.Fatalf("%v %v %v", landed, ok, err)
	}
}

// An attempt whose answer comes too late leaves its batch open on the
// stream, whether that was the answer to its first message or to its
// commit's. The next attempt goes through all the same, and writes each
// document once.
func TestBatchAfterALateAnswer(t *testing.T) {
	ctx := context.Background()
	for name, arrived := range map[string]int{"the first message": 1, "all but the commit": 3} {
		t.Run(name, func(t *testing.T) {
			l := newLog(t)
			writes := []Write{{Path: "posts/a", Event: ev(t, event.DocumentCreated)}, {Path: "posts/b", Event: ev(t, event.DocumentCreated)},
				{Path: "posts/c", Event: ev(t, event.DocumentCreated)}}
			reads := []Read{{Path: "posts/z"}}
			msgs, err := l.batchMsgs("b1", writes, reads)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range msgs[:arrived] {
				if resp, err := l.JS.Conn().RequestMsg(m, 5*time.Second); err != nil || len(resp.Data) != 0 {
					t.Fatalf("the earlier attempt: %s, %v", resp.Data, err)
				}
			}
			seqs, err := l.AppendBatch(ctx, "b1", writes, reads)
			if err != nil || !slices.Equal(seqs, []uint64{2, 3, 4}) {
				t.Fatalf("%v, %v; want 2, 3 and 4, after the read check", seqs, err)
			}
			if head, err := l.Head(ctx); err != nil || head != 4 {
				t.Fatalf("the log ends at %d, %v; want 4", head, err)
			}
		})
	}
}

// A batch the stream drops again and again gives up as busy: nothing of it
// was written, so it isn't an unknown outcome, and it can be sent again.
func TestBatchNeverComplete(t *testing.T) {
	l := newLog(t)
	l.Retries = 1
	ctx := context.Background()
	writes := []Write{{Path: "posts/a", Event: ev(t, event.DocumentCreated)}, {Path: "posts/b", Event: ev(t, event.DocumentCreated)}}
	msgs, err := l.batchMsgs("b1", writes, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.JS.Conn().RequestMsg(msgs[0], 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendBatch(ctx, "b1", writes, nil); !errors.Is(err, ErrBusy) || errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("its one attempt: %v; want ErrBusy", err)
	}
	if _, err := l.AppendBatch(ctx, "b1", writes, nil); err != nil {
		t.Fatalf("sent again: %v", err)
	}
}

// A stream takes 50 batches at a time. More wait for their turn, and one
// whose turn never comes gives up as busy.
func TestMoreBatchesThanAStreamTakes(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	batch := func(id string) error {
		var writes []Write
		for i := range 5 {
			writes = append(writes, Write{Path: fmt.Sprintf("posts/%s-%d", id, i), Event: ev(t, event.DocumentCreated)})
		}
		_, err := l.AppendBatch(ctx, id, writes, nil)
		return err
	}
	const n = 200
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = batch(fmt.Sprintf("b%d", i)) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("%d at once: %v", n, err)
	}
	if head, err := l.Head(ctx); err != nil || head != 5*n {
		t.Fatalf("the log holds %d writes, %v; want %d", head, err, 5*n)
	}

	// 50 that never commit hold every place until they time out.
	for i := range 50 {
		writes := []Write{{Path: "posts/x", Event: ev(t, event.DocumentCreated)}, {Path: "posts/y", Event: ev(t, event.DocumentCreated)}}
		msgs, err := l.batchMsgs(fmt.Sprintf("open%d", i), writes, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := l.JS.Conn().RequestMsg(msgs[0], 5*time.Second); err != nil || len(resp.Data) != 0 {
			t.Fatalf("open%d: %s, %v", i, resp.Data, err)
		}
	}
	l.Retries = 1
	if err := batch("last"); !errors.Is(err, ErrBusy) || errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("with every place taken: %v; want ErrBusy", err)
	}
}
