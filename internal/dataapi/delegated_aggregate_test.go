package dataapi

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// An agent acting for a user counts only the documents the user may list,
// under imported Firestore rules: the agent's own plan lets everything
// through, and an aggregation does not look at each document again.
func TestDelegatedAgentAggregatesAsItsUser(t *testing.T) {
	f := setupFirestore(t)
	var last float64
	for _, p := range []struct {
		id, owner string
		pub       bool
	}{{"a", "alice", true}, {"b", "alice", false}, {"c", "bob", false}, {"d", "carol", false}} {
		st, out := f.do(t, call{who: p.owner, method: "POST", path: "posts/" + p.id, body: map[string]any{"owner": p.owner, "published": p.pub}})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	agent := Principal{ID: "helper", AuthType: event.AuthAgent, OnBehalfOf: "bob"}
	req := AggregateRequest{
		Query:        query.Query{Collection: "posts"},
		Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}},
		MinVersion:   uint64(last),
	}
	res, err := f.api.Aggregate(t.Context(), agent, req)
	if err != nil {
		t.Fatal(err)
	}
	// bob may list posts/a (published) and posts/c (his own).
	if n := res.Result["n"]; n != int64(2) {
		t.Errorf("agent for bob counts %v (%T), want 2", n, n)
	}
}
