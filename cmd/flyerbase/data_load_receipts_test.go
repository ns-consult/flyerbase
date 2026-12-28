package main

import (
	"net/http"
	"testing"
)

// The number of results alone cannot tell the caller that every document
// was acknowledged. A repeated path leaves another document unaccounted for.
func TestLoadDataUnconfirmedPath(t *testing.T) {
	a := newKeepTypesAPI(t)
	docs := newLoadDataDocs(2)
	a.answers(func(w http.ResponseWriter, _ *http.Request) bool {
		changeDataReply(w, http.StatusOK, map[string]any{"writes": []any{
			map[string]any{"path": docs[0].path, "version": 1},
			map[string]any{"path": docs[0].path, "version": 2},
		}})
		return true
	})
	r := a.load(loadDataLines(t, docs))
	a.answers(nil)
	a.stopped(r, 1, "may be written")
	if len(a.batches()) != 1 {
		t.Errorf("want a single attempt, got %v", a.batches())
	}
}
