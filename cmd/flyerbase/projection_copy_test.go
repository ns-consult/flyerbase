package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A bad deploy changes documents. Somebody makes a copy of the time before it,
// looks at what is different, and copies the documents back.
func TestCopyBackAfterABadDeploy(t *testing.T) {
	for _, shards := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) { copyBackAfterABadDeploy(t, shards) })
	}
}

func copyBackAfterABadDeploy(t *testing.T, shards int) {
	pool := testenv.Postgres(t)
	nc, js := testenv.NATS(t)
	ctx := t.Context()
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	st := &projection.Store{Pool: pool, Sharded: shards > 1}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"s.cedarschema": `entity User; entity Doc;
action get, create, update, delete, list appliesTo { principal: [User], resource: [Doc] };`,
		"p.cedar": `@id("open") permit (principal, action, resource is Doc);`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	const token = "tok.operator"
	api := &dataapi.API{Store: st, Log: &commitlog.Log{JS: js, Scope: scope}, Rules: rules.New(rs), Types: map[string]string{"*": "Doc"},
		Source: "//flyerbase/test", Verifier: keepTypesTokens(token), AllowUnindexed: true}
	if shards > 1 {
		if api.Shards, err = commitlog.NewSharded(js, scope, shards, 0, 0); err != nil {
			t.Fatal(err)
		}
		err = api.Shards.Ensure(ctx, 1)
	} else {
		err = api.Log.Ensure(ctx, 1)
	}
	if err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- (&projection.Supervisor{JS: js, Scope: scope, Store: st, Shards: shards, Poll: 50 * time.Millisecond}).Run(sctx)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	handler := api.Handler()
	var race atomic.Bool
	var srv *httptest.Server
	call := func(method, path, body string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if b, _ := io.ReadAll(res.Body); res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
		}
	}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// Somebody else writes the document right before it is copied back.
		if bytes.Contains(body, []byte(`"flyers/raced"`)) && race.CompareAndSwap(true, false) {
			call(http.MethodPut, "/v1/documents/flyers/raced", `{"title":"mine"}`)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	get := func(path string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/documents/"+path+"?consistency=strong", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode == http.StatusNotFound {
			return ""
		}
		return string(b)
	}

	const good = `{"writes":[{"op":"set","path":"flyers/typed","data":{"at":"2026-12-01T12:00:00.000000Z","n":9007199254740993},"types":{"at":"timestamp"}}]}`
	call(http.MethodPost, "/v1/batch", good)
	for _, p := range []string{"flyers/deleted", "flyers/raced", "flyers/same", "venues/v1", "flyers/typed/notes/n1"} {
		call(http.MethodPut, "/v1/documents/"+p, `{"title":"good"}`)
	}
	time.Sleep(20 * time.Millisecond)
	before := time.Now()
	time.Sleep(20 * time.Millisecond)
	call(http.MethodPut, "/v1/documents/flyers/typed", `{"at":null}`)
	call(http.MethodDelete, "/v1/documents/flyers/deleted", "")
	for _, p := range []string{"flyers/raced", "venues/v1", "flyers/made-up", "flyers/typed/notes/n1"} {
		call(http.MethodPut, "/v1/documents/"+p, `{"title":"bad"}`)
	}
	for _, p := range []string{"flyers/typed", "flyers/raced", "venues/v1", "flyers/made-up", "flyers/typed/notes/n1"} {
		get(p) // the projection has it
	}
	get("flyers/deleted")

	var schema string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	t.Setenv("FLYERBASE_TOKEN", token)
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := projectionTo(append([]string{"-nats", nc.ConnectedUrl(), "-pg", u.String(), "-shards", strconv.Itoa(shards), "-url", srv.URL}, args...), &out)
		return out.String(), err
	}

	out, err := run("copy", "-at", before.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^generation (\d+) is the copy: 6 documents out of 6 events`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("copy printed %s", out)
	}
	gen := m[1]
	if out, err = run("diff", gen, "flyers"); err != nil || out != `gone     flyers/deleted
new      flyers/made-up
changed  flyers/raced
changed  flyers/typed
2 changed, 1 gone, 1 new since the copy
` {
		t.Errorf("diff: %v\n%s", err, out)
	}
	if out, err = run("copy-back", gen, "flyers", "-dry-run"); err != nil || !strings.HasSuffix(out, "3 would be written, 0 deleted. Nothing has changed.\n1 are new since the copy and stay; -delete-new deletes them\n") {
		t.Errorf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(get("flyers/raced"), "bad") {
		t.Error("the dry run wrote something")
	}
	if _, err = run("copy-back", gen); err == nil {
		t.Error("copy-back without a path was taken")
	}

	race.Store(true)
	out, err = run("copy-back", gen, "flyers", "-delete-new")
	if err == nil || !strings.Contains(out, "left     flyers/raced: it has changed meanwhile\n") || !strings.Contains(out, "2 written, 1 deleted, 1 left since they have changed meanwhile, 0 failed\n") {
		t.Errorf("copy-back: %v\n%s", err, out)
	}
	if got := get("flyers/typed"); !strings.Contains(got, `"n":9007199254740993`) || !strings.Contains(got, `"types":{"at":"timestamp"}`) {
		t.Errorf("flyers/typed is %s", got)
	}
	for path, want := range map[string]string{"flyers/deleted": "good", "flyers/raced": "mine", "flyers/same": "good",
		"venues/v1": "bad", "flyers/typed/notes/n1": "bad"} {
		if got := get(path); !strings.Contains(got, want) {
			t.Errorf("%s is %s, want %s", path, got, want)
		}
	}
	if got := get("flyers/made-up"); got != "" {
		t.Errorf("flyers/made-up is still there: %s", got)
	}
	// The history has them as writes of whoever copied them back.
	log, err := func() (*commitlog.Log, error) {
		if shards > 1 {
			return api.Shards.Log("flyers/deleted")
		}
		return api.Log, nil
	}()
	if err != nil {
		t.Fatal(err)
	}
	if ev, _, ok, err := log.Current(ctx, "flyers/deleted"); err != nil || !ok || ev.AuthID != "ana" {
		t.Errorf("the last change of flyers/deleted: %+v %v %v", ev, ok, err)
	}

	// Another time all of it is there but what the other person wrote.
	if out, err = run("copy-back", gen, "flyers", "venues", "-below"); err != nil || !strings.Contains(out, "3 written, 0 deleted, 0 left") {
		t.Errorf("copy-back again: %v\n%s", err, out)
	}
	if out, err = run("diff", gen); err != nil || out != "0 changed, 0 gone, 0 new since the copy\n" {
		t.Errorf("diff at the end: %v\n%s", err, out)
	}
	gens, err := st.Generations(ctx)
	if err != nil || len(gens) != 2 || asOf(gens[0]) != projection.StateActive || asOf(gens[1]) != "copy of "+before.UTC().Format(time.RFC3339) {
		t.Fatalf("the generations are %+v, %v", gens, err)
	}
	if out, err = run("drop", gen); err != nil {
		t.Errorf("drop: %v\n%s", err, out)
	}
	if _, err = run("diff", gen); err == nil {
		t.Error("the dropped copy is still there")
	}
}
