package desk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// What can be long is read a few at a time, and all of it still arrives.
func TestQueryReadsLongDocumentsInSmallPages(t *testing.T) {
	const have = 1950 // nearly as many as the usual pages hold
	var limits []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q dataapi.QueryRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		limits = append(limits, q.Limit)
		if q.Limit == 0 {
			q.Limit = query.DefaultLimit
		}
		from := 0
		if q.StartAfter != "" {
			_, _ = fmt.Sscan(q.StartAfter, &from)
		}
		var res dataapi.QueryResult
		for i := from; i < min(from+q.Limit, have); i++ {
			res.Documents = append(res.Documents, dataapi.Doc{Path: fmt.Sprintf("%s/%d", q.Collection, i)})
		}
		if from+q.Limit < have {
			res.NextCursor = fmt.Sprint(from + q.Limit)
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()
	for collection, want := range map[string][]int{"specs": {longPage}, "attacks": {longPage}, "tasks": {0}} {
		limits = nil
		docs, err := Client{URL: srv.URL}.Query(context.Background(), ofProblem(collection, "p1"))
		if err != nil || len(docs) != have || docs[have-1].Path != fmt.Sprintf("%s/%d", collection, have-1) {
			t.Fatalf("%s: %d documents, %v", collection, len(docs), err)
		}
		if got := slices.Compact(limits); !slices.Equal(got, want) {
			t.Errorf("%s: read with limits %v, want %v", collection, got, want)
		}
	}
	limits = nil
	q := ofProblem("specs", "p1")
	q.Limit = 7
	if docs, err := (Client{URL: srv.URL}).Page(context.Background(), q); err != nil || len(docs) != 7 {
		t.Errorf("a page of its own size: %d documents, %v", len(docs), err)
	}
}
