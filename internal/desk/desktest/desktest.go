// Package desktest serves the Data API of the shared problems for tests of
// the programs that work with it: the desk, the checker and the lock
// assistant.
package desktest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/contract"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// DataAPI serves a Data API with the shared problems' rules, from
// examples/problems, over a real log and projection, for a test in a
// package under internal/, and returns its address. It trusts the claims in
// a request's X-Jwt-Payload header. The same address serves the realtime
// gateway's listeners, as flyerbase-data -realtime does.
//
// Each answer goes by all that was written before the request came, as if every
// read were a strong one. In a running system the projection is a moment behind
// the log, and a test that looked at what it had just written would pass or fail
// by how long that moment is. A test of what a program does with an old answer
// hands it one.
func DataAPI(t *testing.T) string {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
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
	t.Cleanup(func() { cancel(); <-done })
	rs, err := rules.LoadDir("../../examples/problems/rules")
	if err != nil {
		t.Fatal(err)
	}
	// The collections' types and the composite indexes, as the contracts
	// declare them, so a query the desk makes with no index fails here too.
	cs, err := contract.LoadPaths("../../examples/problems/contracts")
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := contract.Compile(cs)
	if err != nil {
		t.Fatal(err)
	}
	indexes, err := query.ParseIndexes(strings.NewReader(compiled.Values.Data.Indexes))
	if err != nil {
		t.Fatal(err)
	}
	types := compiled.Values.Data.Types
	collections := map[string]string{}
	for c, e := range types {
		collections[e] = c
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: collections}
	// A read waits for the projection for as long as a busy machine can stand
	// still. After a stall the consumer takes seconds to start anew.
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: types, Indexes: indexes, ReadWait: 30 * time.Second,
		Source: "//flyerbase/projects/demo/envs/dev/databases/default", TrustPayloadHeader: true}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope}
	mux := http.NewServeMux()
	mux.Handle("/", caughtUp(api, api.Handler()))
	mux.Handle("GET /v1/listen", caughtUp(api, gw.Handler()))
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); gw.Close() })
	return srv.URL
}

// caughtUp has h serve each request once the projection has all that is in the log.
func caughtUp(api *dataapi.API, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := api.WaitStrong(r.Context(), ""); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}
