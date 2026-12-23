package commitlog

import (
	"context"
	"errors"
	"testing"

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
