package dispatch

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestWithShards(t *testing.T) {
	filter, _ := scope.DocumentPattern("posts/{id}")
	doc := Trigger{Name: "fn-a", Stream: scope.Stream(), Filter: filter, URL: "http://a",
		Concurrency: 10, MaxAckPending: 30, RateLimit: 8}
	other := Trigger{Name: "fn-b", Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.obj.flyers.>", URL: "http://b"}
	sched := Trigger{Name: "fn-c", Stream: "FB_DEMO_DEV_SCHEDULES", Filter: "fb.demo.dev.schedule.fn-c.fired", URL: "http://c",
		Schedule: &schedule.Spec{Every: "1m"}}

	same, err := WithShards("demo", "dev", 1, []Trigger{doc, other})
	if err != nil || len(same) != 2 || same[0].Name != "fn-a" || same[0].Stream != scope.Stream() {
		t.Fatalf("n=1 changed triggers: %+v %v", same, err)
	}
	got, err := WithShards("demo", "dev", 4, []Trigger{doc, other, sched})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Fatalf("%d triggers, want 4 shard triggers + 2 others", len(got))
	}
	for k, c := range got[:4] {
		want := fmt.Sprintf("fb.demo.dev.db.default.shard.%d.doc.posts.*", k)
		if c.Name != fmt.Sprintf("fn-a_s%d", k) || c.Base != "fn-a" || c.base() != "fn-a" ||
			c.Stream != fmt.Sprintf("FB_DEMO_DEV_DB_DEFAULT_S%d", k) || c.Filter != want {
			t.Errorf("shard %d: %+v", k, c)
		}
		if c.Concurrency != 3 || c.MaxAckPending != 8 || c.RateLimit != 2 {
			t.Errorf("shard %d budget: concurrency %d, max ack pending %d, rate %v", k, c.Concurrency, c.MaxAckPending, c.RateLimit)
		}
		if err := c.validate(); err != nil {
			t.Error(err)
		}
	}
	if got[4].Name != "fn-b" || got[5].Name != "fn-c" || got[4].base() != "fn-b" {
		t.Errorf("non-document triggers changed: %+v", got[4:])
	}
	// Default concurrency 20 splits too; an unset MaxAckPending stays unset.
	d, _ := WithShards("demo", "dev", 8, []Trigger{{Name: "x", Stream: scope.Stream(), Filter: filter, URL: "http://x"}})
	if d[0].Concurrency != 3 || d[0].MaxAckPending != 0 {
		t.Errorf("default budget: %+v", d[0])
	}
	if _, err := WithShards("demo", "dev", 3, []Trigger{doc}); err == nil {
		t.Error("3 shards accepted")
	}
}

// One function's document trigger on a database of four shards gets every
// write exactly once, under its own name.
func TestShardedDocumentTrigger(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	logs, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateOrUpdateStream(ctx, DeadLetterConfig("FB_DEMO_DEV_DLQ", "fb.demo.dev.dlq", 1)); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{JS: js, DeadLetterStream: "FB_DEMO_DEV_DLQ", DeadLetterPrefix: "fb.demo.dev.dlq"}
	t.Cleanup(d.Stop)
	fn := newFn(t)
	filter, _ := scope.DocumentPattern("posts/{id}")
	ts, err := WithShards("demo", "dev", n, []Trigger{{Name: "fn-on-post", Stream: scope.Stream(), Filter: filter, URL: fn.srv.URL,
		Backoff: []time.Duration{20 * time.Millisecond}, Timeout: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Apply(ctx, ts); err != nil {
		t.Fatal(err)
	}
	used := map[int]bool{}
	const writes = 16
	for i := range writes {
		path := fmt.Sprintf("posts/p%d", i)
		sh, _ := subject.ShardOf(path, n)
		used[sh] = true
		ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"i": i}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := logs.Append(ctx, path, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}
	if len(used) < 2 {
		t.Fatalf("writes landed in %d shard(s); the test needs several", len(used))
	}
	eventually(t, "every write delivered", func() bool { return len(fn.got()) >= writes })
	time.Sleep(100 * time.Millisecond)
	seen := map[string]int{}
	for _, r := range fn.got() {
		seen[r.h.Get("Ce-Subject")]++
		if h := r.h.Get("Flyerbase-Trigger"); h != "fn-on-post" {
			t.Errorf("Flyerbase-Trigger = %q, want the function's trigger name", h)
		}
	}
	for i := range writes {
		if c := seen[fmt.Sprintf("documents/posts/p%d", i)]; c != 1 {
			t.Errorf("posts/p%d delivered %d times", i, c)
		}
	}
}

// A replay of a document trigger on a sharded database reads every shard's
// stream and reports API versions.
func TestReplaySharded(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	logs, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	const writes = 12
	shardOf := map[string]int{}
	for i := range writes {
		path := fmt.Sprintf("posts/p%d", i)
		shardOf["documents/"+path], _ = subject.ShardOf(path, n)
		ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"i": i}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := logs.Append(ctx, path, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}
	// The candidate answers every event differently, so each one is an
	// example with its version.
	stable, _ := replayFn(t, func(string) string { return `{"writes":[{"op":"set","path":"a","data":{}}]}` })
	cand, _ := replayFn(t, func(string) string { return `{"writes":[{"op":"set","path":"b","data":{}}]}` })
	filter, _ := scope.DocumentPattern("posts/{id}")
	tr := Trigger{Name: "fn-on-post", Stream: scope.Stream(), Filter: filter, URL: "http://unused", Timeout: 2 * time.Second}
	rep, err := Replay{JS: js, Trigger: tr, Shards: n, StableURL: stable.URL, CandidateURL: cand.URL, MaxExamples: 100}.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Events != writes || rep.Results["differ"] != writes || rep.Trigger != "fn-on-post" {
		t.Fatalf("report %+v", rep)
	}
	seen := map[uint64]bool{}
	for _, ex := range rep.Examples {
		if int(ex.Seq%n) != shardOf[ex.Subject] || seen[ex.Seq] {
			t.Errorf("%s: version %d does not name shard %d, or repeats", ex.Subject, ex.Seq, shardOf[ex.Subject])
		}
		seen[ex.Seq] = true
	}

	// The limit is shared between the shards: one event from each.
	used := map[int]bool{}
	for _, k := range shardOf {
		used[k] = true
	}
	if len(used) != n {
		t.Fatalf("writes landed in %d shards; the test needs all %d", len(used), n)
	}
	rep, err = Replay{JS: js, Trigger: tr, Shards: n, StableURL: stable.URL, CandidateURL: cand.URL, Limit: 4, MaxExamples: 100}.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shards := map[int]bool{}
	for _, ex := range rep.Examples {
		shards[shardOf[ex.Subject]] = true
	}
	if rep.Events != 4 || len(shards) != n {
		t.Errorf("limit 4: %d events from %d shard(s), want one from each of %d", rep.Events, len(shards), n)
	}
	if _, err := (Replay{JS: js, Trigger: tr, Shards: n, StableURL: stable.URL, CandidateURL: cand.URL, FromSeq: 2}).Run(ctx); err == nil {
		t.Error("FromSeq accepted on a sharded database")
	}
}
