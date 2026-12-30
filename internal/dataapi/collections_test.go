package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// GET /v1/collections lists the collections under a document or at the top
// level, strongly, for privileged callers only.
func TestCollectionIDs(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	seed := func(path string) {
		e, _ := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"a": 1}})
		if _, err := f.log.Append(ctx, path, 0, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"rooms/r1", "rooms/r1/messages/m1", "rooms/r1/Zeta/z", "rooms/r1/members/u/notes/n",
		"rooms/r2/other/o", "posts/p1", "rooms/r1x/sneaky/s"} {
		seed(p)
	}
	list := func(c Claims, parent string) (int, []string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/v1/collections?parent="+url.QueryEscape(parent), nil)
		req.Header.Set(PayloadHeader, token(c))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out struct {
			CollectionIDs []string `json:"collectionIds"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out.CollectionIDs
	}
	admin := Claims{Sub: "ops", Roles: []string{"admin"}}
	for parent, want := range map[string][]string{
		// Byte order, as Firestore orders ids; a document with no fields
		// (rooms/r1/members/u) still holds a collection.
		"rooms/r1": {"Zeta", "members", "messages"},
		"":         {"posts", "rooms"},
		"rooms/r3": {},
	} {
		// The read is strong: the projection catches up first.
		st, got := list(admin, parent)
		if st != 200 || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %d %q, want %q", parent, st, got, want)
		}
	}
	if st, _ := list(Claims{Sub: "alice"}, ""); st != http.StatusForbidden {
		t.Errorf("a user without the admin role: %d, want 403", st)
	}
	if st, _ := list(admin, "rooms"); st != http.StatusBadRequest {
		t.Errorf("a collection as parent: %d, want 400", st)
	}
}

// Firestore's rules can't say who may list collections, so an imported ruleset
// changes nothing about it: a workload may, also after -no-workloads.
func TestCollectionIDsUnderImportedRules(t *testing.T) {
	f := setupFirestore(t)
	if st, out := f.do(t, call{who: "alice", method: "POST", path: "users/alice", body: map[string]any{"name": "Alice"}}); st != http.StatusCreated {
		t.Fatalf("create: %d %v", st, out)
	}
	for _, workloads := range []bool{true, false} {
		f.api.Firestore.Workloads = workloads
		ids, err := f.api.CollectionIDs(t.Context(), Principal{ID: "server", AuthType: event.AuthWorkload}, "")
		if err != nil || !slices.Equal(ids, []string{"users"}) {
			t.Errorf("a workload, workloads=%v: %v, %v", workloads, ids, err)
		}
		if _, err := f.api.CollectionIDs(t.Context(), Principal{ID: "alice", AuthType: event.AuthUser}, ""); !errors.Is(err, ErrDenied) {
			t.Errorf("a user, workloads=%v: %v, want denied", workloads, err)
		}
	}
}
