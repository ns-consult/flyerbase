package dataapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

// A write Postgres could not index is refused before it is logged.
func TestLongPathsAndEntriesRefused(t *testing.T) {
	f := setup(t)
	put := func(path string, body map[string]any) int {
		st, _ := f.do(t, call{method: "PUT", path: path, who: "alice", body: body})
		return st
	}
	ok := func(st int) bool { return st == http.StatusOK || st == http.StatusCreated }
	if st := put("posts/"+strings.Repeat("p", maxDocPath-6), post("alice", "public", true)); !ok(st) {
		t.Errorf("the longest path: %d", st)
	}
	if st := put("posts/"+strings.Repeat("p", maxDocPath-5), post("alice", "public", true)); st != http.StatusBadRequest {
		t.Errorf("a path too long: %d", st)
	}
	f.api.Indexes = []query.Index{{Group: "posts", Fields: []query.Order{{Field: "title"}, {Field: "owner"}}}}
	long := post("alice", "public", true)
	long["title"] = strings.Repeat("😀", 5000)
	if st := put("posts/long", long); !ok(st) {
		t.Errorf("one long value: %d", st)
	}
	if st := put("posts/"+strings.Repeat("p", 1000), long); !ok(st) {
		t.Errorf("a long value and a long path: %d", st)
	}
	f.api.Indexes = append(f.api.Indexes, query.Index{Group: "posts", Fields: []query.Order{{Field: "title"}, {Field: "title"}, {Field: "title"}}})
	if st := put("posts/long2", long); st != http.StatusBadRequest {
		t.Errorf("values too long for one index: %d", st)
	}
}
