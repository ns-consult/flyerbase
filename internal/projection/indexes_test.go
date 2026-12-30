package projection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

func composite(group string, fields ...string) query.Index {
	ix := query.Index{Group: group}
	for _, f := range fields {
		ix.Fields = append(ix.Fields, query.Order{Field: f, Direction: "asc"})
	}
	return ix
}

func statesOf(t *testing.T, st *Store, gen int) string {
	t.Helper()
	all, err := st.IndexStates(t.Context(), gen)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range all {
		out = append(out, s.Index+" "+s.State)
	}
	return strings.Join(out, "; ")
}

// longFields are more than one index entry over fields a to i can hold.
func longFields() map[string]any {
	d := map[string]any{}
	for i := range 9 {
		d[string(rune('a'+i))] = noise(300 + i)
	}
	return d
}

var longPath = "p/" + noise(900)

var wide = composite("p", "a", "b", "c", "d", "e", "f", "g", "h", "i")

// One index that can't be built is reported and tried again, and the others are built.
func TestDeclaredIndexStates(t *testing.T) {
	e := setup(t)
	ctx, st := t.Context(), e.store
	build := func(grace time.Duration) {
		t.Helper()
		if err := st.BuildDeclaredIndexes(ctx, grace, slog.Default()); err != nil {
			t.Fatal(err)
		}
	}
	seq := write(t, e.log, event.DocumentCreated, longPath, commitlog.Any, longFields())
	for i := range 5 {
		seq = write(t, e.log, event.DocumentCreated, fmt.Sprintf("p/%d", i), commitlog.Any, map[string]any{"s": i % 2, "n": 9 - i})
	}
	if err := st.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	ab, sn := composite("p", "a", "b"), composite("p", "s", "n")
	if err := st.DeclareIndexes(ctx, []query.Index{ab, wide, sn, sn}); err != nil {
		t.Fatal(err)
	}
	// A query doesn't wait for its index.
	q := query.Query{Collection: "p", Where: []query.Filter{{Field: "s", Op: "==", Value: 1}}, OrderBy: []query.Order{{Field: "n"}}}
	ask := func() string {
		t.Helper()
		r, err := st.Query(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(paths(r), ",")
	}
	all := func(a, w, s string) string {
		return ab.String() + " " + a + "; " + wide.String() + " " + w + "; " + sn.String() + " " + s
	}
	if got := statesOf(t, st, 1); got != all("building", "building", "building") {
		t.Fatal(got)
	}
	if got := ask(); got != "p/3,p/1" {
		t.Errorf("before the index is there: %s", got)
	}
	build(time.Hour)
	if got := statesOf(t, st, 1); got != all("ready", "failed", "ready") {
		t.Fatal(got)
	}
	if got := ask(); got != "p/3,p/1" {
		t.Errorf("with the index: %s", got)
	}
	err := st.WaitForIndexes(ctx, 1, nil, nil)
	if !errors.Is(err, ErrIndexFailed) || !strings.Contains(err.Error(), wide.String()) || !strings.Contains(err.Error(), "index row") {
		t.Errorf("waiting for an index that failed: %v", err)
	}
	if err := st.WaitForIndexes(ctx, 1, []query.Index{sn}, nil); err != nil {
		t.Errorf("waiting for one that is ready: %v", err)
	}
	indexes := func(name string) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname LIKE '%' || $1`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if indexes(wide.Name()) != 0 {
		t.Error("what is left of the failed build still costs writes")
	}

	// It waits before it tries again, and longer each time.
	var attempts int
	tried := func() int {
		t.Helper()
		build(time.Hour)
		if err := st.Pool.QueryRow(ctx, `SELECT attempts FROM projection_index_errors`).Scan(&attempts); err != nil {
			t.Fatal(err)
		}
		return attempts
	}
	age := func(by string) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, `UPDATE projection_index_errors SET at = now() - $1::interval`, by); err != nil {
			t.Fatal(err)
		}
	}
	if n := tried(); n != 1 {
		t.Errorf("%d attempts at once", n)
	}
	age("61 seconds")
	if n := tried(); n != 2 {
		t.Errorf("%d attempts after a minute, want 2", n)
	}
	age("61 seconds")
	if n := tried(); n != 2 {
		t.Errorf("%d attempts, want the third after two minutes", n)
	}
	seq = write(t, e.log, event.DocumentUpdated, longPath, commitlog.Any, map[string]any{"a": "short"})
	if err := st.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	age("1 hour 1 second")
	// A build that was cut off leaves an index that isn't valid. It is no ready one.
	if _, err := st.Pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = $1::regclass`, Table(1)+"_"+sn.Name()); err != nil {
		t.Fatal(err)
	}
	if got := statesOf(t, st, 1); got != all("ready", "failed", "building") {
		t.Error(got)
	}
	build(time.Hour)
	if got := statesOf(t, st, 1); got != all("ready", "ready", "ready") {
		t.Error(got)
	}

	// The next generation gets them too.
	if _, err := st.NewGeneration(ctx, StateActive, 0, nil); err != nil {
		t.Fatal(err)
	}
	build(time.Hour)
	if got := statesOf(t, st, 2); got != all("ready", "ready", "ready") {
		t.Error(got)
	}

	// Taken out of the file, an index stays a while, and is then dropped everywhere.
	if err := st.DeclareIndexes(ctx, []query.Index{sn}); err != nil {
		t.Fatal(err)
	}
	build(time.Hour)
	if got := statesOf(t, st, 1); got != all("removed", "removed", "ready") {
		t.Error(got)
	}
	if err := st.WaitForIndexes(ctx, 1, nil, nil); err != nil {
		t.Errorf("a removed index is waited for: %v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := st.WaitForIndexes(wctx, 1, []query.Index{sn, ab}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for a file that the service hasn't read: %v", err)
	}
	build(0)
	if got := statesOf(t, st, 1) + "|" + statesOf(t, st, 2); got != sn.String()+" ready|"+sn.String()+" ready" {
		t.Error(got)
	}
	if indexes(ab.Name()) != 0 || indexes(sn.Name()) != 2 {
		t.Error("the wrong indexes were dropped")
	}
}

// Indexes that no list ever had are dropped, but not the ones that queries wanted, and
// none at all before there is a list.
func TestUndeclaredIndexes(t *testing.T) {
	e := setup(t)
	ctx, st := t.Context(), e.store
	old, kept, single := composite("p", "x", "y"), composite("p", "s", "n"), composite("p", "n")
	if err := st.EnsureIndexes(ctx, 1, []query.Index{old, kept, single}, true); err != nil {
		t.Fatal(err)
	}
	legacy := Table(1) + "_ixk_0123456789ab"
	if _, err := st.Pool.Exec(ctx, `CREATE INDEX `+legacy+` ON `+Table(1)+` (path)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO projection_single_indexes (coll_group, field, group_scope) VALUES ('p', 'n', false)`); err != nil {
		t.Fatal(err)
	}
	left := func() string {
		t.Helper()
		if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
			t.Fatal(err)
		}
		var out []string
		for name, what := range map[string]string{Table(1) + "_" + old.Name(): "old", Table(1) + "_" + kept.Name(): "kept", Table(1) + "_" + single.Name(): "single", legacy: "legacy"} {
			var there bool
			if err := st.Pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&there); err != nil {
				t.Fatal(err)
			}
			if there {
				out = append(out, what)
			}
		}
		return fmt.Sprint(len(out)) + " " + strings.Join(out, " ")
	}
	if got := left(); !strings.HasPrefix(got, "4 ") {
		t.Errorf("without a list: %s", got)
	}
	if err := st.DeclareIndexes(ctx, []query.Index{kept}); err != nil {
		t.Fatal(err)
	}
	if got := left(); !strings.HasPrefix(got, "2 ") || !strings.Contains(got, "kept") || !strings.Contains(got, "single") {
		t.Errorf("with a list: %s", got)
	}
}

// A document that a declared index can't hold doesn't stop the projection.
func TestDeclaredIndexTooLong(t *testing.T) {
	e := setup(t)
	ctx, st := t.Context(), e.store
	if err := st.DeclareIndexes(ctx, []query.Index{wide}); err != nil {
		t.Fatal(err)
	}
	if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	seq := write(t, e.log, event.DocumentCreated, longPath, commitlog.Any, longFields())
	if err := st.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatalf("the projection stopped: %v", err)
	}
	if got := statesOf(t, st, 1); got != wide.String()+" failed" {
		t.Error(got)
	}
}

// The Supervisor follows the file, applies events while an index has yet to be built, and
// says in a metric how each is.
func TestSupervisorFollowsTheIndexFile(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	defer otel.SetMeterProvider(old)

	e := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	conf := func(fields ...string) *query.IndexConfig {
		return &query.IndexConfig{Indexes: []query.Index{composite("p", fields...)}}
	}
	files := make(chan *query.IndexConfig, 1)
	now := conf("s", "n")
	// Somebody else builds indexes at the moment.
	conn, err := e.store.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const key = `(hashtextextended(current_schema() || ':projection.single_indexes', 0))`
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock`+key); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (&Supervisor{JS: e.log.JS, Scope: scope, Store: e.store, Poll: 20 * time.Millisecond, Indexes: func() *query.IndexConfig {
			select {
			case now = <-files:
			default:
			}
			return now
		}}).Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	g, err := e.store.NewGeneration(ctx, StateActive, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitApplied(t, e.store, g, write(t, e.log, event.DocumentCreated, "p/1", commitlog.Any, map[string]any{"s": 1, "n": 1}))
	if got, want := statesOf(t, e.store, g), "p (s ASCENDING, n ASCENDING) building"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock`+key); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	wctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	if err := e.store.WaitForIndexes(wctx, g, now.Indexes, nil); err != nil {
		t.Fatal(err)
	}
	next := conf("s", "m")
	files <- next
	if err := e.store.WaitForIndexes(wctx, g, next.Indexes, nil); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if d, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == "flyerbase.projection.index" {
				for _, p := range d.DataPoints {
					ix, _ := p.Attributes.Value("index")
					state, _ := p.Attributes.Value("state")
					got = append(got, ix.AsString()+" "+state.AsString())
				}
			}
		}
	}
	if s := strings.Join(got, "; "); !strings.Contains(s, "p (s ASCENDING, m ASCENDING) ready") || !strings.Contains(s, "p (s ASCENDING, n ASCENDING) removed") {
		t.Errorf("metric: %s", s)
	}
}
