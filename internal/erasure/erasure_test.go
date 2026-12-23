package erasure

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

type fixture struct {
	api   *dataapi.API
	js    jetstream.JetStream
	store *projection.Store
	er    *Eraser
}

func setup(t *testing.T, shards int) fixture {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	api := &dataapi.API{Log: &commitlog.Log{JS: js, Scope: scope}, Store: st,
		Types: map[string]string{"posts": "Post"}, Source: "//flyerbase/test", AllowUnindexed: true}
	if shards > 1 {
		logs, err := commitlog.NewSharded(js, scope, shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := logs.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		api.Shards = logs
	} else if err := api.Log.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Supervisor{JS: js, Scope: scope, Store: st, Shards: shards, Poll: 50 * time.Millisecond}).Run(ctx)
		close(done)
	}()
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	api.Rules = rules.New(rs)
	t.Cleanup(func() { cancel(); <-done })
	return fixture{api: api, js: js, store: st,
		er: &Eraser{API: api, JS: js, Scope: scope, Shards: shards, Timeout: 10 * time.Second, Poll: 20 * time.Millisecond}}
}

func post(title string) map[string]any {
	return map[string]any{"owner": "alice", "visibility": "public", "published": true, "readers": []any{}, "title": title}
}

var alice = dataapi.Principal{AuthType: event.AuthUser, ID: "alice"}

// subjectMsgs is every message left on path's subject, by type.
func (f fixture) subjectMsgs(t *testing.T, path string) []string {
	t.Helper()
	stream, subj, err := f.er.names(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.js.Stream(context.Background(), stream)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for from := uint64(1); ; {
		m, err := s.GetMsg(context.Background(), from, jetstream.WithGetMsgSubject(subj))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		typ, _ := eventType(m.Data)
		out = append(out, typ)
		from = m.Sequence + 1
	}
}

func TestErase(t *testing.T) {
	for _, shards := range []int{1, 4} {
		t.Run(fmt.Sprintf("shards=%d", shards), func(t *testing.T) { testErase(t, shards) })
	}
}

func testErase(t *testing.T, shards int) {
	f := setup(t, shards)
	ctx := context.Background()
	w, err := f.api.Create(ctx, alice, "posts/p1", post("draft"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"one", "two"} {
		if w, err = f.api.Update(ctx, alice, "posts/p1", map[string]any{"title": title}, nil, w.Version, ""); err != nil {
			t.Fatal(err)
		}
	}
	other, err := f.api.Create(ctx, alice, "posts/p2", post("kept"), "")
	if err != nil {
		t.Fatal(err)
	}

	res, err := f.er.Erase(ctx, "posts/p1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Erased || res.Removed != 3 {
		t.Fatalf("%+v, want erased with 3 earlier events removed", res)
	}
	if got := f.subjectMsgs(t, "posts/p1"); len(got) != 1 || got[0] != event.DocumentErased {
		t.Fatalf("left on the subject: %v", got)
	}
	// Read at the erased event's version: Erase waits for the log's durable
	// readers, not for a projection read to reflect it.
	erased := commitlog.Version{Seq: res.ErasedSeq}
	if shards > 1 {
		if erased.Shard, err = subject.ShardOf("posts/p1", shards); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.api.Get(ctx, alice, "posts/p1", erased.Encode(shards)); !errors.Is(err, dataapi.ErrNotFound) {
		t.Fatalf("read after erasure: %v", err)
	}
	// Other documents are untouched, and the path can be created again.
	if got := f.subjectMsgs(t, "posts/p2"); len(got) != 1 || got[0] != event.DocumentCreated {
		t.Fatalf("posts/p2: %v", got)
	}
	if d, err := f.api.Get(ctx, alice, "posts/p2", other.Version); err != nil || d.Data["title"] != "kept" {
		t.Fatalf("posts/p2: %+v %v", d, err)
	}
	if _, err := f.api.Create(ctx, alice, "posts/p1", post("new"), ""); err != nil {
		t.Fatalf("create after erasure: %v", err)
	}
}

// Erase is idempotent, and erasing a missing document removes nothing.
func TestEraseAgain(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	if _, err := f.api.Create(ctx, alice, "posts/p1", post("a"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.er.Erase(ctx, "posts/p1"); err != nil {
		t.Fatal(err)
	}
	res, err := f.er.Erase(ctx, "posts/p1")
	if err != nil || res.Erased || res.Removed != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}
	if res, err := f.er.Erase(ctx, "posts/never"); err != nil || res.Erased || res.Removed != 0 {
		t.Fatalf("missing document: %+v %v", res, err)
	}
	if got := f.subjectMsgs(t, "posts/p1"); len(got) != 1 {
		t.Fatalf("left: %v", got)
	}
}

// Earlier events stay until every durable reader has passed the erasure.
func TestEraseWaitsForReaders(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	if _, err := f.api.Create(ctx, alice, "posts/p1", post("a"), ""); err != nil {
		t.Fatal(err)
	}
	// A function's consumer that has not caught up.
	c, err := f.js.CreateConsumer(ctx, scope.Stream(), jetstream.ConsumerConfig{Durable: "slowfn", AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	f.er.Timeout = 300 * time.Millisecond
	if _, err := f.er.Erase(ctx, "posts/p1"); !errors.Is(err, ErrReadersBehind) {
		t.Fatalf("erased past a reader: %v", err)
	}
	if got := f.subjectMsgs(t, "posts/p1"); len(got) != 2 {
		t.Fatalf("earlier events removed before the reader passed: %v", got)
	}
	// The reader catches up; running again finishes the job.
	msgs, err := c.Fetch(10, jetstream.FetchMaxWait(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for m := range msgs.Messages() {
		_ = m.Ack()
	}
	f.er.Timeout = 10 * time.Second
	res, err := f.er.Erase(ctx, "posts/p1")
	if err != nil || res.Removed != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}
