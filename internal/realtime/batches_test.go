package realtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// batch commits writes as one atomic batch and returns their versions.
func (f fixture) batch(t *testing.T, who string, writes ...map[string]any) []uint64 {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"writes": writes})
	req, _ := http.NewRequest(http.MethodPost, f.data.URL+"/v1/batch", bytes.NewReader(b))
	req.Header.Set(dataapi.PayloadHeader, token(who))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out dataapi.CommitResult
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("batch: %d %v", res.StatusCode, err)
	}
	var vs []uint64
	for _, w := range out.Writes {
		vs = append(vs, w.Version)
	}
	return vs
}

func create(path string, data map[string]any) map[string]any {
	return map[string]any{"op": "create", "path": path, "data": data}
}

const ownPosts = `{"collection":"posts","limit":3,"where":[{"field":"owner","op":"==","value":"alice"}],"orderBy":[{"field":"title"}]}`

// A batch changes a listener's view once: one set of changes, all but the
// last with more and the position before the batch, the last at its end.
func TestBatchIsOneStep(t *testing.T) {
	f := setup(t)
	for i := 1; i <= 4; i++ {
		f.write(t, "alice", "POST", fmt.Sprintf("posts/a%d", i), numbered("alice", i))
	}
	f.caughtUp(t)
	s := f.listen(t, "alice", url.Values{"query": {ownPosts}}.Encode(), "")
	snap := s.next(t)
	if got := paths(t, snap); fmt.Sprint(got) != "[posts/a1 posts/a2 posts/a3]" {
		t.Fatalf("snapshot %v", got)
	}
	one := f.listen(t, "alice", "doc=posts/b1", "")
	one.next(t)
	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: token("alice")})
	c.next()
	c.send(ClientMessage{Type: "listen", ID: "q", Query: json.RawMessage(ownPosts)})
	c.next()

	// The delete makes room for a4 for a moment, and the creates push it
	// and a3 out; x sorts past the end: only the difference after all of them counts.
	vs := f.batch(t, "alice",
		map[string]any{"op": "delete", "path": "posts/a1"},
		create("posts/b1", map[string]any{"owner": "alice", "title": "a", "visibility": "public", "published": true, "readers": []any{}}),
		create("posts/b2", map[string]any{"owner": "alice", "title": "b", "visibility": "public", "published": true, "readers": []any{}}),
		create("posts/x", numbered("alice", 9)))
	end := vs[len(vs)-1]

	want := []struct {
		typ, path string
		index     float64
		version   uint64
	}{
		{Removed, "posts/a1", -1, vs[0]}, {Removed, "posts/a3", -1, 0},
		{Added, "posts/b1", 0, vs[1]}, {Added, "posts/b2", 1, vs[2]},
	}
	tx := ""
	for i, w := range want {
		ev := s.next(t)
		change(t, ev, w.typ, w.path)
		m := c.next()
		wsChange(t, m, "q", w.typ, w.path)
		if d := m.Data.(map[string]any); !reflect.DeepEqual(d, ev.data) || strconv.FormatUint(m.Seq, 10) != ev.id {
			t.Errorf("%s: WebSocket %+v, SSE %+v", w.path, m, ev)
		}
		last := i == len(want)-1
		id := snap.id
		if last {
			id = strconv.FormatUint(end, 10)
		}
		if ev.id != id || (ev.data["more"] == true) == last || ev.data["newIndex"] != w.index {
			t.Errorf("%s: %+v, want id %s, index %v, more %v", w.path, ev, id, w.index, !last)
		}
		if w.version == 0 {
			continue // pushed out by the batch, not written by it
		}
		if ev.data["version"] != float64(w.version) || ev.data["eventId"] == "" {
			t.Errorf("%s: %+v, want version %d", w.path, ev, w.version)
		}
		if id, _ := ev.data["transactionId"].(string); id == "" || tx != "" && id != tx {
			t.Errorf("%s: transaction %q after %q", w.path, id, tx)
		} else {
			tx = id
		}
	}
	s.quiet(t)

	// A listener on one of the batch's documents is at the batch's end too.
	ev := one.next(t)
	change(t, ev, Added, "posts/b1")
	if ev.id != strconv.FormatUint(end, 10) || ev.data["version"] != float64(vs[1]) {
		t.Errorf("document listener %+v, want id %d and version %d", ev, end, vs[1])
	}
}

// member is an event of an atomic batch of size events, made from the
// stored event at seq.
func (f fixture) member(t *testing.T, seq uint64, path, tx string, size int) func() {
	t.Helper()
	ev, err := f.gw.API.Log.Event(t.Context(), seq)
	if err != nil {
		t.Fatal(err)
	}
	ev.ID, ev.TransactionID, ev.TransactionSize = event.NewID(), tx, size
	b, _ := json.Marshal(ev)
	subj, err := scope.Document(path)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := f.gw.JS.Publish(t.Context(), subj, b); err != nil {
			t.Fatal(err)
		}
	}
}

// Until the rest of a batch is there, a listener hears nothing of it: no
// change and no position in the middle.
func TestBatchHeldUntilWhole(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/other", doc("alice", true))
	seq := f.write(t, "alice", "POST", "posts/a", doc("alice", true))
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`}, "sync": {"progress"}}.Encode()
	s := f.listen(t, "alice", q, "")
	s.next(t)
	other := f.listen(t, "alice", "doc=posts/other&sync=progress", "")
	other.next(t)

	f.member(t, seq, "posts/b", "tx-1", 2)()
	s.quiet(t)
	other.quiet(t)
	f.member(t, seq, "posts/c", "tx-1", 2)()
	b, c := s.next(t), s.next(t)
	change(t, b, Added, "posts/b")
	change(t, c, Added, "posts/c")
	if b.data["more"] != true || c.data["more"] != nil {
		t.Errorf("%+v %+v", b, c)
	}
	if ev := other.next(t); ev.kind != "sync" || ev.id != c.id {
		t.Errorf("a listener with nothing in the batch: %+v, want a sync at %s", ev, c.id)
	}

	// A batch that lost events (compacted, erased) is not waited for
	// without end: what the log holds of it arrives, whether the log ends
	// there or goes on with something else.
	f.member(t, seq, "posts/d", "tx-2", 2)()
	change(t, s.next(t), Added, "posts/d")
	f.member(t, seq, "posts/e", "tx-3", 3)()
	f.member(t, seq, "posts/f", "tx-4", 1)()
	e, g := s.next(t), s.next(t)
	change(t, e, Added, "posts/e")
	change(t, g, Added, "posts/f")
	if e.data["more"] != nil || e.id == g.id {
		t.Errorf("two batches in one step: %+v %+v", e, g)
	}
}

// A listener too far behind the gateway's buffer reads the log itself, and
// gets batches whole there too, with its filter on only some of the events.
func TestBatchFromCatchUp(t *testing.T) {
	f := setup(t)
	f.gw.Buffer = 1
	f.write(t, "alice", "POST", "posts/a", doc("alice", true))
	vs := f.batch(t, "alice", create("posts/b", doc("alice", true)), create("posts/c", doc("alice", true)), create("posts/d", doc("alice", true)))
	f.write(t, "alice", "POST", "posts/e", doc("alice", true))
	ctx := t.Context()
	h, err := f.gw.hub(subject.Shard{})
	if err != nil {
		t.Fatal(err)
	}
	for from := uint64(0); from < vs[2]; time.Sleep(10 * time.Millisecond) {
		h.mu.Lock()
		from = h.from
		h.mu.Unlock()
	}
	steps := make(chan step, 10)
	same := func(n uint64) uint64 { return n }
	subj, _ := scope.DocumentPattern("posts/{id}")
	if err := f.gw.feedStream(ctx, subject.Shard{}, subj, 0, same, steps); err != nil {
		t.Fatal(err)
	}
	var got [][2]uint64 // events, position
	for range 3 {
		select {
		case s := <-steps:
			got = append(got, [2]uint64{uint64(len(s.events)), s.pos})
		case <-time.After(5 * time.Second):
			t.Fatalf("only %v", got)
		}
	}
	if want := [][2]uint64{{1, vs[0] - 1}, {3, vs[2]}, {1, vs[2] + 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps %v, want %v", got, want)
	}
}

func TestShardedBatchIsOneStep(t *testing.T) {
	f := setupSharded(t)
	q := "query=" + url.QueryEscape(`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`)
	s := f.listen(t, "alice", q, "")
	snap := s.next(t)
	var in []string // two posts of one shard
	for i := 0; len(in) < 2; i++ {
		if p := fmt.Sprintf("posts/s%d", i); shardOf(t, p) == 1 {
			in = append(in, p)
		}
	}
	vs := f.batch(t, "alice", create(in[0], doc("alice", true)), create(in[1], doc("alice", true)))
	a, b := s.next(t), s.next(t)
	change(t, a, Added, in[0])
	change(t, b, Added, in[1])
	if want := fmt.Sprintf("0.%d.0.0", vs[1]/testShards); a.id != snap.id || a.data["more"] != true || b.id != want || b.data["more"] != nil {
		t.Errorf("%+v %+v, want ids %s and %s", a, b, snap.id, want)
	}
	s.quiet(t)
}

// Slow is not gone: a batch whose rest is in the log is waited for.
func TestBatchGoesOn(t *testing.T) {
	f := setup(t)
	vs := f.batch(t, "alice", create("posts/a", doc("alice", true)), create("posts/b", doc("alice", true)))
	f.write(t, "alice", "POST", "posts/c", doc("alice", true))
	log := f.gw.API.Log
	ev, err := log.Event(t.Context(), vs[0])
	if err != nil {
		t.Fatal(err)
	}
	for seq, want := range map[uint64]bool{vs[0]: true, vs[1]: false, vs[1] + 1: false} {
		if got, err := batchGoesOn(t.Context(), log, seq, ev.TransactionID); err != nil || got != want {
			t.Errorf("after %d: %v %v, want %v", seq, got, err, want)
		}
	}
}
