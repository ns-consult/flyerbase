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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

type fixture struct {
	gw       *Gateway
	data, rt *httptest.Server
	rules    *rules.Engine
	users    *fakeUsers
}

func setup(t *testing.T) fixture {
	t.Helper()
	return setupWith(t, true)
}

// setupStopped is setup without a projection that runs.
func setupStopped(t *testing.T) fixture {
	t.Helper()
	return setupWith(t, false)
}

func setupWith(t *testing.T, project bool) fixture {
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
		if project {
			_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		}
		close(done)
	}()
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
	users := &fakeUsers{m: map[string]caller.LiveUser{}, subs: map[int]func(string){}}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: map[string]string{"posts": "Post"},
		Source: "//flyerbase/test", TrustPayloadHeader: true, AllowUnindexed: true, Live: users}
	data := httptest.NewServer(api.Handler())
	gw := &Gateway{API: api, JS: js, Scope: scope, Heartbeat: time.Hour, Users: users}
	rt := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		rt.CloseClientConnections()
		rt.Close()
		gw.Close()
		data.Close()
		cancel()
		<-done
	})
	return fixture{data: data, rt: rt, rules: eng, users: users, gw: gw}
}

// fakeUsers stands in for liveauth.Watcher.
type fakeUsers struct {
	mu   sync.Mutex
	m    map[string]caller.LiveUser
	subs map[int]func(string)
	n    int
	// afterLookup runs once, after the next Lookup has read its answer.
	afterLookup func()
}

func (f *fakeUsers) Lookup(uid string) (caller.LiveUser, bool) {
	f.mu.Lock()
	u, ok := f.m[uid]
	hook := f.afterLookup
	f.afterLookup = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return u, ok
}

func (f *fakeUsers) Subscribe(fn func(string)) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.n
	f.n++
	f.subs[id] = fn
	return func() {
		f.mu.Lock()
		delete(f.subs, id)
		f.mu.Unlock()
	}
}

func (f *fakeUsers) set(uid string, u caller.LiveUser) {
	f.mu.Lock()
	f.m[uid] = u
	var fns []func(string)
	for _, fn := range f.subs {
		fns = append(fns, fn)
	}
	f.mu.Unlock()
	for _, fn := range fns {
		fn(uid)
	}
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

// caughtUp waits until the projection has every write so far, so that the
// next listener's snapshot shows them.
func (f fixture) caughtUp(t *testing.T) {
	t.Helper()
	head, err := f.gw.API.Log.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.gw.API.Store.WaitFor(t.Context(), head, 30*time.Second); err != nil {
		t.Fatal(err)
	}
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
	return f.listenToken(t, token(who), params, lastID)
}

func (f fixture) listenToken(t *testing.T, tok, params, lastID string) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", f.rt.URL+"/v1/listen?"+params, nil)
	req.Header.Set(dataapi.PayloadHeader, tok)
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

// synced checks that a resumed listener that missed nothing starts with a sync.
func synced(t *testing.T, ev sseEvent) {
	t.Helper()
	if ev.kind != "sync" {
		t.Fatalf("want sync, got %+v", ev)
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
	f.caughtUp(t)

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

	// Resume from the first change: posts/a1 changed since, so the client
	// gets a fresh snapshot.
	r := f.listen(t, "alice", q, rem.id)
	if ev := r.next(t); ev.kind != "snapshot" || len(ev.data["documents"].([]any)) != 1 {
		t.Fatalf("%+v", ev)
	}
	r.cancel()
	// Resume from the last change: nothing since, so no snapshot.
	last := f.listen(t, "alice", q, fmt.Sprint(f.write(t, "bob", "POST", "posts/b9", doc("bob", false))))
	synced(t, last.next(t))
	last.quiet(t)
	f.write(t, "bob", "PATCH", "posts/b9?updateMask=published", map[string]any{"published": true})
	change(t, last.next(t), Added, "posts/b9")
	last.cancel()

	// A filtered query: only changes that match it.
	fq := url.Values{"query": {`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"bob"}]}`}}.Encode()
	f.caughtUp(t)
	b := f.listen(t, "alice", fq, "")
	if ev := b.next(t); ev.kind != "snapshot" || len(ev.data["documents"].([]any)) != 2 {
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
	f.caughtUp(t)
	if b := f.listen(t, "bob", "doc=posts/a1", ""); b.status != 403 {
		t.Fatalf("status %d", b.status)
	}
}

// With sync=progress a listener hears how far the log has moved past it,
// at once: a write elsewhere brings a sync at that write's position, which
// resumes without missing the listener's own later changes.
func TestProgressSync(t *testing.T) {
	f := setup(t)
	s := f.listen(t, "alice", "doc=posts/a1&sync=progress", "")
	if ev := s.next(t); ev.kind != "snapshot" {
		t.Fatalf("%+v", ev)
	}
	vb := f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	ev := s.next(t)
	for ev.kind == "sync" && ev.id != fmt.Sprint(vb) {
		ev = s.next(t) // an earlier progress sync
	}
	if ev.kind != "sync" || ev.data["position"] != float64(vb) {
		t.Fatalf("after a write elsewhere: %+v, want a sync at %d", ev, vb)
	}
	va := f.write(t, "alice", "POST", "posts/a1", doc("alice", false))
	change(t, s.next(t), Added, "posts/a1")
	s.cancel()

	// The sync's position is a resume token: the write after it comes
	// again, as a change or in a snapshot.
	r := f.listen(t, "alice", "doc=posts/a1", fmt.Sprint(vb))
	ev = r.next(t)
	for ev.kind == "sync" {
		ev = r.next(t)
	}
	if ev.id != fmt.Sprint(va) || (ev.kind != "change" && ev.kind != "snapshot") {
		t.Fatalf("resumed from %d: %+v, want the write at %d", vb, ev, va)
	}
}

// A query also hears of a write to its collection that doesn't concern its
// view, such as to a document that it doesn't find.
func TestProgressSyncOfQuery(t *testing.T) {
	f := setup(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}]}`}, "sync": {"progress"}}.Encode()
	s := f.listen(t, "alice", q, "")
	if ev := s.next(t); ev.kind != "snapshot" {
		t.Fatalf("%+v", ev)
	}
	v := f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	ev := s.next(t)
	for ev.kind == "sync" && ev.id != fmt.Sprint(v) {
		ev = s.next(t) // an earlier progress sync
	}
	if ev.kind != "sync" || ev.data["position"] != float64(v) {
		t.Fatalf("after a write that it doesn't find: %+v, want a sync at %d", ev, v)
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

func numbered(owner string, n int) map[string]any {
	d := doc(owner, false)
	d["title"] = fmt.Sprintf("t%d", n)
	return d
}

func paths(t *testing.T, ev sseEvent) []string {
	t.Helper()
	var out []string
	for _, d := range ev.data["documents"].([]any) {
		out = append(out, d.(map[string]any)["path"].(string))
	}
	return out
}

func TestLimitWindow(t *testing.T) {
	f := setup(t)
	for i := 1; i <= 5; i++ {
		f.write(t, "alice", "POST", fmt.Sprintf("posts/a%d", i), numbered("alice", i))
	}
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":3,"where":[{"field":"owner","op":"==","value":"alice"}],"orderBy":[{"field":"title"}]}`}}.Encode()
	s := f.listen(t, "alice", q, "")
	if s.status != 200 {
		t.Fatalf("status %d", s.status)
	}
	snap := s.next(t)
	if got := paths(t, snap); fmt.Sprint(got) != "[posts/a1 posts/a2 posts/a3]" {
		t.Fatalf("snapshot %v", got)
	}

	// A document that sorts first pushes the last one out.
	f.write(t, "alice", "POST", "posts/a0", numbered("alice", 0))
	rm, add := s.next(t), s.next(t)
	change(t, rm, Removed, "posts/a3")
	change(t, add, Added, "posts/a0")
	if rm.data["more"] != true || rm.data["newIndex"] != -1.0 || add.data["more"] != nil || add.data["newIndex"] != 0.0 || rm.id != snap.id || add.id == snap.id {
		t.Fatalf("one event's changes: %+v %+v", rm, add)
	}
	// Removing one refills the window from the projection.
	f.write(t, "alice", "DELETE", "posts/a1", nil)
	change(t, s.next(t), Removed, "posts/a1")
	change(t, s.next(t), Added, "posts/a3")
	// A document past the end of a full window is not sent.
	f.write(t, "alice", "POST", "posts/a9", numbered("alice", 9))
	s.quiet(t)
	// One that moves past the end leaves, and the next one comes in.
	f.write(t, "alice", "PATCH", "posts/a2?updateMask=title", map[string]any{"title": "tz"})
	change(t, s.next(t), Removed, "posts/a2")
	change(t, s.next(t), Added, "posts/a4")
	// Moving within the window is a modification.
	f.write(t, "alice", "PATCH", "posts/a4?updateMask=title", map[string]any{"title": "a"})
	if mod := s.next(t); mod.data["newIndex"] != 0.0 {
		t.Fatalf("%+v", mod)
	}
	s.quiet(t)
}

// TestRulesChangeKeepsListener releases a ruleset without the public list
// rule: bob's published post leaves alice's view and the listener stays
// open.
func TestRulesChangeKeepsListener(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", false))
	f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10}`}}.Encode()
	s := f.listen(t, "alice", q, "")
	if got := paths(t, s.next(t)); len(got) != 2 {
		t.Fatalf("snapshot %v", got)
	}
	// Prime the listener's ruleset revision.
	f.write(t, "alice", "PATCH", "posts/a1?updateMask=title", map[string]any{"title": "x"})
	change(t, s.next(t), Modified, "posts/a1")

	dir := t.TempDir()
	src := "../rules/testdata/ruleset"
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == "08-query-constraint.cedar" {
			b = []byte(strings.Replace(string(b), `@id("list-published")`+"\npermit", `@id("list-published")`+"\nforbid", 1))
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.rules.Use(rs)

	f.write(t, "alice", "PATCH", "posts/a1?updateMask=title", map[string]any{"title": "y"})
	// The new rules forbid listing published posts: bob's leaves alice's
	// view, and her own draft (owner rule) stays.
	got := map[string]string{}
	for range 2 {
		ev := s.next(t)
		if ev.kind != "change" {
			t.Fatalf("%+v", ev)
		}
		got[ev.data["path"].(string)] = ev.data["type"].(string)
	}
	if got["posts/b1"] != Removed || got["posts/a1"] != Modified {
		t.Fatalf("%v", got)
	}
	s.quiet(t)
}

func TestSubjectMatches(t *testing.T) {
	for _, c := range []struct {
		f, s string
		want bool
	}{
		{"a.b.c", "a.b.c", true}, {"a.b.c", "a.b", false}, {"a.b", "a.b.c", false},
		{"a.*.c", "a.x.c", true}, {"a.*", "a.x.c", false}, {"a.>", "a.x.c", true},
		{"a.>", "a", false}, {"a.b.*", "a.c.d", false},
	} {
		if got := subjectMatches(c.f, c.s); got != c.want {
			t.Errorf("%s %s: %v", c.f, c.s, got)
		}
	}
}

func TestLiveRolesReauthorizeListeners(t *testing.T) {
	f := setup(t)
	f.users.set("mod", caller.LiveUser{Roles: []string{"admin"}})
	f.write(t, "bob", "POST", "posts/b1", map[string]any{"owner": "bob", "visibility": "private", "published": false, "readers": []any{}, "title": "t"})
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10}`}}.Encode()
	s := f.listen(t, "mod", q, "")
	if got := paths(t, s.next(t)); len(got) != 1 {
		t.Fatalf("admin snapshot %v", got)
	}
	other := f.listen(t, "bob", q, "")
	if got := paths(t, other.next(t)); len(got) != 1 {
		t.Fatalf("bob's snapshot %v", got)
	}
	// mod loses admin: bob's private post leaves the view, with no new token.
	f.users.set("mod", caller.LiveUser{})
	change(t, s.next(t), Removed, "posts/b1")
	other.quiet(t) // another user's listener is untouched

	// Disabled: the listener ends with an error.
	f.users.set("mod", caller.LiveUser{Disabled: true})
	if ev := s.next(t); ev.kind != "error" || ev.data["status"] != float64(401) {
		t.Fatalf("want 401 error, got %+v", ev)
	}
	if ev, ok := <-s.events; ok {
		t.Fatalf("stream still open: %+v", ev)
	}
	// And a new listener is refused.
	if s := f.listen(t, "mod", q, ""); s.status != 401 {
		t.Fatalf("disabled user listens: %d", s.status)
	}
}

func TestSignedOutEverywhereEndsListeners(t *testing.T) {
	f := setup(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10}`}}.Encode()
	s, other := f.listen(t, "mod", q, ""), f.listen(t, "bob", q, "")
	s.next(t)
	other.next(t)
	f.users.set("mod", caller.LiveUser{ValidSince: time.Now()})
	if ev := s.next(t); ev.kind != "error" || ev.data["status"] != float64(401) {
		t.Fatalf("want 401 error, got %+v", ev)
	}
	if ev, ok := <-s.events; ok {
		t.Fatalf("stream still open: %+v", ev)
	}
	other.quiet(t)
	if s := f.listen(t, "mod", q, ""); s.status != 401 {
		t.Fatalf("listening with the token from before: %d", s.status)
	}
}

// flushHook is a ResponseWriter that runs fn right after the first flush,
// before the handler goes on.
type flushHook struct {
	http.ResponseWriter
	once sync.Once
	fn   func()
}

func (h *flushHook) Flush() {
	h.ResponseWriter.(http.Flusher).Flush()
	h.once.Do(h.fn)
}

// A role change while a listener opens takes effect on it: right after the
// caller was authenticated, and right after the snapshot was sent.
func TestLiveRolesChangeWhileOpening(t *testing.T) {
	f := setup(t)
	f.write(t, "bob", "POST", "posts/b1", map[string]any{"owner": "bob", "visibility": "private", "published": false, "readers": []any{}, "title": "t"})
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10}`}}.Encode()
	admin, none := caller.LiveUser{Roles: []string{"admin"}}, caller.LiveUser{}
	hookLookup := func(fn func()) {
		f.users.mu.Lock()
		f.users.afterLookup = fn
		f.users.mu.Unlock()
	}

	f.users.set("mod", admin)
	hookLookup(func() { f.users.set("mod", none) })
	if got := paths(t, f.listen(t, "mod", q, "").next(t)); len(got) != 0 {
		t.Fatalf("snapshot with the old roles: %v", got)
	}
	f.users.set("mod", admin)
	hookLookup(func() { f.users.set("mod", caller.LiveUser{Disabled: true}) })
	if s := f.listen(t, "mod", q, ""); s.status != 401 {
		t.Fatalf("disabled user listens: %d", s.status)
	}

	f.users.set("mod", admin)
	inner := f.rt.Config.Handler
	hooked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(&flushHook{ResponseWriter: w, fn: func() { f.users.set("mod", none) }}, r)
	}))
	t.Cleanup(func() { hooked.CloseClientConnections(); hooked.Close() })
	s := fixture{rt: hooked}.listen(t, "mod", q, "")
	if got := paths(t, s.next(t)); len(got) != 1 {
		t.Fatalf("admin snapshot %v", got)
	}
	change(t, s.next(t), Removed, "posts/b1")

	// The same on a WebSocket, whose token comes in a message.
	f.users.set("mod", admin)
	c := f.dial(t)
	hookLookup(func() { f.users.set("mod", none) })
	c.send(ClientMessage{Type: "auth", Token: token("mod")})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("%+v", m)
	}
	c.send(ClientMessage{Type: "listen", ID: "a", Query: json.RawMessage(`{"collection":"posts","limit":10}`)})
	if m := c.next(); m.Type != "snapshot" || len(m.Data.(map[string]any)["documents"].([]any)) != 0 {
		t.Fatalf("snapshot with the old roles: %+v", m)
	}
	// And with the token in the header of the request that opens it.
	f.users.set("mod", admin)
	hookLookup(func() { f.users.set("mod", none) })
	c = f.dialWith(t, http.Header{dataapi.PayloadHeader: {token("mod")}})
	c.send(ClientMessage{Type: "listen", ID: "a", Query: json.RawMessage(`{"collection":"posts","limit":10}`)})
	if m := c.next(); m.Type != "snapshot" || len(m.Data.(map[string]any)["documents"].([]any)) != 0 {
		t.Fatalf("snapshot with the old roles: %+v", m)
	}
}

// TestOrAndDocumentIDListener: a listener's OR and document id filters
// match changes as the query does (#319).
func TestOrAndDocumentIDListener(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", true))
	f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	f.caughtUp(t)
	q := url.Values{"query": {`{"collection":"posts","limit":10,"where":[{"or":[` +
		`{"field":"owner","op":"==","value":"alice"},{"field":"__name__","op":"in","value":["b2","posts/b3"]}]}]}`}}.Encode()
	s := f.listen(t, "alice", q, "")
	if s.status != 200 {
		t.Fatalf("status %d", s.status)
	}
	if ev := s.next(t); ev.kind != "snapshot" || len(ev.data["documents"].([]any)) != 1 {
		t.Fatalf("%+v", ev)
	}
	f.write(t, "bob", "POST", "posts/b9", doc("bob", true)) // matches neither
	f.write(t, "bob", "POST", "posts/b3", doc("bob", true)) // by id
	change(t, s.next(t), Added, "posts/b3")
	f.write(t, "alice", "POST", "posts/a2", doc("alice", true)) // by owner
	change(t, s.next(t), Added, "posts/a2")
	s.quiet(t)
	s.cancel()
}

// A document without fields is sent as {}; a removal has no data.
func TestChangeData(t *testing.T) {
	for want, c := range map[string]Change{
		`"data":{}`:   {Type: Added, Data: map[string]any{}},
		`"newIndex":`: {Type: Removed},
	} {
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) || strings.Contains(string(b), `"data"`) != (c.Data != nil) {
			t.Errorf("%s", b)
		}
	}
}
