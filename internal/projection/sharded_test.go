package projection

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestShardedMaterializers runs one materializer per shard of a database
// with four shards into one generation (ADR-0013). Every shard's documents
// become readable, each shard records its own applied sequence, and
// WaitForShard waits on the shard a version belongs to.
func TestShardedMaterializers(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	sh, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	shards, _ := scope.Shards(n)
	for _, s := range shards {
		run(t, &Materializer{JS: js, Scope: scope, Store: st, Gen: 1, Shard: s})
	}
	last := map[string]commitlog.Version{}
	for i := range 40 {
		p := "posts/p" + commitlog.FormatSeq(uint64(i))
		e, _ := event.New(event.DocumentCreated, "documents/"+p,
			event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"i": i}})
		v, err := sh.Append(ctx, p, 0, e)
		if err != nil {
			t.Fatal(err)
		}
		last[p] = v
	}
	perShard := map[int]uint64{}
	for _, v := range last {
		perShard[v.Shard] = max(perShard[v.Shard], v.Seq)
	}
	if len(perShard) < 2 {
		t.Fatalf("40 documents landed in %d shard(s)", len(perShard))
	}
	for k, seq := range perShard {
		if err := st.WaitForShard(ctx, k, seq, 5*time.Second); err != nil {
			t.Fatalf("shard %d: %v", k, err)
		}
		if got, err := st.ShardApplied(ctx, 1, k); err != nil || got != seq {
			t.Errorf("shard %d applied %d %v, want %d", k, got, err, seq)
		}
	}
	for p, v := range last {
		d, ok, err := st.Get(ctx, p)
		if err != nil || !ok || d.Seq != v.Seq {
			t.Errorf("Get(%s) = %+v %v %v, want seq %d", p, d, ok, err, v.Seq)
		}
	}
	// The unsharded applied sequence is untouched, and a shard that has not
	// reached a sequence times out rather than passing.
	if a, _ := st.Applied(ctx, 1); a != 0 {
		t.Errorf("generation applied = %d, want 0 for a sharded database", a)
	}
	var k0 int
	for k := range perShard {
		k0 = k
	}
	if err := st.WaitForShard(ctx, k0, perShard[k0]+100, 50*time.Millisecond); !errors.Is(err, ErrNotCaughtUp) {
		t.Errorf("WaitForShard past the head: %v, want ErrNotCaughtUp", err)
	}
}

// Consumers of different shards may share the generation's durable name
// because each lives on its own stream.
func TestShardMaterializerReadsItsStream(t *testing.T) {
	m := &Materializer{Scope: scope, Shard: subject.Shard{Scope: scope, K: 2, N: 4}}
	if m.stream() != "FB_ACME_DEV_DB_DEFAULT_S2" || m.prefix() != "fb.acme.dev.db.default.shard.2.doc" {
		t.Errorf("stream %s prefix %s", m.stream(), m.prefix())
	}
	m = &Materializer{Scope: scope}
	if m.stream() != scope.Stream() || m.prefix() != scope.Prefix() {
		t.Errorf("unsharded stream %s prefix %s", m.stream(), m.prefix())
	}
}

// TestSupervisorShards supervises a four-shard database: every generation
// gets a materializer per shard, a new generation catches up on every
// shard, and dropping a generation removes its consumer from every shard
// stream and its applied rows.
func TestSupervisorShards(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	sh, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- (&Supervisor{JS: js, Scope: scope, Store: st, Poll: 50 * time.Millisecond, Shards: n}).Run(sctx)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	heads := map[int]uint64{}
	for i := range 20 {
		p := "posts/s" + commitlog.FormatSeq(uint64(i))
		e, _ := event.New(event.DocumentCreated, "documents/"+p,
			event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"i": i}})
		v, err := sh.Append(ctx, p, 0, e)
		if err != nil {
			t.Fatal(err)
		}
		heads[v.Shard] = max(heads[v.Shard], v.Seq)
	}
	waitShards := func(gen int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for k, seq := range heads {
			for {
				a, err := st.ShardApplied(ctx, gen, k)
				if err == nil && a >= seq {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("generation %d shard %d at %d, want %d (%v)", gen, k, a, seq, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	waitShards(1)
	g, err := st.NewGeneration(ctx, StateActive, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitShards(g)
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM `+Table(g)).Scan(&rows)
	if rows != 20 {
		t.Errorf("generation %d has %d rows, want 20", g, rows)
	}
	if err := st.Switch(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDropping(ctx, 1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		gens, _ := st.Generations(ctx)
		if len(gens) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("generation 1 not dropped: %+v", gens)
		}
		time.Sleep(20 * time.Millisecond)
	}
	shards, _ := scope.Shards(n)
	for _, s := range shards {
		if _, err := js.Consumer(ctx, s.Stream(), Durable(1)); err == nil {
			t.Errorf("generation 1 consumer still on %s", s.Stream())
		}
		if _, err := js.Consumer(ctx, s.Stream(), Durable(g)); err != nil {
			t.Errorf("generation %d consumer missing on %s: %v", g, s.Stream(), err)
		}
	}
	var left int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM projection_shard_applied WHERE gen = 1`).Scan(&left)
	if left != 0 {
		t.Errorf("%d applied rows left for generation 1", left)
	}
}

// TestShardedRebuildFromArchive archives each shard of a four-shard
// database with its own archiver, lets every shard stream drop what was
// archived, and builds a fresh projection: each shard's materializer
// replays its shard's segments, then reads its stream.
func TestShardedRebuildFromArchive(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	sh, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	store := &memStore{}
	appendDoc := func(p string) commitlog.Version {
		e, _ := event.New(event.DocumentCreated, "documents/"+p,
			event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"p": p}})
		v, err := sh.Append(ctx, p, 0, e)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	heads := map[int]uint64{}
	for i := range 24 {
		v := appendDoc("posts/r" + commitlog.FormatSeq(uint64(i)))
		heads[v.Shard] = max(heads[v.Shard], v.Seq)
	}
	shards, _ := scope.Shards(n)
	for _, s := range shards {
		if heads[s.K] == 0 {
			continue
		}
		actx, cancel := context.WithCancel(ctx)
		got := make(chan archive.Segment, 20)
		adone := make(chan error, 1)
		go func() {
			adone <- (&archive.Archiver{JS: js, Scope: scope, Shard: s, Store: store, Prefix: "arch", MaxRecords: 3, MaxAge: 50 * time.Millisecond,
				OnSegment: func(sg archive.Segment) { got <- sg }}).Run(actx)
		}()
		timeout := time.After(10 * time.Second)
	wait:
		for {
			select {
			case sg := <-got:
				if !strings.Contains(sg.Key, "/"+s.Stream()+"/") {
					t.Errorf("shard %d segment key %s", s.K, sg.Key)
				}
				if sg.Last >= heads[s.K] {
					break wait
				}
			case <-timeout:
				t.Fatalf("shard %d not archived to %d", s.K, heads[s.K])
			}
		}
		cancel()
		if err := <-adone; err != nil {
			t.Fatal(err)
		}
		stream, _ := js.Stream(ctx, s.Stream())
		if err := stream.Purge(ctx, jetstream.WithPurgeSequence(heads[s.K]+1)); err != nil {
			t.Fatal(err)
		}
	}
	after := appendDoc("posts/after")

	sctx, scancel := context.WithCancel(ctx)
	sdone := make(chan error, 1)
	go func() {
		sdone <- (&Supervisor{JS: js, Scope: scope, Store: st, Archive: store, ArchivePrefix: "arch", Poll: 50 * time.Millisecond, Shards: n}).Run(sctx)
	}()
	t.Cleanup(func() {
		scancel()
		if err := <-sdone; err != nil {
			t.Error(err)
		}
	})
	heads[after.Shard] = max(heads[after.Shard], after.Seq)
	for k, seq := range heads {
		if err := st.WaitForShard(ctx, k, seq, 10*time.Second); err != nil {
			t.Fatalf("shard %d: %v", k, err)
		}
	}
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM `+Table(1)).Scan(&rows)
	if rows != 25 {
		t.Errorf("rebuilt generation has %d rows, want 25", rows)
	}
}
