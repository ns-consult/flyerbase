package dataapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// GET /v1/missing lists the ids without a document that have documents below
// them, page by page, strongly, for privileged callers only.
func TestMissing(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	write := func(typ, path string, expect uint64, d event.DocumentData) uint64 {
		t.Helper()
		e, err := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthSystem}, d)
		if err != nil {
			t.Fatal(err)
		}
		v, err := f.log.Append(ctx, path, expect, e)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	fields := map[string]any{"a": 1}
	for _, p := range []string{
		"items/here", "items/here/lines/a", // a document with one below isn't missing
		"items/alone",
		"items/b/lines/a", "items/b/lines/b", "items/a/x/y/deep/z", "items/Z/lines/a", "items/é/lines/a", "items/50%_/lines/a",
		"itemsx/q/lines/a",    // another collection that begins the same
		"orphans/o/lines/a",   // a collection of only missing documents
		"items/b/lines/c/m/n", // nested: items/b/lines/c is missing
	} {
		write(event.DocumentCreated, p, 0, event.DocumentData{New: fields})
	}
	// Deleted with something left below, and deleted with nothing left below.
	v := write(event.DocumentCreated, "items/gone", 0, event.DocumentData{New: fields})
	write(event.DocumentDeleted, "items/gone", v, event.DocumentData{Old: fields})
	write(event.DocumentCreated, "items/gone/lines/a", 0, event.DocumentData{New: fields})
	v = write(event.DocumentCreated, "items/empty/lines/a", 0, event.DocumentData{New: fields})
	write(event.DocumentDeleted, "items/empty/lines/a", v, event.DocumentData{Old: fields})

	type answer struct {
		IDs  []string `json:"documentIds"`
		More bool     `json:"more"`
	}
	get := func(c Claims, query url.Values) (int, answer) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/v1/missing?"+query.Encode(), nil)
		req.Header.Set(PayloadHeader, token(c))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out answer
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	admin := Claims{Sub: "ops", Roles: []string{"admin"}}
	for _, c := range []struct {
		collection, after, limit string
		want                     answer
	}{
		{"items", "", "", answer{[]string{"50%_", "Z", "a", "b", "gone", "é"}, false}},
		{"items", "", "2", answer{[]string{"50%_", "Z"}, true}},
		{"items", "Z", "2", answer{[]string{"a", "b"}, true}},
		{"items", "b", "2", answer{[]string{"gone", "é"}, false}},
		{"items", "é", "", answer{[]string{}, false}},
		{"items/b/lines", "", "", answer{[]string{"c"}, false}},
		{"orphans", "", "", answer{[]string{"o"}, false}},
		{"nothing", "", "", answer{[]string{}, false}},
	} {
		q := url.Values{"collection": {c.collection}}
		if c.after != "" {
			q.Set("after", c.after)
		}
		if c.limit != "" {
			q.Set("limit", c.limit)
		}
		if st, got := get(admin, q); st != http.StatusOK || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %d %+v, want %+v", q, st, got, c.want)
		}
	}
	if st, _ := get(Claims{Sub: "alice"}, url.Values{"collection": {"items"}}); st != http.StatusForbidden {
		t.Errorf("a user without the admin role: %d, want 403", st)
	}
	for _, q := range []url.Values{
		{}, {"collection": {"items/b"}}, {"collection": {"/"}}, {"collection": {"/items"}}, {"collection": {"items"}, "limit": {"0"}}, {"collection": {"items"}, "limit": {"1001"}},
		{"collection": {"items"}, "limit": {"many"}}, {"collection": {"items"}, "after": {"b/lines"}},
	} {
		if st, _ := get(admin, q); st != http.StatusBadRequest {
			t.Errorf("%v: %d, want 400", q, st)
		}
	}
}
