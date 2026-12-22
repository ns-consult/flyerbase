package commitlog

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func docEv(t *testing.T, path string) *event.Event {
	t.Helper()
	e, err := event.New(event.DocumentCreated, "documents/"+path,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"p": path}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// twoShardPaths returns top-level documents that land in different shards
// of n.
func twoShardPaths(t *testing.T, n int) (string, string) {
	t.Helper()
	a := "posts/a"
	ka, _ := subject.ShardOf(a, n)
	for i := range 100 {
		b := "posts/b" + FormatSeq(uint64(i))
		if kb, _ := subject.ShardOf(b, n); kb != ka {
			return a, b
		}
	}
	t.Fatal("no second shard found")
	return "", ""
}

// TestShardedAppendRoutesByTopLevelDocument writes to a database with four
// shards: each document lands on its shard's own stream, subcollections
// with their parent, versions carry the shard, and each shard keeps its own
// optimistic concurrency.
func TestShardedAppendRoutesByTopLevelDocument(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	sh, err := NewSharded(js, scope, 4, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	a, b := twoShardPaths(t, 4)
	va, err := sh.Append(ctx, a, 0, docEv(t, a))
	if err != nil {
		t.Fatal(err)
	}
	vb, err := sh.Append(ctx, b, 0, docEv(t, b))
	if err != nil {
		t.Fatal(err)
	}
	child := a + "/comments/c1"
	vc, err := sh.Append(ctx, child, 0, docEv(t, child))
	if err != nil {
		t.Fatal(err)
	}
	ka, _ := subject.ShardOf(a, 4)
	kb, _ := subject.ShardOf(b, 4)
	if va.Shard != ka || vb.Shard != kb || vc.Shard != ka {
		t.Errorf("versions %v %v %v, want shards %d %d %d", va, vb, vc, ka, kb, ka)
	}
	// Each shard numbers its own commits: a and b are both first.
	if va.Seq != 1 || vb.Seq != 1 || vc.Seq != 2 {
		t.Errorf("sequences %d %d %d, want 1 1 2", va.Seq, vb.Seq, vc.Seq)
	}
	for k, want := range map[int]uint64{ka: 2, kb: 1} {
		st, err := js.Stream(ctx, scope.Stream()+"_S"+FormatSeq(uint64(k)))
		if err != nil {
			t.Fatal(err)
		}
		info, err := st.Info(ctx)
		if err != nil || info.State.Msgs != want {
			t.Errorf("shard %d stream holds %v messages (%v), want %d", k, info.State.Msgs, err, want)
		}
	}
	if _, err := js.Stream(ctx, scope.Stream()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("unsharded stream exists: %v", err)
	}
	// Optimistic concurrency per shard: a stale expect conflicts.
	if _, err := sh.Append(ctx, a, 0, docEv(t, a)); !errors.Is(err, ErrConflict) {
		t.Errorf("second create of %s: %v, want ErrConflict", a, err)
	}
	la, _ := sh.Log(a)
	if v, err := la.Version(ctx, a); err != nil || v != va.Seq {
		t.Errorf("Version(%s) = %d %v", a, v, err)
	}
	// A shard's log refuses another shard's document.
	if _, err := sh.Logs[kb].Append(ctx, a, Any, docEv(t, a)); !errors.Is(err, subject.ErrInvalid) {
		t.Errorf("shard %d took %s: %v", kb, a, err)
	}
}

func TestShardedBatches(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	sh, err := NewSharded(js, scope, 4, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	a, b := twoShardPaths(t, 4)
	// One top-level document's tree commits atomically.
	vs, err := sh.AppendBatch(ctx, "b1", []Write{
		{Path: a, Expect: 0, Event: docEv(t, a)},
		{Path: a + "/comments/c1", Expect: 0, Event: docEv(t, a+"/comments/c1")},
	}, nil)
	ka, _ := subject.ShardOf(a, 4)
	if err != nil || len(vs) != 2 || vs[0].Shard != ka || vs[1].Seq != vs[0].Seq+1 {
		t.Fatalf("same-shard batch: %v %v", vs, err)
	}
	// Writes in two shards, or a read in another shard, are refused and
	// nothing is written.
	for name, c := range map[string]struct {
		w []Write
		r []Read
	}{
		"writes": {w: []Write{{Path: a + "/x/1", Event: docEv(t, a+"/x/1")}, {Path: b, Event: docEv(t, b)}}},
		"read":   {w: []Write{{Path: a + "/x/2", Event: docEv(t, a+"/x/2")}}, r: []Read{{Path: b}}},
	} {
		if _, err := sh.AppendBatch(ctx, "x-"+name, c.w, c.r); !errors.Is(err, ErrCrossShard) {
			t.Errorf("%s: %v, want ErrCrossShard", name, err)
		}
	}
	lb, _ := sh.Log(b)
	if v, _ := lb.Version(ctx, b); v != 0 {
		t.Errorf("refused batch wrote %s at %d", b, v)
	}
	if v, _ := sh.Logs[ka].Version(ctx, a+"/x/1"); v != 0 {
		t.Errorf("refused batch wrote %s/x/1 at %d", a, v)
	}
}

// One shard is today's log: same stream, same subjects, plain versions.
func TestOneShardIsALog(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	sh, err := NewSharded(js, scope, 1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	v, err := sh.Append(ctx, "posts/p1", 0, docEv(t, "posts/p1"))
	if err != nil || v != (Version{0, 1}) || v.Format(1) != "1" {
		t.Fatalf("append: %v %v", v, err)
	}
	plain := &Log{JS: js, Scope: scope}
	if got, err := plain.Version(ctx, "posts/p1"); err != nil || got != 1 {
		t.Errorf("plain log sees version %d %v", got, err)
	}
}

func TestVersionFormat(t *testing.T) {
	for _, c := range []struct {
		v      Version
		shards int
		s      string
	}{{Version{0, 42}, 1, "42"}, {Version{3, 42}, 4, "3.42"}, {Version{0, 7}, 8, "0.7"}} {
		if got := c.v.Format(c.shards); got != c.s {
			t.Errorf("Format(%v, %d) = %q, want %q", c.v, c.shards, got, c.s)
		}
		if got, err := ParseVersion(c.s, c.shards); err != nil || got != c.v {
			t.Errorf("ParseVersion(%q, %d) = %v %v", c.s, c.shards, got, err)
		}
	}
	for _, c := range []struct {
		s      string
		shards int
	}{{"3.42", 1}, {"42", 4}, {"4.1", 4}, {"-1.1", 4}, {"01.1", 4}, {"1.x", 4}, {"", 1}} {
		if _, err := ParseVersion(c.s, c.shards); !errors.Is(err, ErrBadVersion) {
			t.Errorf("ParseVersion(%q, %d) = %v, want ErrBadVersion", c.s, c.shards, err)
		}
	}
}
