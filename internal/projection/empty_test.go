package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// A document without fields is stored as {}. Rows from before that hold
// null, and read the same.
func TestEmptyDocument(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	seq := write(t, e.log, event.DocumentCreated, "p/a", 0, map[string]any{})
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := e.store.Pool.QueryRow(ctx, `SELECT data::text FROM documents WHERE path = 'p/a'`).Scan(&stored); err != nil || stored != "{}" {
		t.Errorf("stored as %s (%v)", stored, err)
	}
	for _, raw := range []string{"{}", "null"} {
		if _, err := e.store.Pool.Exec(ctx, `UPDATE documents SET data = $1::jsonb WHERE path = 'p/a'`, raw); err != nil {
			t.Fatal(err)
		}
		d, ok, err := e.store.Get(ctx, "p/a")
		if err != nil || !ok || d.Data == nil {
			t.Errorf("%s: Get %+v %v %v", raw, d, ok, err)
		}
		r, err := e.store.Query(ctx, query.Query{Collection: "p"}, nil)
		if err != nil || len(r.Docs) != 1 || r.Docs[0].Data == nil {
			t.Errorf("%s: Query %+v %v", raw, r.Docs, err)
		}
	}
}
