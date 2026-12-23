package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Members of a swarm with a lead start a session only for board writes
// that are work for them, and skip the rest without a model call.
func TestBoardWake(t *testing.T) {
	board := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("consistency") != "strong" {
			t.Errorf("%s: a stale read can lose a wake-up", r.URL)
		}
		doc, ok := board[strings.TrimPrefix(r.URL.Path, "/v1/documents/boards/")]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": doc, "version": 1})
	}))
	t.Cleanup(srv.Close)
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "demo"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner"},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask, Required: true},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	claimedBy := func(a string) map[string]any { return map[string]any{"agent": a} }
	goal := map[string]any{"role": "lead", "status": "claimed", "claim": claimedBy("planner"), "tasks": []any{"a", "b"}}
	board["g"] = goal
	board["a"] = map[string]any{"role": "work", "status": "verified", "parent": "g"}
	board["b"] = map[string]any{"role": "work", "status": "open", "parent": "g", "dependsOn": []any{"a"}}

	wake := func(agent, id string, doc map[string]any) (bool, string) {
		t.Helper()
		e, err := event.New(event.DocumentUpdated, "documents/boards/"+id, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: doc})
		if err != nil {
			t.Fatal(err)
		}
		rt := &Runtime{Agent: &v1alpha1.Agent{Metadata: v1alpha1.ObjectMeta{Name: agent}}, Swarm: sw}
		skip, note, err := rt.boardWake(context.Background(), Env{DataURL: srv.URL, Creds: agentClaims(agent), Session: &Session{ID: "s", Trigger: e}}, e)
		if err != nil {
			t.Fatal(err)
		}
		return skip == "", note
	}
	cases := []struct {
		name, agent, id string
		doc             map[string]any
		want            bool
		note            string
	}{
		{"lead wakes for an open goal", "planner", "g", map[string]any{"role": "lead", "status": "open"}, true, ""},
		{"worker skips a goal", "w", "g", map[string]any{"role": "lead", "status": "open"}, false, ""},
		{"lead skips its claimed goal", "planner", "g", goal, false, ""},
		{"lead wakes for its stalled goal", "planner", "g", map[string]any{"role": "lead", "status": "claimed", "stalled": true, "claim": claimedBy("planner")}, true, ""},
		{"worker wakes for an open task that waits on nothing", "w", "a", map[string]any{"role": "work", "status": "open", "parent": "g"}, true, ""},
		{"worker skips a task still waiting", "w", "c", map[string]any{"role": "work", "status": "open", "parent": "g", "dependsOn": []any{"x"}}, false, ""},
		{"worker skips a claim", "w", "a", map[string]any{"role": "work", "status": "claimed", "parent": "g"}, false, ""},
		{"verifier wakes for done work", "v", "a", map[string]any{"role": "work", "status": "done", "parent": "g"}, true, ""},
		{"verifier skips open work", "v", "a", map[string]any{"role": "work", "status": "open", "parent": "g"}, false, ""},
		{"worker wakes when a task it waited on is verified", "w", "a", map[string]any{"role": "work", "status": "verified", "parent": "g"}, true, "no longer wait on anything: b."},
		{"lead skips a task settling while others are left", "planner", "a", map[string]any{"role": "work", "status": "verified", "parent": "g"}, false, ""},
	}
	for _, c := range cases {
		got, note := wake(c.agent, c.id, c.doc)
		if got != c.want || !strings.Contains(note, c.note) {
			t.Errorf("%s: woke %v note %q, want %v %q", c.name, got, note, c.want, c.note)
		}
	}

	// One task can free several: the worker hears of each.
	board["g"]["tasks"] = []any{"a", "b", "c"}
	board["c"] = map[string]any{"role": "work", "status": "open", "parent": "g", "dependsOn": []any{"a"}}
	if got, note := wake("w", "a", board["a"]); !got || !strings.Contains(note, ": b, c.") {
		t.Errorf("worker after a shared dependency: woke %v note %q", got, note)
	}
	board["g"]["tasks"] = []any{"a", "b"}

	// Once the last task ends, the lead wakes to complete the goal.
	board["b"] = map[string]any{"role": "work", "status": "verified", "parent": "g", "dependsOn": []any{"a"}}
	if got, note := wake("planner", "b", board["b"]); !got || !strings.Contains(note, "complete or replan") {
		t.Errorf("lead after the last task: woke %v note %q", got, note)
	}

	// A swarm without a lead wakes for everything, as before.
	sw.Spec.Lead, sw.Spec.Verify = nil, nil
	sw.Spec.Members = []v1alpha1.SwarmMember{{Agent: "w", Roles: []string{"work"}}}
	if got, _ := wake("w", "a", map[string]any{"role": "work", "status": "claimed"}); !got {
		t.Error("a swarm without a lead skipped a write")
	}
}
