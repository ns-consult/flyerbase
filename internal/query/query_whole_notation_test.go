package query_test

import (
	"encoding/json"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

func TestExactWholeQueryNotation(t *testing.T) {
	for _, literal := range []json.Number{"9007199254740993.0", "9.007199254740993e15"} {
		q, err := (query.Query{Collection: "items", Where: []query.Filter{{Field: "n", Op: query.OpEq, Value: literal}}}).Normalize()
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int64{9007199254740992, 9007199254740993} {
			doc := query.Document{Path: "items/a", Data: map[string]any{"n": n}}
			if got := query.Match(q, doc); got != (n == 9007199254740993) {
				t.Errorf("n == %s for document with %d returned %v", literal, n, got)
			}
		}
	}
}
