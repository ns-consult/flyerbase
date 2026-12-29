package dataapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

var types = map[string]string{"posts": "Post", "projects": "Project", "tasks": "Task", "orders": "Order"}

type fixture struct {
	srv *httptest.Server
	log *commitlog.Log
	api *API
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
	t.Cleanup(func() {
		eventtest.CheckStream(t, js, scope.Stream(), func(s string) bool { return s == scope.ReadCheckPrefix() })
	})
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })

	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts", "Project": "projects", "Task": "tasks", "Order": "orders"}}
	api := &API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default", TrustPayloadHeader: true}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	t.Cleanup(srv.Close)
	return fixture{srv: srv, log: l, api: api}
}

func token(c Claims) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

type call struct {
	who, method, path, ifMatch string
	body                       any
}

func (f fixture) do(t *testing.T, c call) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if c.body != nil {
		b, _ := json.Marshal(c.body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(c.method, f.srv.URL+"/v1/documents/"+c.path, rd)
	if c.who != "" {
		req.Header.Set(PayloadHeader, token(Claims{Sub: c.who}))
	}
	if c.ifMatch != "" {
		req.Header.Set("If-Match", c.ifMatch)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func post(owner, visibility string, published bool) map[string]any {
	return map[string]any{"owner": owner, "visibility": visibility, "published": published, "readers": []any{}, "title": "t"}
}

func TestDocumentLifecycle(t *testing.T) {
	f := setup(t)
	want := func(got, want int, out map[string]any) {
		t.Helper()
		if got != want {
			t.Fatalf("status %d, want %d: %v", got, want, out)
		}
	}

	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/p1", body: post("alice", "private", false)})
	want(st, 201, out)
	v1 := uint64(out["version"].(float64))

	st, out = f.do(t, call{who: "bob", method: "POST", path: "posts/p2", body: post("alice", "private", false)})
	want(st, 403, out) // cannot create a post owned by someone else

	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/p1", body: post("alice", "private", false)})
	want(st, 409, out) // already exists

	st, out = f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/p1?minVersion=%d", v1)})
	want(st, 200, out)
	if out["data"].(map[string]any)["title"] != "t" {
		t.Fatal(out)
	}

	st, out = f.do(t, call{who: "bob", method: "GET", path: fmt.Sprintf("posts/p1?minVersion=%d", v1)})
	want(st, 403, out) // private draft

	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=title", body: map[string]any{"title": "new"}})
	want(st, 200, out)
	v2 := uint64(out["version"].(float64))

	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=owner", body: map[string]any{"owner": "bob"}})
	want(st, 403, out) // field limits: owner is not editable

	st, out = f.do(t, call{who: "alice", method: "PUT", path: "posts/p1", ifMatch: fmt.Sprint(v1), body: post("alice", "public", true)})
	want(st, 409, out) // stale version
	if out["path"] != "posts/p1" || out["version"] != float64(v2) {
		t.Fatalf("conflict reply %v, want posts/p1 at %d", out, v2)
	}

	st, out = f.do(t, call{who: "alice", method: "PUT", path: "posts/p1", ifMatch: fmt.Sprint(v2), body: map[string]any{
		"owner": "alice", "visibility": "public", "published": true, "readers": []any{}, "title": "new"}})
	want(st, 200, out)
	v3 := uint64(out["version"].(float64))

	st, out = f.do(t, call{method: "GET", path: fmt.Sprintf("posts/p1?minVersion=%d", v3)})
	want(st, 200, out) // now public: a signed-out caller can read it

	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/p3", body: map[string]any{"owner": "alice"}})
	want(st, 400, out) // does not match the Post schema

	st, out = f.do(t, call{who: "alice", method: "POST", path: "notes/n1", body: map[string]any{"x": 1}})
	want(st, 403, out) // no rules cover this collection

	st, out = f.do(t, call{who: "alice", method: "DELETE", path: "posts/p1"})
	want(st, 200, out)
	v4 := uint64(out["version"].(float64))
	st, out = f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/p1?minVersion=%d", v4)})
	want(st, 404, out)

	// The log carries who wrote it and which rules allowed it.
	ev, _, _, err := f.log.Current(context.Background(), "posts/p1")
	if err != nil || ev.Type != event.DocumentDeleted || ev.AuthID != "alice" || ev.RulesetRevision == "" {
		t.Fatalf("%+v %v", ev, err)
	}
}

func TestCrossDocumentRuleUsesProjection(t *testing.T) {
	f := setup(t)
	// Alice owns project apollo with bob as an editor, and a task in it.
	st, out := f.do(t, call{who: "alice", method: "PUT", path: "projects/apollo", body: map[string]any{"owner": "alice", "editors": []any{"bob"}}})
	if st != 403 {
		// Project has no create rule in the spike ruleset, so seed via the log.
		t.Fatalf("expected the spike ruleset to deny project writes, got %d %v", st, out)
	}
	ctx := context.Background()
	seed := func(path string, data map[string]any) uint64 {
		e, _ := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: data})
		v, err := f.log.Append(ctx, path, 0, e)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	seed("projects/apollo", map[string]any{"owner": "alice", "editors": []any{"bob"}})
	v := seed("tasks/t1", map[string]any{"project": "apollo"})

	st, out = f.do(t, call{who: "bob", method: "GET", path: fmt.Sprintf("tasks/t1?minVersion=%d", v)})
	if st != 200 {
		t.Fatalf("editor of the project should read the task: %d %v", st, out)
	}
	st, _ = f.do(t, call{who: "carol", method: "GET", path: "tasks/t1"})
	if st != 403 {
		t.Fatalf("outsider got %d", st)
	}
}

// Erase appends document.v1.erased: no data at all, only for operators and
// the system, and the document reads as deleted and can be created again.
func TestErase(t *testing.T) {
	f := setup(t)
	want := func(got, want int, out map[string]any) {
		t.Helper()
		if got != want {
			t.Fatalf("status %d, want %d: %v", got, want, out)
		}
	}
	ctx := context.Background()
	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/e1", body: post("alice", "public", true)})
	want(st, 201, out)
	v1 := uint64(out["version"].(float64))

	alice := Principal{AuthType: event.AuthUser, ID: "alice"}
	if _, err := f.api.Erase(ctx, alice, "posts/e1", v1); !errors.Is(err, ErrDenied) {
		t.Fatalf("a user erased: %v", err)
	}
	job := Principal{AuthType: event.AuthSystem, ID: "flyerbase-erasure"}
	if _, err := f.api.Erase(ctx, job, "posts/e1", v1+100); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale ifVersion: %v", err)
	}
	res, err := f.api.Erase(ctx, job, "posts/e1", v1)
	if err != nil {
		t.Fatal(err)
	}
	ev, _, exists, err := f.log.Current(ctx, "posts/e1")
	if err != nil || exists || ev.Type != event.DocumentErased || string(ev.Data) != "{}" || ev.AuthType != event.AuthSystem {
		t.Fatalf("%+v exists=%v %v", ev, exists, err)
	}
	st, out = f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/e1?minVersion=%d", res.Version)})
	want(st, 404, out)
	if _, err := f.api.Erase(ctx, job, "posts/e1", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("erasing an erased document: %v", err)
	}
	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/e1", body: post("alice", "public", true)})
	want(st, 201, out)
}
