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

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/contract"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// DataAPI serves a Data API with the shared problems' rules, from
// examples/problems, over a real log and projection, for a test in a
// package under internal/, and returns its address. It trusts the claims in
// a request's X-Jwt-Payload header. The same address serves the realtime
// gateway's listeners, as flyerbase-data -realtime does.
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
	eng.Loader = projection.RulesLoader{Store: st, Collections: collections}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: types, Indexes: indexes,
		Source: "//flyerbase/projects/demo/envs/dev/databases/default", TrustPayloadHeader: true}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope}
	mux := http.NewServeMux()
	mux.Handle("/", api.Handler())
	mux.Handle("GET /v1/listen", gw.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); gw.Close() })
	return srv.URL
}
