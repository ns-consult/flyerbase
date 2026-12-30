package main

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// flyerbase deploy asks each replica which index file it has read, and waits for the
// indexes of that one.
func TestIndexesNow(t *testing.T) {
	st := &projection.Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	ix := query.Index{Group: "tasks", Fields: []query.Order{{Field: "team", Direction: "asc"}, {Field: "due", Direction: "asc"}}}
	conf := &query.IndexConfig{Indexes: []query.Index{ix}, Revision: "r1"}
	h := indexesNow(func() *query.IndexConfig { return conf }, st)
	ask := func() projection.IndexesNow {
		t.Helper()
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("GET", "/indexes", nil))
		var out projection.IndexesNow
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Revision != "r1" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return out
	}
	// The file is read before the index is declared.
	if left := projection.PendingIndexes(ask().Indexes, conf.Indexes); len(left) != 1 {
		t.Errorf("before it is declared: %v", left)
	}
	if err := st.DeclareIndexes(t.Context(), conf.Indexes); err != nil {
		t.Fatal(err)
	}
	if left := projection.PendingIndexes(ask().Indexes, conf.Indexes); len(left) != 1 {
		t.Errorf("before it is built: %v", left)
	}
	if err := st.BuildDeclaredIndexes(t.Context(), 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if left := projection.PendingIndexes(ask().Indexes, conf.Indexes); len(left) != 0 {
		t.Errorf("afterwards: %v", left)
	}
}
