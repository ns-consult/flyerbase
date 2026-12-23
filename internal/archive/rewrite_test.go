package archive

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

// Rewriting drops the picked records into a new revision, swaps, deletes
// the old object, and readers see the rest with no gap.
func TestRewriteDropsErasedRecords(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := writeN(t, l, 0, 25)
	st := &memStore{}
	stop, segs := runArchiver(t, &Archiver{JS: js, Scope: scope, Store: st, Prefix: "archive", MaxRecords: 10, MaxAge: 100 * time.Millisecond})
	waitSeg(t, segs, last)
	stop()
	stream := scope.Stream()
	erased := map[string]bool{"posts/p3": true, "posts/p14": true}
	drop := func(r Record) bool { return erased[r.Path] }

	var swaps [][2]string
	swap := func(_ context.Context, old, next Segment) error {
		swaps = append(swaps, [2]string{old.Key, next.Key})
		return nil
	}
	n, err := RewriteStream(ctx, st, "archive", stream, last, drop, swap)
	if err != nil || n != 2 {
		t.Fatalf("rewrote %d: %v", n, err)
	}
	got, _ := Segments(ctx, st, "archive", stream)
	if len(got) != 3 || got[0].Rev != 1 || got[1].Rev != 1 || got[2].Rev != 0 || HighWater(got) != 25 {
		t.Fatalf("segments %+v", got)
	}
	if len(swaps) != 2 || !strings.HasSuffix(swaps[0][1], "-00000000000000000010.r1.parquet") {
		t.Fatalf("swaps %v", swaps)
	}
	if _, err := st.Get(ctx, swaps[0][0]); err == nil {
		t.Fatal("old revision still stored")
	}
	var seen int
	err = ReadFrom(ctx, st, "archive", stream, 1, func(r Record) error {
		if erased[r.Path] {
			return errors.New("erased record still archived: " + r.Path)
		}
		seen++
		return nil
	})
	if err != nil || seen != 23 {
		t.Fatalf("read %d: %v", seen, err)
	}
	// Again: nothing left to drop.
	if n, err := RewriteStream(ctx, st, "archive", stream, last, drop, swap); err != nil || n != 0 || len(swaps) != 2 {
		t.Fatalf("second run: %d %v %v", n, err, swaps)
	}

	// A crash after storing r2 but before deleting r1: the next run swaps
	// and deletes r1, and only r2 counts meanwhile.
	r1 := got[0]
	r2, _, err := Rewrite(ctx, st, r1, func(r Record) bool { return r.Path == "posts/p4" }, func(context.Context, Segment, Segment) error {
		return errors.New("crash")
	})
	if err == nil || r2.Rev != 2 {
		t.Fatalf("r2 %+v %v", r2, err)
	}
	if got, _ := Segments(ctx, st, "archive", stream); got[0].Key != r2.Key {
		t.Fatalf("current %s, want %s", got[0].Key, r2.Key)
	}
	if _, err := RewriteStream(ctx, st, "archive", stream, last, drop, swap); err != nil {
		t.Fatal(err)
	}
	if len(swaps) != 3 || swaps[2] != [2]string{r1.Key, r2.Key} {
		t.Fatalf("swaps %v", swaps)
	}
	if _, err := st.Get(ctx, r1.Key); err == nil {
		t.Fatal("r1 left behind")
	}
}

func TestParseRevisionKeys(t *testing.T) {
	s, ok := parseKey("x/date=2026-01-01/00000000000000000001-00000000000000000010.r3.parquet")
	if !ok || s.First != 1 || s.Last != 10 || s.Rev != 3 {
		t.Fatalf("%+v %v", s, ok)
	}
	if k := revisionKey(s, 4); k != "x/date=2026-01-01/00000000000000000001-00000000000000000010.r4.parquet" {
		t.Fatal(k)
	}
	for _, k := range []string{"x/1-10.r0.parquet", "x/1-10.rx.parquet", "x/1-10.r.parquet"} {
		if _, ok := parseKey(k); ok {
			t.Errorf("%s parsed", k)
		}
	}
}
