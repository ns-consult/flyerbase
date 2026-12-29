package liveauth_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var admin = event.Origin{AuthType: event.AuthSystem, AuthID: "test"}

func directory(t *testing.T) (*auth.Directory, *liveauth.Watcher) {
	t.Helper()
	_, js := testenv.NATS(t)
	dir := &auth.Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := dir.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	return dir, &liveauth.Watcher{JS: js, Project: "acme", Env: "dev", Retry: 50 * time.Millisecond}
}

func run(t *testing.T, w *liveauth.Watcher) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if !w.WaitReady(ctx, 5*time.Second) {
		t.Fatal("watcher not ready")
	}
}

// eventually waits up to ten seconds for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("not within 10s: %s", what)
}

func TestWatcherFollowsUsers(t *testing.T) {
	ctx := context.Background()
	dir, w := directory(t)
	// Written before the watcher starts: in memory once it is ready.
	if err := dir.Create(ctx, &auth.User{UID: "alice", Roles: []string{"admin"}}, admin); err != nil {
		t.Fatal(err)
	}
	if err := dir.Create(ctx, &auth.User{UID: "bob"}, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.SetClaims(ctx, "bob", []string{"moderator"}, nil, admin); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var changed []string
	w.Subscribe(func(uid string) {
		mu.Lock()
		changed = append(changed, uid)
		mu.Unlock()
	})
	run(t, w)
	if u, ok := w.Lookup("alice"); !ok || !slices.Equal(u.Roles, []string{"admin"}) {
		t.Fatalf("alice at start: %+v %v", u, ok)
	}
	if u, ok := w.Lookup("bob"); !ok || !slices.Equal(u.Roles, []string{"moderator"}) {
		t.Fatalf("bob at start: latest event only, got %+v %v", u, ok)
	}
	if _, ok := w.Lookup("carol"); ok {
		t.Fatal("unknown user found")
	}
	mu.Lock()
	changed = nil
	mu.Unlock()

	if _, err := dir.SetClaims(ctx, "alice", nil, nil, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "alice loses admin", func() bool { u, _ := w.Lookup("alice"); return len(u.Roles) == 0 })
	if _, err := dir.SetDisabled(ctx, "bob", true, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob disabled", func() bool { u, _ := w.Lookup("bob"); return u.Disabled })
	// Unchanged roles and flag (here, a sign-in that re-sets the same
	// claims) notify no one.
	if _, err := dir.SetClaims(ctx, "bob", []string{"moderator"}, map[string]any{"team": "x"}, admin); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(changed, []string{"alice", "bob"}) {
		t.Fatalf("notified %v", changed)
	}
}

func TestWatcherWaitsForStream(t *testing.T) {
	_, js := testenv.NATS(t)
	w := &liveauth.Watcher{JS: js, Project: "acme", Env: "dev", Retry: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()
	// No identity stream means no users yet: nothing to wait for.
	if !w.WaitReady(ctx, 5*time.Second) {
		t.Fatal("not ready without an identity stream")
	}
	dir := &auth.Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := dir.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := dir.Create(ctx, &auth.User{UID: "alice"}, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "alice seen", func() bool { _, ok := w.Lookup("alice"); return ok })
}

// TestDataAPIUsesLiveRoles is the issue's acceptance test: with tokens
// still valid, a removed role and then a disabled user take effect on the
// Data API (and its rules) within seconds.
func TestDataAPIUsesLiveRoles(t *testing.T) {
	ctx := context.Background()
	pool := testenv.Postgres(t)
	dir, w := directory(t)
	js := dir.JS
	scope := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(mctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
	if err := dir.Create(ctx, &auth.User{UID: "mod", Roles: []string{"admin"}}, admin); err != nil {
		t.Fatal(err)
	}
	run(t, w)
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: map[string]string{"posts": "Post"},
		Source: "//flyerbase/test", TrustPayloadHeader: true, Live: w}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	do := func(who string, roles []string, method, path string, body any) int {
		t.Helper()
		var rd bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = *bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, srv.URL+"/v1/documents/"+path, &rd)
		c, _ := json.Marshal(caller.Claims{Sub: who, Roles: roles})
		req.Header.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(c))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if s := do("bob", nil, "POST", "posts/b1", map[string]any{"owner": "bob", "visibility": "private", "published": false, "readers": []any{}, "title": "t"}); s != 201 {
		t.Fatalf("create: %d", s)
	}
	// The token keeps saying admin throughout; only the stream changes.
	token := []string{"admin"}
	read := 0
	eventually(t, "the projection has the post", func() bool { read = do("mod", token, "GET", "posts/b1", nil); return read != 404 })
	if read != 200 {
		t.Fatalf("admin read: %d", read)
	}
	if _, err := dir.SetClaims(ctx, "mod", nil, nil, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "role removal refuses the read", func() bool { return do("mod", token, "GET", "posts/b1", nil) == 403 })
	// A role granted in the stream works before the next token, too.
	if _, err := dir.SetClaims(ctx, "mod", []string{"admin"}, nil, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "role grant allows the read", func() bool { return do("mod", nil, "GET", "posts/b1", nil) == 200 })
	if _, err := dir.SetDisabled(ctx, "mod", true, admin); err != nil {
		t.Fatal(err)
	}
	eventually(t, "disabled user refused", func() bool { return do("mod", token, "GET", "posts/b1", nil) == 401 })
	// Users the stream does not know keep their token's roles.
	if s := do("ghost", token, "GET", "posts/b1", nil); s != 200 {
		t.Fatalf("unknown user with admin token: %d", s)
	}
}
