package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func writeAt(t *testing.T, l *commitlog.Log, typ, path string, expect uint64, at time.Time) uint64 {
	t.Helper()
	e, _ := event.New(typ, "documents/"+path,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"at": at.String()}})
	e.Time = at
	seq, err := l.Append(context.Background(), path, expect, e)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

// TestDocumentTimes checks create and update times, including when a
// create and its updates land in one projection batch, and after a delete
// and re-create.
func TestDocumentTimes(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

	// Before the materializer runs, so these share a batch.
	v := writeAt(t, l, event.DocumentCreated, "posts/a", 0, at(0))
	v = writeAt(t, l, event.DocumentUpdated, "posts/a", v, at(1))
	v = writeAt(t, l, event.DocumentUpdated, "posts/a", v, at(2))
	b := writeAt(t, l, event.DocumentCreated, "posts/b", 0, at(3))
	run(t, &Materializer{JS: js, Scope: scope, Store: st, Gen: 1})
	if err := st.WaitFor(ctx, b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	check := func(path string, created, updated time.Time) {
		t.Helper()
		d, ok, err := st.Get(ctx, path)
		if err != nil || !ok || d.CreateTime == nil || d.UpdateTime == nil {
			t.Fatalf("%s: %+v %v %v", path, d, ok, err)
		}
		if !d.CreateTime.Equal(created) || !d.UpdateTime.Equal(updated) {
			t.Fatalf("%s: created %v updated %v, want %v %v", path, d.CreateTime, d.UpdateTime, created, updated)
		}
	}
	check("posts/a", at(0), at(2))

	// Later batches keep the create time; a re-create after a delete resets it.
	v = writeAt(t, l, event.DocumentUpdated, "posts/a", v, at(4))
	if err := st.WaitFor(ctx, v, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	check("posts/a", at(0), at(4))
	b = writeAt(t, l, event.DocumentDeleted, "posts/b", b, at(5))
	if err := st.WaitFor(ctx, b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	b = writeAt(t, l, event.DocumentCreated, "posts/b", b, at(6))
	if err := st.WaitFor(ctx, b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	check("posts/b", at(6), at(6))

	r, err := st.Query(ctx, query.Query{Collection: "posts", Limit: 10}, nil)
	if err != nil || len(r.Docs) != 2 || r.Docs[0].UpdateTime == nil || !r.Docs[0].UpdateTime.Equal(at(4)) || !r.Docs[1].CreateTime.Equal(at(6)) {
		t.Fatalf("query %+v %v", r.Docs, err)
	}
}

// TestTimeColumnMigration adds the time columns to a generation made
// before them; old rows read with no times.
func TestTimeColumnMigration(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		DROP VIEW documents;
		ALTER TABLE docs_g1 DROP COLUMN create_time, DROP COLUMN update_time;
		CREATE VIEW documents AS SELECT * FROM docs_g1;
		INSERT INTO docs_g1 (path, collection, data, seq) VALUES ('posts/old', 'posts', '{"x":1}', 1);`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d, ok, err := st.Get(ctx, "posts/old")
	if err != nil || !ok || d.CreateTime != nil || d.UpdateTime != nil {
		t.Fatalf("%+v %v %v", d, ok, err)
	}
}
