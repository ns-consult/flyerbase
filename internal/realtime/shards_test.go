package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const testShards = 4

func setupSharded(t *testing.T) fixture {
	t.Helper()
	f, start := setupShardedPaused(t)
	start()
	return f
}

// setupShardedPaused is setupSharded with the projection not yet running:
// writes reach the log, and start begins applying them.
func setupShardedPaused(t *testing.T) (fixture, func()) {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	logs, err := commitlog.NewSharded(js, scope, testShards, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	start := func() {
		go func() {
			_ = (&projection.Supervisor{JS: js, Scope: scope, Store: st, Shards: testShards, Poll: 50 * time.Millisecond}).Run(ctx)
			close(done)
		}()
	}
	started := false
	run := func() { started = true; start() }
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Shards: logs, Collections: map[string]string{"Post": "posts"}}
	api := &dataapi.API{Log: &commitlog.Log{JS: js, Scope: scope}, Shards: logs, Store: st, Rules: eng,
		Types: map[string]string{"posts": "Post"}, Source: "//flyerbase/test", TrustPayloadHeader: true, AllowUnindexed: true}
	data := httptest.NewServer(api.Handler())
	gw := &Gateway{API: api, JS: js, Scope: scope, Heartbeat: time.Hour}
	rt := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		rt.CloseClientConnections()
		rt.Close()
		gw.Close()
		data.Close()
		cancel()
		if started {
			<-done
		}
	})
	return fixture{data: data, rt: rt, rules: eng}, run
}

func shardOf(t *testing.T, path string) uint64 {
	t.Helper()
	k, err := subject.ShardOf(path, testShards)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(k)
}

// otherShardPost is a post id in a different shard from path.
func otherShardPost(t *testing.T, path string) string {
	for i := range 100 {
		p := fmt.Sprintf("posts/o%d", i)
		if shardOf(t, p) != shardOf(t, path) {
			return p
		}
	}
	t.Fatal("no post in another shard")
	return ""
}

// A document listener on a sharded database reads its document's shard,
// and its positions are that shard's API versions: the same numbers as the
// document's versions, which also resume it.
func TestShardedDocListener(t *testing.T) {
	f := setupSharded(t)
	const path = "posts/a1"
	k := shardOf(t, path)
	s := f.listen(t, "alice", "doc="+path, "")
	snap := s.next(t)
	if snap.kind != "snapshot" || len(snap.data["documents"].([]any)) != 0 {
		t.Fatalf("%+v", snap)
	}
	if readAt := uint64(snap.data["readAt"].(float64)); readAt != 0 && readAt%testShards != k {
		t.Errorf("snapshot readAt %d is not a position of shard %d", readAt, k)
	}
	v := f.write(t, "alice", "POST", path, doc("alice", false))
	if v%testShards != k {
		t.Fatalf("version %d not in shard %d", v, k)
	}
	ev := s.next(t)
	change(t, ev, Added, path)
	if ev.id != strconv.FormatUint(v, 10) || uint64(ev.data["version"].(float64)) != v {
		t.Fatalf("event id %s, version %v; want both %d", ev.id, ev.data["version"], v)
	}
	// Writes to other shards never reach it.
	other := otherShardPost(t, path)
	f.write(t, "alice", "POST", other, doc("alice", false))
	s.quiet(t)
	s.cancel()

	// Resuming from the change: nothing new, so no snapshot; the next
	// write arrives as a change.
	r := f.listen(t, "alice", "doc="+path, ev.id)
	if r.status != 200 {
		t.Fatalf("resume status %d", r.status)
	}
	synced(t, r.next(t))
	r.quiet(t)
	v2 := f.write(t, "alice", "PATCH", path, map[string]any{"title": "new"})
	ev2 := r.next(t)
	change(t, ev2, Modified, path)
	if ev2.id != strconv.FormatUint(v2, 10) {
		t.Fatalf("event id %s, want %d", ev2.id, v2)
	}
	r.cancel()

	// Missed a write: resuming from the first change sends a new snapshot.
	// If the projection has not applied it yet, the snapshot is no newer
	// than the token, so the resume needs none: a sync comes at once and
	// the write follows as a change.
	tok, _ := strconv.ParseUint(ev.id, 10, 64)
	m := f.listen(t, "alice", "doc="+path, ev.id)
	switch got := m.next(t); {
	case got.kind == "snapshot" && got.data["documents"].([]any)[0].(map[string]any)["version"].(float64) == float64(v2):
	case got.kind == "sync":
		// The sync is honest: it claims no more than the projection had
		// applied, which is at least the token (the read waits for it) and
		// before the missed write, so the write still follows.
		if pos := uint64(got.data["position"].(float64)); pos < tok || pos >= v2 {
			t.Fatalf("sync at %d, want in [%d, %d)", pos, tok, v2)
		}
		if c := m.next(t); c.kind != "change" || c.id != strconv.FormatUint(v2, 10) {
			t.Fatalf("after sync: %+v, want the change at %d", c, v2)
		}
	default:
		t.Fatalf("%+v", got)
	}
	m.cancel()

	// A token of another shard cannot be this listener's.
	if b := f.listen(t, "alice", "doc="+path, strconv.FormatUint(v+1, 10)); b.status != 400 {
		t.Errorf("wrong-shard resume: status %d, want 400", b.status)
	}
}

// postsInEveryShard returns a post path in each shard, by shard.
func postsInEveryShard(t *testing.T, prefix string) []string {
	out := make([]string, testShards)
	for i, left := 0, testShards; left > 0; i++ {
		p := fmt.Sprintf("posts/%s%d", prefix, i)
		if k := shardOf(t, p); out[k] == "" {
			out[k], left = p, left-1
		}
	}
	return out
}

// A query listener on a sharded database keeps one position per shard: its
// event ids are dotted tokens, snapshot and sync carry positions, and
// readAt stays a conservative number for clients that know only numbers.
func TestShardedQueryListener(t *testing.T) {
	f := setupSharded(t)
	q := "query=" + url.QueryEscape(`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`)
	s := f.listen(t, "alice", q, "")
	snap := s.next(t)
	pos, _ := snap.data["positions"].([]any)
	if snap.kind != "snapshot" || len(pos) != testShards || snap.data["readAt"].(float64) != 0 {
		t.Fatalf("%+v", snap)
	}
	if snap.id != "0.0.0.0" {
		t.Errorf("snapshot id %q, want 0.0.0.0", snap.id)
	}

	paths := postsInEveryShard(t, "q")
	tokens := map[string]string{}
	for _, p := range paths {
		v := f.write(t, "alice", "POST", p, doc("alice", true))
		ev := s.next(t)
		change(t, ev, Added, p)
		parts := strings.Split(ev.id, ".")
		k := v % testShards
		if len(parts) != testShards || parts[k] != strconv.FormatUint(v/testShards, 10) {
			t.Fatalf("%s: event id %q does not move shard %d to %d", p, ev.id, k, v/testShards)
		}
		tokens[p] = ev.id
	}
	last := tokens[paths[testShards-1]]
	s.cancel()

	// Resuming from the last token: nothing missed, so no snapshot, and
	// the next write in any shard arrives.
	r := f.listen(t, "alice", q, last)
	if r.status != 200 {
		t.Fatalf("resume status %d", r.status)
	}
	synced(t, r.next(t))
	r.quiet(t)
	f.write(t, "alice", "PATCH", paths[0], map[string]any{"title": "again"})
	change(t, r.next(t), Modified, paths[0])
	// Other owners' posts never reach the view.
	f.write(t, "bob", "POST", "posts/bob1", doc("bob", true))
	r.quiet(t)
	r.cancel()

	// Resuming from the first token missed writes in other shards: a new
	// snapshot, with every post.
	m := f.listen(t, "alice", q, tokens[paths[0]])
	got := m.next(t)
	if got.kind != "snapshot" {
		t.Fatalf("%+v", got)
	}
	// The projection may not have applied every write yet; those follow as
	// changes, so the view ends with every post.
	seen := snapshotPaths(got.data)
	for len(seen) < testShards {
		ev := m.next(t)
		if ev.kind != "change" || ev.data["type"] != Added {
			t.Fatalf("%+v", ev)
		}
		seen[ev.data["path"].(string)] = true
	}
	m.cancel()

	for _, bad := range []string{"1.2.3", "a.b.c.d", "7"} {
		if b := f.listen(t, "alice", q, bad); b.status != 400 {
			t.Errorf("token %q: status %d, want 400", bad, b.status)
		}
	}
}

// A client resuming from a token the projection has not reached yet holds
// documents the projection's snapshot lacks. The listener must wait for
// the projection rather than start from a view without them: a change to
// one of them is then "modified", not "added".
func TestShardedQueryListenerResumeAheadOfProjection(t *testing.T) {
	f, start := setupShardedPaused(t)
	q := "query=" + url.QueryEscape(`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`)
	paths := postsInEveryShard(t, "q")
	tok := make([]string, testShards)
	for _, p := range paths {
		v := f.write(t, "alice", "POST", p, doc("alice", true))
		tok[v%testShards] = strconv.FormatUint(v/testShards, 10)
	}
	// The projection starts only after the listener has asked for its view.
	time.AfterFunc(300*time.Millisecond, start)
	r := f.listen(t, "alice", q, strings.Join(tok, "."))
	if r.status != 200 {
		t.Fatalf("resume status %d", r.status)
	}
	synced(t, r.next(t))
	r.quiet(t)
	f.write(t, "alice", "PATCH", paths[0], map[string]any{"title": "again"})
	change(t, r.next(t), Modified, paths[0])
}

func TestPosition(t *testing.T) {
	p := position{vec: []uint64{3, 9, 4, 7}}
	if p.num() != 12 || p.token() != "3.9.4.7" {
		t.Errorf("num %d token %q", p.num(), p.token())
	}
	q := p.advance(5*4 + 2) // shard 2, seq 5
	if q.token() != "3.9.5.7" || p.token() != "3.9.4.7" {
		t.Errorf("advance: %q, original now %q", q.token(), p.token())
	}
	if q.advance(1*4+1).token() != "3.9.5.7" {
		t.Error("advance moved a shard backwards")
	}
	if m := q.sync(); m["position"] != uint64(12) || len(m["positions"].([]uint64)) != 4 {
		t.Errorf("sync %v", m)
	}
	one := position{n: 42}
	if one.num() != 42 || one.token() != "42" || one.advance(50).n != 50 || one.sync()["positions"] != nil {
		t.Errorf("scalar position %+v", one)
	}
	if v, err := parseVector("3.9.4.7", 4); err != nil || v[1] != 9 {
		t.Errorf("parse %v %v", v, err)
	}
	for _, bad := range []string{"3.9.4", "3.x.4.7", ""} {
		if _, err := parseVector(bad, 4); err == nil {
			t.Errorf("parse %q accepted", bad)
		}
	}
}

// Over the WebSocket a query listener on a sharded database sends its
// per-shard position as each message's token, and resumes from one.
func TestShardedQueryListenerWebSocket(t *testing.T) {
	f := setupSharded(t)
	q := json.RawMessage(`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`)
	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: token("alice")})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("%+v", m)
	}
	c.send(ClientMessage{Type: "listen", ID: "q", Query: q})
	if m := c.next(); m.Type != "snapshot" || m.Token != "0.0.0.0" {
		t.Fatalf("%+v", m)
	}
	paths := postsInEveryShard(t, "w")
	var tokens []string
	for _, p := range paths {
		v := f.write(t, "alice", "POST", p, doc("alice", true))
		m := c.next()
		wsChange(t, m, "q", Added, p)
		parts := strings.Split(m.Token, ".")
		k := v % testShards
		if len(parts) != testShards || parts[k] != strconv.FormatUint(v/testShards, 10) {
			t.Fatalf("%s: token %q does not move shard %d to %d", p, m.Token, k, v/testShards)
		}
		vec, _ := parseVector(m.Token, testShards)
		if m.Seq != (position{vec: vec}).num() {
			t.Errorf("seq %d, want min * shards of %q", m.Seq, m.Token)
		}
		tokens = append(tokens, m.Token)
	}
	c.send(ClientMessage{Type: "unlisten", ID: "q"})

	// Resume from the last token: a sync, not a snapshot.
	c.send(ClientMessage{Type: "listen", ID: "r", Query: q, Resume: tokens[len(tokens)-1]})
	if m := c.next(); m.Type != "sync" || m.Token != tokens[len(tokens)-1] {
		t.Fatalf("%+v", m)
	}
	// Resume from the first token missed writes: a new snapshot.
	c.send(ClientMessage{Type: "listen", ID: "m", Query: q, Resume: tokens[0]})
	m := c.next()
	if m.Type != "snapshot" || m.Target != "m" {
		t.Fatalf("%+v", m)
	}
	// The projection may not have applied every write yet; then the
	// snapshot's position for those shards is behind and the writes follow.
	seen := snapshotPaths(m.Data.(map[string]any))
	for len(seen) < testShards {
		m := c.next()
		d, _ := m.Data.(map[string]any)
		if m.Type != "change" || m.Target != "m" || d["type"] != Added {
			t.Fatalf("%+v", m)
		}
		seen[d["path"].(string)] = true
	}
	// A bad token is an error for that target.
	c.send(ClientMessage{Type: "listen", ID: "bad", Query: q, Resume: "1.2"})
	if m := c.next(); m.Type != "error" || m.Target != "bad" || m.Status != 400 {
		t.Fatalf("%+v", m)
	}
}

// snapshotPaths is the set of document paths in a snapshot's data.
func snapshotPaths(data map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, d := range data["documents"].([]any) {
		out[d.(map[string]any)["path"].(string)] = true
	}
	return out
}
