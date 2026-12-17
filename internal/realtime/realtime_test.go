package realtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

type fixture struct {
	data, rt *httptest.Server
}

func setup(t *testing.T) fixture {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = projection.RulesLoader{Store: st, Collections: map[string]string{"Post": "posts"}}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: map[string]string{"posts": "Post"},
		Source: "//flyerbase/test", TrustPayloadHeader: true, AllowUnindexed: true}
	data := httptest.NewServer(api.Handler())
	gw := &Gateway{API: api, JS: js, Scope: scope, Heartbeat: time.Hour}
	rt := httptest.NewServer(gw.Handler())
	t.Cleanup(func() { rt.CloseClientConnections(); rt.Close(); data.Close(); cancel(); <-done })
	return fixture{data: data, rt: rt}
}

func token(who string) string {
	b, _ := json.Marshal(dataapi.Claims{Sub: who})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (f fixture) write(t *testing.T, who, method, path string, body any) uint64 {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, f.data.URL+"/v1/documents/"+path, bytes.NewReader(b))
	req.Header.Set(dataapi.PayloadHeader, token(who))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %v", method, path, res.StatusCode, out)
	}
	return uint64(out["version"].(float64))
}

type sseEvent struct {
	id   string
	kind string
	data map[string]any
}

type stream struct {
	events chan sseEvent
	status int
	cancel func()
}

func (f fixture) listen(t *testing.T, who, params, lastID string) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", f.rt.URL+"/v1/listen?"+params, nil)
	req.Header.Set(dataapi.PayloadHeader, token(who))
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	s := &stream{events: make(chan sseEvent, 100), status: res.StatusCode, cancel: cancel}
	t.Cleanup(cancel)
	go func() {
		defer func() { _ = res.Body.Close() }()
		sc := bufio.NewScanner(res.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				ev.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				ev.kind = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data)
			case line == "":
				s.events <- ev
				ev = sseEvent{}
			}
		}
		close(s.events)
	}()
	return s
}

func (s *stream) next(t *testing.T) sseEvent {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatal("stream closed")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return sseEvent{}
}

func (s *stream) quiet(t *testing.T) {
	t.Helper()
	select {
	case ev := <-s.events:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

func change(t *testing.T, ev sseEvent, typ, path string) {
	t.Helper()
	if ev.kind != "change" || ev.data["type"] != typ || ev.data["path"] != path {
		t.Fatalf("want %s %s, got %+v", typ, path, ev)
	}
}

func doc(owner string, published bool) map[string]any {
	return map[string]any{"owner": owner, "visibility": "public", "published": published, "readers": []any{}, "title": "t"}
}

func TestQueryListener(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", false))
	v := f.write(t, "bob", "POST", "posts/b0", doc("bob", true))
	// Make sure the snapshot sees both.
	time.Sleep(200 * time.Millisecond)

	q := url.Values{"query": {`{"collection":"posts","limit":10}`}}.Encode()
	s := f.listen(t, "alice", q, "")
	if s.status != 200 {
		t.Fatalf("status %d", s.status)
	}
	snap := s.next(t)
	if snap.kind != "snapshot" || len(snap.data["documents"].([]any)) != 2 || uint64(snap.data["readAt"].(float64)) < v {
		t.Fatalf("%+v", snap)
	}

	f.write(t, "bob", "POST", "posts/b1", doc("bob", false)) // bob's draft: not alice's to list
	f.write(t, "bob", "POST", "posts/b2", doc("bob", true))  // published: added
	change(t, s.next(t), Added, "posts/b2")
	f.write(t, "alice", "PATCH", "posts/a1?updateMask=title", map[string]any{"title": "new"})
	mod := s.next(t)
	change(t, mod, Modified, "posts/a1")
	if mod.data["data"].(map[string]any)["title"] != "new" {
		t.Fatalf("%+v", mod)
	}
	f.write(t, "bob", "PATCH", "posts/b2?updateMask=published", map[string]any{"published": false}) // leaves alice's view
	rem := s.next(t)
	change(t, rem, Removed, "posts/b2")
	f.write(t, "alice", "DELETE", "posts/a1", nil)
	change(t, s.next(t), Removed, "posts/a1")
	s.quiet(t)
	s.cancel()

	// Resume from the first change: no snapshot, the rest replayed.
	r := f.listen(t, "alice", q, rem.id)
	change(t, r.next(t), Removed, "posts/a1")
	r.quiet(t)

	// A filtered query: only changes that match it.
	fq := url.Values{"query": {`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"bob"}]}`}}.Encode()
	b := f.listen(t, "alice", fq, "")
	if ev := b.next(t); ev.kind != "snapshot" || len(ev.data["documents"].([]any)) != 1 {
		t.Fatalf("%+v", ev)
	}
	f.write(t, "alice", "POST", "posts/a2", doc("alice", true))
	f.write(t, "bob", "POST", "posts/b3", doc("bob", true))
	change(t, b.next(t), Added, "posts/b3")
}

func TestDocListener(t *testing.T) {
	f := setup(t)
	s := f.listen(t, "alice", "doc=posts/a1", "")
	if ev := s.next(t); ev.kind != "snapshot" || len(ev.data["documents"].([]any)) != 0 {
		t.Fatalf("%+v", ev)
	}
	v := f.write(t, "alice", "POST", "posts/a1", doc("alice", false))
	ev := s.next(t)
	change(t, ev, Added, "posts/a1")
	if ev.id != fmt.Sprint(v) {
		t.Fatalf("event id %s, want %d", ev.id, v)
	}
	f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	s.quiet(t)

	// bob cannot get alice's private draft: the snapshot is refused.
	time.Sleep(100 * time.Millisecond)
	if b := f.listen(t, "bob", "doc=posts/a1", ""); b.status != 403 {
		t.Fatalf("status %d", b.status)
	}
}

func TestBadListen(t *testing.T) {
	f := setup(t)
	for _, p := range []string{"", "doc=posts", "query=nope", `query={"collection":"posts","limit":5000}`, "doc=posts/a&query={}"} {
		if s := f.listen(t, "alice", p, ""); s.status != 400 {
			t.Errorf("%q: %d", p, s.status)
		}
	}
	if s := f.listen(t, "alice", "doc=posts/a1", "x"); s.status != 400 {
		t.Errorf("bad resume token: %d", s.status)
	}
}
