package dataapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type touches struct{ n atomic.Int32 }

func (t *touches) Touch(context.Context) { t.n.Add(1) }

// A hibernated database: reads answer 503 with Retry-After and wake it.
func TestDatabaseUnavailable(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, "postgres://nobody@127.0.0.1:1/none?connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// flyerbase-data -hibernate starts anyway when Migrate fails this way.
	if err := (&projection.Store{Pool: pool}).Migrate(ctx); !Unavailable(err) {
		t.Fatalf("migrate with the database down: %v", err)
	}
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	act := &touches{}
	api := &API{Log: l, Store: &projection.Store{Pool: pool}, Rules: rules.New(rs), Types: types,
		Source: "//test", TrustPayloadHeader: true, Activity: act}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	defer srv.Close()
	f := fixture{srv: srv, log: l, api: api}

	status, out := f.do(t, call{who: "alice", method: "GET", path: "posts/p1"})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("read with the database down: %d %v", status, out)
	}
	res, err := http.Get(srv.URL + "/v1/documents/posts/p1")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "15" {
		t.Fatalf("guest read: %d, Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	if act.n.Load() != 2 {
		t.Fatalf("touched %d times, want 2", act.n.Load())
	}
	res, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || act.n.Load() != 2 {
		t.Fatalf("healthz: %d, touched %d", res.StatusCode, act.n.Load())
	}
}

// A database that stops under a query, as in an upgrade: clients are told to
// ask again, and not that something is broken.
func TestDatabaseStopsUnderAQuery(t *testing.T) {
	ctx := t.Context()
	pool := testenv.Postgres(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	_, err = conn.Exec(ctx, "SELECT pg_terminate_backend(pg_backend_pid()), pg_sleep(5)")
	if !Unavailable(err) || Status(err) != http.StatusServiceUnavailable {
		t.Fatalf("a stopped query answers %d: %v", Status(err), err)
	}
	if _, err := pool.Exec(ctx, "SELECT 1/0"); Status(err) != http.StatusInternalServerError {
		t.Fatalf("a failing query answers %d: %v", Status(err), err)
	}
}
